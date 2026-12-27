//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package pipeline

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// journalFileMode keeps journals private: they record what was done to a
// system, and its output.
const journalFileMode = 0o600

// How long OpenJournal keeps trying for the lock. [Inspect] holds it for an
// instant while it checks whether a writer is live, and must not make a
// writer fail to open.
const (
	lockAttempts = 10
	lockInterval = 20 * time.Millisecond
)

// OpenJournal opens the journal file named by journal for writing, creating it
// if it does not exist, and locks it: a journal has one writer at a time. A
// second OpenJournal, from this or any other process, fails with a
// [JournalBusyError], which matches [ErrJournalBusy]. The lock is released by
// Close, or by the kernel if the process dies.
//
// The lock does not pass to another program. The file is opened
// close-on-exec, so a process that replaces itself with exec loses the lock,
// and a child process can't open the journal while its parent holds it. A
// tool that replaces itself closes the journal before the exec and opens it
// again afterwards.
//
// The lock is the journal's, and no more than that. It is held while the
// journal is open, not between attempts, so it reserves nothing for whoever
// ran the operation last. It knows nothing of the system being worked on:
// two journals are two operations, and nothing here keeps them off the same
// machines. And it is a lock on a file, between processes on one machine:
// whether it holds between machines that share the file depends on the
// filesystem, and is not to be relied on. A tool that needs any of these
// takes a lock of its own.
//
// A journal is private to the user that runs it, as it records what was
// done to a system. OpenJournal makes an existing journal readable and
// writable by its owner alone. It refuses a path that is a symlink, a named
// pipe or anything but a regular file, and a file another user owns, before
// it reads or changes anything.
//
// A crash can leave half a line at the end of the file. OpenJournal removes
// it, so the next event starts on a line of its own. A complete line that is
// not a valid event is [ErrJournalCorrupt], and one written by a newer
// release is [ErrJournalTooNew]. Either way the file is left as it was.
//
// Lifecycle events are synced to disk before the write returns; output,
// progress and messages are not. If a write or sync fails, every later write
// fails too, until the journal is opened again.
func OpenJournal(journal string) (*Journal, error) {
	return openJournal(journal, true)
}

// OpenExistingJournal opens the journal file named by journal as [OpenJournal]
// does, but only if it is there: it creates nothing. With no file at the
// path, or no directory for it, the error matches [ErrNoJournal] and
// [io/fs.ErrNotExist], and nothing is written. A journal file that exists and
// is empty is opened: it has no attempts yet.
//
// Use it where a command has nothing to do without a journal, such as a
// rollback: OpenJournal at a mistyped path would create an empty journal
// there, and the rollback would find nothing to roll back. A run, which
// starts a journal, uses OpenJournal.
//
// Everything else is as OpenJournal: the lock, and [ErrJournalBusy] while
// another writer holds it; the refusal of a symlink, a named pipe, anything
// but a regular file and another user's file; making the journal private;
// and the repair of a half-written last line.
func OpenExistingJournal(journal string) (*Journal, error) {
	return openJournal(journal, false)
}

func openJournal(journal string, create bool) (*Journal, error) {
	// The journal is read back by its path, so make it absolute now: a later
	// change of working directory must not point reads somewhere else.
	journal, err := filepath.Abs(journal)
	if err != nil {
		return nil, fmt.Errorf("pipeline: open journal: %w", err)
	}

	f, err := openJournalFile(journal, create)
	if err != nil {
		if !create {
			err = noJournal(err)
		}

		return nil, fmt.Errorf("pipeline: open journal: %w", err)
	}

	if err := lockJournal(f); err != nil {
		_ = f.Close()

		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, &JournalBusyError{Path: journal, PID: writerPID(journal)}
		}

		// Not a competing writer: locking is unsupported here, or failed.
		return nil, fmt.Errorf("pipeline: open journal: lock %s: %w", journal, err)
	}

	// The file's directory entry must survive a crash too. Whoever holds the
	// lock syncs it, whether or not this call created the file: the creator
	// may have lost the race for the lock and returned busy.
	if err := syncDir(filepath.Dir(journal)); err != nil {
		_ = f.Close()

		return nil, fmt.Errorf("pipeline: open journal: %w", err)
	}

	seq, size, err := repairJournal(journal, f)
	if err != nil {
		_ = f.Close()

		return nil, err
	}

	return &Journal{store: &fileStore{path: journal, f: f, sync: f.Sync, size: size}, seq: seq, path: journal}, nil
}

// openJournalFile opens path for appending, creating it if need be and
// create is set. It refuses what is not a journal of this user's before
// anything reads or changes it, and makes an existing journal private.
func openJournalFile(path string, create bool) (*os.File, error) {
	// Not following a symlink, and not waiting for a named pipe's reader.
	// O_NONBLOCK changes nothing for a regular file.
	flags := os.O_WRONLY | os.O_APPEND | syscall.O_NOFOLLOW | syscall.O_NONBLOCK
	if create {
		flags |= os.O_CREATE
	}

	f, err := os.OpenFile(path, flags, journalFileMode) //nolint:gosec // The journal path is the caller's to choose.
	if err != nil {
		// Say why, if what is at the path is not a journal.
		if info, lerr := os.Lstat(path); lerr == nil {
			if cerr := checkJournalFile(path, info); cerr != nil {
				return nil, cerr
			}
		}

		return nil, err
	}

	if err := checkJournal(path, f, os.Geteuid()); err != nil {
		_ = f.Close()

		return nil, err
	}

	return f, nil
}

// checkJournal refuses an open journal file that isn't a regular file, or
// that belongs to a user other than euid: making it private would not take
// it from them. A journal of euid's with looser permissions is made private.
func checkJournal(path string, f *os.File, euid int) error {
	info, err := f.Stat()
	if err != nil {
		return err
	}

	if err := checkJournalFile(path, info); err != nil {
		return err
	}

	if uid := fileUID(info); uid != nil && *uid != euid {
		return fmt.Errorf("%s belongs to user %d, not %d", path, *uid, euid)
	}

	if info.Mode().Perm() != journalFileMode {
		if err := f.Chmod(journalFileMode); err != nil {
			return err
		}
	}

	return nil
}

// lockJournal takes the exclusive lock. While another holder has it, it
// retries briefly and then returns EWOULDBLOCK. Any other failure is returned
// at once.
func lockJournal(f *os.File) error {
	var err error

	for range lockAttempts {
		err = flock(f, syscall.LOCK_EX|syscall.LOCK_NB)
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return err
		}

		time.Sleep(lockInterval)
	}

	return err
}

func flock(f *os.File, how int) error {
	for {
		err := syscall.Flock(int(f.Fd()), how)
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}

// repairJournal validates the file, removes a half-written last line, and
// returns the last sequence number and the file's size. The caller holds the
// lock.
func repairJournal(path string, f *os.File) (int64, int64, error) {
	var seq int64

	valid, err := scanJournal(path, func(line []byte) error {
		v, lineSeq, err := checkLine(line)
		if err != nil {
			return err
		}

		if v > SchemaVersion {
			return &tooNewError{v: v}
		}

		if lineSeq <= seq {
			return fmt.Errorf("sequence number %d follows %d", lineSeq, seq)
		}

		seq = lineSeq

		return nil
	})
	if err != nil {
		return 0, 0, err
	}

	info, err := f.Stat()
	if err != nil {
		return 0, 0, fmt.Errorf("pipeline: open journal: %w", err)
	}

	if info.Size() == valid {
		return seq, valid, nil
	}

	if err := f.Truncate(valid); err != nil {
		return 0, 0, fmt.Errorf("pipeline: open journal: remove half-written line: %w", err)
	}

	if err := f.Sync(); err != nil {
		return 0, 0, fmt.Errorf("pipeline: open journal: %w", err)
	}

	return seq, valid, nil
}

// checkLine validates one journal line and returns its schema version and
// sequence number. Output and other chatter is checked to be well-formed
// JSON with a proper envelope, which is several times faster than decoding
// it; everything else is decoded.
func checkLine(line []byte) (int, int64, error) {
	if env, ok := peekEvent(line); ok && env.chatter {
		if !json.Valid(line) {
			return 0, 0, errors.New("not valid JSON")
		}

		return env.v, env.seq, nil
	}

	var e Event

	// Not decodeEvent: the caller reports a newer version itself.
	if err := json.Unmarshal(line, &e); err != nil {
		return 0, 0, err
	}

	return e.V, e.Seq, nil
}

func syncDir(dir string) error {
	d, err := os.Open(dir) //nolint:gosec // The journal's own directory.
	if err != nil {
		return err
	}

	defer func() { _ = d.Close() }()

	return d.Sync()
}

// journalLocked reports whether a writer holds the journal at path. It takes
// a shared lock for an instant: that fails only while a writer has the
// exclusive one.
func journalLocked(path string) bool {
	f, err := openJournalToRead(path)
	if err != nil {
		return false
	}

	defer func() { _ = f.Close() }()

	if err := flock(f, syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
		return errors.Is(err, syscall.EWOULDBLOCK)
	}

	_ = flock(f, syscall.LOCK_UN)

	return false
}

// fileStore appends lines to the journal file.
type fileStore struct {
	path string
	f    *os.File
	sync func() error
	// size is where the last line whose append returned ends.
	size int64

	// broken is the first write or sync failure. After it the file may end
	// in a half-written line, so nothing more is written until the journal is
	// opened again, which repairs it.
	broken error
}

func (s *fileStore) append(line []byte, durable bool) error {
	if s.broken != nil {
		return s.broken
	}

	// One write per line, break included, so a crash leaves at most one
	// half-written line, at the end. The journal hands over the line and
	// doesn't use it again, so the break is appended in place.
	line = append(line, '\n')

	if _, err := s.f.Write(line); err != nil {
		s.broken = err

		return err
	}

	if durable {
		if err := s.sync(); err != nil {
			s.broken = err

			return err
		}
	}

	s.size += int64(len(line))

	return nil
}

func (s *fileStore) reader() storeReader {
	return &fileReader{journalReader: journalReader{path: s.path}, store: s}
}

// fileReader is a storeReader. Its position counts bytes.
type fileReader struct {
	journalReader

	store *fileStore
}

func (r *fileReader) catchUp() { r.limit = r.store.size }

func (r *fileReader) next(fn func(line []byte) error) error {
	if r.offset >= r.limit {
		return nil
	}

	return r.journalReader.next(fn)
}

func (r *fileReader) position() int64 { return r.offset }

func (r *fileReader) end() int64 { return r.limit }

func (s *fileStore) scan(fn func(line []byte) error) error {
	_, err := scanJournal(s.path, fn)

	return err
}

func (s *fileStore) close() error {
	// Unlock explicitly. Closing would release the lock only once every copy
	// of the file is closed, and a subprocess this process is starting holds
	// one between its fork and its exec.
	_ = flock(s.f, syscall.LOCK_UN)

	return s.f.Close()
}

// fileUID returns the user that owns a file.
func fileUID(info os.FileInfo) *int {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return nil
	}

	uid := int(st.Uid)

	return &uid
}
