package pipeline

import (
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/ruffel/pipeline/internal/journalhook"
)

var (
	// ErrJournalClosed is returned when writing to a closed journal.
	ErrJournalClosed = errors.New("pipeline: journal is closed")

	// ErrJournalBusy is matched by the [JournalBusyError] that OpenJournal
	// returns when another writer holds the journal, and by the error that
	// [Run] and [Rollback] return when an attempt is already in progress on
	// the same [*Journal].
	ErrJournalBusy = errors.New("pipeline: journal is in use")

	// errAttemptInProgress is what an attempt gets on a journal that has one
	// in progress.
	errAttemptInProgress = fmt.Errorf("%w: an attempt is already in progress on it", ErrJournalBusy)

	// errNoStore is returned by a Journal that has nothing to read or write.
	errNoStore = errors.New("pipeline: journal was not made by OpenJournal or MemoryJournal")
)

// JournalBusyError is returned by OpenJournal when another writer holds the
// journal file.
type JournalBusyError struct {
	Path string
	// PID is the process that started the journal's latest run, which is
	// normally the holder. It is 0 if the journal has no run yet. The lock
	// itself cannot say who holds it.
	PID int
}

// Error implements error.
func (e *JournalBusyError) Error() string {
	if e.PID == 0 {
		return fmt.Sprintf("pipeline: journal %s is in use by another process", e.Path)
	}

	return fmt.Sprintf("pipeline: journal %s is in use, last written by process %d", e.Path, e.PID)
}

// Unwrap returns [ErrJournalBusy].
func (e *JournalBusyError) Unwrap() error {
	return ErrJournalBusy
}

// writerPID returns the PID recorded by the latest run in the journal at
// path, or 0.
func writerPID(path string) int {
	pid := 0

	// Only run.started lines matter, so the rest are passed over undecoded.
	_, _ = scanJournal(path, func(line []byte) error {
		if env, ok := peekEvent(line); ok && env.chatter {
			return nil
		}

		if e, err := decodeEvent(line); err == nil && e.Kind == EventRunStarted {
			pid = e.PID
		}

		return nil
	})

	return pid
}

// Journal is the durable record of a plan's runs. Every outcome is written to
// it before observers are told, and the state of a run is computed by
// replaying it. Use [MemoryJournal] for tests and tools that don't need
// anything to survive the process.
//
// Make one with [OpenJournal] or [MemoryJournal]. The zero Journal holds
// nothing: Run and Rollback refuse it, and reading it returns an error.
//
// A journal has one attempt in progress at a time. [Run] or [Rollback] on a
// journal that has one already fails at once with an error that matches
// [ErrJournalBusy]. Once the attempt returns, the journal takes the next.
type Journal struct {
	mu    sync.Mutex
	store store
	// path is the journal file's absolute path, or empty for a journal in
	// memory.
	path   string
	seq    int64
	closed bool
	hook   func(Event) error
	// busy is set while an attempt is in progress on the journal.
	busy atomic.Bool
}

// A journal's write hook is how tests simulate crashes and full disks; see
// the internal journalhook package.
func init() { //nolint:gochecknoinits // The only way to reach a journal without exporting the hook.
	journalhook.Set = func(journal, hook any) {
		j, _ := journal.(*Journal)
		fn, _ := hook.(func(Event) error)

		if j == nil || fn == nil {
			panic(fmt.Sprintf("journalhook.Set: want *Journal and func(Event) error, got %T and %T", journal, hook))
		}

		j.mu.Lock()
		j.hook = fn
		j.mu.Unlock()
	}
}

// store holds the journal's encoded lines. The file store fsyncs durable
// lines; the memory store just keeps them.
type store interface {
	append(line []byte, durable bool) error
	// scan calls fn with each stored line, in order. fn must not keep the
	// line: it is only valid during the call.
	scan(fn func(line []byte) error) error
	close() error
}

// MemoryJournal returns a journal held in memory. It behaves like a file
// journal, including encoding every event, but nothing survives the process.
func MemoryJournal() *Journal {
	return &Journal{store: &memoryStore{}}
}

// Events decodes and returns every event in the journal, in order.
func (j *Journal) Events() ([]Event, error) {
	j.mu.Lock()
	defer j.mu.Unlock()

	if j.store == nil {
		return nil, errNoStore
	}

	var events []Event

	err := j.store.scan(func(line []byte) error {
		e, err := decodeEvent(line)
		if err != nil {
			return err
		}

		events = append(events, e)

		return nil
	})
	if err != nil {
		return nil, err
	}

	return events, nil
}

// State replays the journal. See [Replay]. It reads the journal as it
// replays, without holding its events in memory.
func (j *Journal) State() (*State, error) {
	j.mu.Lock()
	defer j.mu.Unlock()

	if j.store == nil {
		return nil, errNoStore
	}

	state := newState()

	if err := j.store.scan(state.addLine); err != nil {
		return nil, err
	}

	return state, nil
}

// Close closes the journal. Later writes fail with [ErrJournalClosed]. On
// the zero Journal, which holds nothing, it does nothing.
func (j *Journal) Close() error {
	j.mu.Lock()
	defer j.mu.Unlock()

	if j.closed {
		return nil
	}

	j.closed = true

	if j.store == nil {
		return nil
	}

	return j.store.close()
}

// begin reserves the journal for an attempt, or fails if one is already in
// progress. end releases it.
func (j *Journal) begin() error {
	if !j.busy.CompareAndSwap(false, true) {
		return errAttemptInProgress
	}

	return nil
}

func (j *Journal) end() {
	j.busy.Store(false)
}

// usable returns an error if j is nil, or was not made by OpenJournal or
// MemoryJournal.
func (j *Journal) usable() error {
	switch {
	case j == nil:
		return errors.New("pipeline: journal is nil")
	case j.store == nil:
		return errNoStore
	default:
		return nil
	}
}

// append stamps e with the schema version and the next sequence number,
// stores it, and returns it decoded from the stored line: encoding can change
// data (invalid UTF-8 is replaced, raw JSON is compacted), and observers must
// see exactly what a replay of the journal sees. A durable event is stored
// before append returns; if that fails, the caller must stop the run.
func (j *Journal) append(e Event) (Event, error) {
	j.mu.Lock()
	defer j.mu.Unlock()

	if j.closed {
		return Event{}, ErrJournalClosed
	}

	// The runner says which version its attempt needs; anything else is
	// written as the first, which every release reads.
	if e.V < schemaBase || e.V > SchemaVersion {
		e.V = schemaBase
	}

	e.Seq = j.seq + 1

	line, err := json.Marshal(e)
	if err != nil {
		return Event{}, fmt.Errorf("pipeline: journal: encode %s event: %w", e.Kind, err)
	}

	if j.hook != nil {
		if err := j.hook(e); err != nil {
			return Event{}, fmt.Errorf("pipeline: journal: write %s event: %w", e.Kind, err)
		}
	}

	stored, err := decodeEvent(line)
	if err != nil {
		return Event{}, fmt.Errorf("pipeline: journal: decode %s event: %w", e.Kind, err)
	}

	if err := j.store.append(line, e.Kind.Durable()); err != nil {
		return Event{}, fmt.Errorf("pipeline: journal: write %s event: %w", e.Kind, err)
	}

	j.seq = e.Seq

	return stored, nil
}

func decodeEvent(line []byte) (Event, error) {
	var e Event

	if err := json.Unmarshal(line, &e); err != nil {
		return Event{}, err
	}

	if e.V > SchemaVersion {
		return Event{}, &tooNewError{v: e.V}
	}

	return e, nil
}

type memoryStore struct {
	data [][]byte
}

func (m *memoryStore) append(line []byte, _ bool) error {
	m.data = append(m.data, line)

	return nil
}

func (m *memoryStore) scan(fn func(line []byte) error) error {
	for i, line := range m.data {
		if err := fn(line); err != nil {
			return fmt.Errorf("pipeline: journal line %d: %w", i+1, err)
		}
	}

	return nil
}

func (m *memoryStore) close() error {
	return nil
}
