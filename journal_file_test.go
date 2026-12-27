//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package pipeline_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ruffel/pipeline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func journalPath(t *testing.T) string {
	t.Helper()

	return filepath.Join(t.TempDir(), "upgrade.journal")
}

// runToFile runs plan against a new file journal at path and closes it.
func runToFile(t *testing.T, path string, plan *pipeline.Plan) []pipeline.Event {
	t.Helper()

	j, err := pipeline.OpenJournal(path)
	require.NoError(t, err)

	rec := &recorder{}

	_, _ = pipeline.Run(t.Context(), plan, j, pipeline.WithObservers(rec))
	require.NoError(t, j.Close())

	return rec.all()
}

func appendBytes(t *testing.T, path, data string) {
	t.Helper()

	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0) //nolint:gosec // A file in the test's own temp dir.
	require.NoError(t, err)

	_, err = f.WriteString(data)
	require.NoError(t, err)
	require.NoError(t, f.Close())
}

func TestOpenJournal_WhatIsWrittenIsWhatIsReadBack(t *testing.T) {
	t.Parallel()

	path := journalPath(t)
	big := strings.Repeat("x", 1<<20)

	seen := runToFile(t, path, mustPlan(t,
		pipeline.Effect("a", pipeline.StepFunc(func(_ context.Context, s *pipeline.StepContext) error {
			s.Info(big) // far longer than any fixed-size line reader would take

			return putValue(s, "dir", "/var/backups/42")
		})),
		pipeline.Effect("b", fail("boom")),
	))

	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm(), "journals are private")

	j, err := pipeline.OpenJournal(path)
	require.NoError(t, err)

	events, err := j.Events()
	require.NoError(t, err)
	assert.Equal(t, seen, events, "a reopened journal holds exactly what observers saw")

	state, err := j.State()
	require.NoError(t, err)
	assert.Equal(t, pipeline.StatusFailed, state.Element("p/b").Status)
	assert.Equal(t, os.Getpid(), events[0].PID)

	_, err = pipeline.Run(t.Context(), mustPlan(t, pipeline.Effect("a", ok())), j)
	require.ErrorIs(t, err, pipeline.ErrPlanChanged, "the attempt on disk is seen")
	require.NoError(t, j.Close())
}

func TestOpenJournal_HasOneWriterAtATime(t *testing.T) {
	t.Parallel()

	path := journalPath(t)

	first, err := pipeline.OpenJournal(path)
	require.NoError(t, err)

	_, err = pipeline.OpenJournal(path)
	require.ErrorIs(t, err, pipeline.ErrJournalBusy)

	var busy *pipeline.JournalBusyError
	require.ErrorAs(t, err, &busy)
	assert.Zero(t, busy.PID, "no run has been written yet")

	_, err = pipeline.Run(t.Context(), mustPlan(t, pipeline.Effect("a", ok())), first)
	require.NoError(t, err)

	_, err = pipeline.OpenJournal(path)
	require.ErrorAs(t, err, &busy)
	assert.Equal(t, os.Getpid(), busy.PID)
	assert.Contains(t, err.Error(), "in use")

	require.NoError(t, first.Close())

	second, err := pipeline.OpenJournal(path)
	require.NoError(t, err, "Close releases the lock")
	require.NoError(t, second.Close())
}

func TestInspect_ReadsWithoutTheLockAndReportsAWriter(t *testing.T) {
	t.Parallel()

	path := journalPath(t)

	_, err := pipeline.Inspect(path)
	require.ErrorIs(t, err, pipeline.ErrNoJournal, "a journal that doesn't exist yet")

	j, err := pipeline.OpenJournal(path)
	require.NoError(t, err)

	state, err := pipeline.Inspect(path)
	require.NoError(t, err, "a journal that is empty is an empty state")
	assert.Empty(t, state.Attempts)
	assert.True(t, state.Live)

	_, err = pipeline.Run(t.Context(), mustPlan(t, pipeline.Effect("a", ok())), j)
	require.NoError(t, err)

	state, err = pipeline.Inspect(path)
	require.NoError(t, err)
	assert.True(t, state.Live, "a writer holds the journal")
	assert.Equal(t, pipeline.StatusPassed, state.Element("p/a").Status)

	// Inspecting never gets in a writer's way.
	for range 50 {
		_, err = pipeline.Inspect(path)
		require.NoError(t, err)
	}

	require.NoError(t, j.Close())

	state, err = pipeline.Inspect(path)
	require.NoError(t, err)
	assert.False(t, state.Live)
	assert.Equal(t, pipeline.SituationFinished, state.Next().Situation)
}

func TestOpenJournal_RemovesAHalfWrittenLastLine(t *testing.T) {
	t.Parallel()

	path := journalPath(t)
	seen := runToFile(t, path, mustPlan(t, pipeline.Effect("a", ok())))

	whole, err := os.Stat(path)
	require.NoError(t, err)

	appendBytes(t, path, `{"v":1,"seq":99,"kind":"step.sta`)

	state, err := pipeline.Inspect(path)
	require.NoError(t, err, "readers ignore the torn line")
	assert.Equal(t, seen[len(seen)-1].Seq, state.LastSeq)

	j, err := pipeline.OpenJournal(path)
	require.NoError(t, err)

	events, err := j.Events()
	require.NoError(t, err)
	assert.Equal(t, seen, events)
	require.NoError(t, j.Close())

	repaired, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, whole.Size(), repaired.Size(), "the torn line is gone from the file")
}

// A journal from a newer release is refused by every reader, as newer, not
// as damaged: the operator's program needs upgrading, and the journal is
// fine. Nothing is changed in it.
func TestJournal_FromANewerReleaseIsNotCorrupt(t *testing.T) {
	t.Parallel()

	path := journalPath(t)
	runToFile(t, path, mustPlan(t, pipeline.Effect("a", ok())))
	appendBytes(t, path, fmt.Sprintf(`{"v":%d,"seq":100,"ts":"2026-11-25T09:00:00Z","kind":"run.started","run":"r2"}`+"\n",
		pipeline.SchemaVersion+1))

	before, err := os.ReadFile(path) //nolint:gosec // A file in the test's own temp dir.
	require.NoError(t, err)

	_, openErr := pipeline.OpenJournal(path)
	_, inspectErr := pipeline.Inspect(path)
	_, _, readErr := pipeline.ReadEvents(path)
	_, viewErr := pipeline.Follow(t.Context(), path, pipeline.FollowOptions{})

	for name, err := range map[string]error{
		"OpenJournal": openErr, "Inspect": inspectErr, "ReadEvents": readErr, "Follow": viewErr,
	} {
		require.ErrorIs(t, err, pipeline.ErrJournalTooNew, name)
		require.NotErrorIs(t, err, pipeline.ErrJournalCorrupt, name)
		assert.Contains(t, err.Error(), fmt.Sprintf("line 6: schema version %d is newer than this reader's %d",
			pipeline.SchemaVersion+1, pipeline.SchemaVersion), name)
	}

	after, err := os.ReadFile(path) //nolint:gosec // A file in the test's own temp dir.
	require.NoError(t, err)
	assert.Equal(t, before, after, "the journal is left as it was")
}

func TestOpenJournal_RefusesACorruptJournal(t *testing.T) {
	t.Parallel()

	for name, bad := range map[string]string{
		"not an event":          "this is not json\n",
		"sequence goes back":    `{"v":1,"seq":1,"kind":"run.finished"}` + "\n",
		"damage before the end": "garbage\n" + `{"v":1,"seq":100,"kind":"run.finished"}` + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			path := journalPath(t)
			runToFile(t, path, mustPlan(t, pipeline.Effect("a", ok())))
			appendBytes(t, path, bad)

			_, err := pipeline.OpenJournal(path)
			require.ErrorIs(t, err, pipeline.ErrJournalCorrupt)
			assert.Contains(t, err.Error(), "line 6", "the error names the line")

			before, err := os.ReadFile(path) //nolint:gosec // A file in the test's own temp dir.
			require.NoError(t, err)
			assert.True(t, strings.HasSuffix(string(before), bad), "a corrupt journal is left as it is")
		})
	}
}

// A journal opened by a relative path keeps reading the same file after the
// process changes directory. It is not parallel: it changes that directory.
func TestOpenJournal_RelativePathSurvivesChdir(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	j, err := pipeline.OpenJournal("upgrade.journal")
	require.NoError(t, err)

	_, err = pipeline.Run(t.Context(), mustPlan(t, pipeline.Effect("a", ok())), j)
	require.NoError(t, err)

	t.Chdir(t.TempDir())

	events, err := j.Events()
	require.NoError(t, err, "reads still find the journal")
	assert.Len(t, events, 5)
	require.NoError(t, j.Close())

	_, err = os.Stat(filepath.Join(dir, "upgrade.journal"))
	require.NoError(t, err)
}

// Inspect and OpenJournal call the same damage the same thing.
func TestInspect_ReportsReplayDamageAsCorrupt(t *testing.T) {
	t.Parallel()

	path := journalPath(t)
	runToFile(t, path, mustPlan(t, pipeline.Effect("a", ok())))
	appendBytes(t, path, `{"v":1,"seq":1,"kind":"run.finished"}`+"\n")

	_, err := pipeline.Inspect(path)
	require.ErrorIs(t, err, pipeline.ErrJournalCorrupt)
	require.ErrorContains(t, err, "sequence numbers must increase")

	_, err = pipeline.OpenJournal(path)
	require.ErrorIs(t, err, pipeline.ErrJournalCorrupt)
}

// The child half of TestOpenJournal_SurvivesAKilledWriter: it runs a plan
// against the journal named in the environment, and never returns.
//
//nolint:paralleltest // Runs alone, as the whole of a child process.
func TestOpenJournal_KilledWriterChild(t *testing.T) {
	path := os.Getenv("RUNBOOK_KILL_TEST_JOURNAL")
	if path == "" {
		t.Skip("runs only as a child process")
	}

	j, err := pipeline.OpenJournal(path)
	require.NoError(t, err)

	_, _ = pipeline.Run(context.Background(), mustPlan(t,
		pipeline.Effect("done", ok()),
		pipeline.Effect("interrupted", pipeline.StepFunc(func(_ context.Context, s *pipeline.StepContext) error {
			if err := putValue(s, "previous-version", "8.1.2"); err != nil {
				return err
			}

			// "Changing the system" until killed. A timer, not a bare select:
			// with every goroutine blocked and no timer pending, the runtime
			// can end the process itself as deadlocked.
			time.Sleep(10 * time.Minute)

			return errors.New("the child was never killed")
		})),
	), j)
}

// A writer killed with SIGKILL leaves a journal the next process can open:
// the kernel releases the lock, and everything durable is there.
func TestOpenJournal_SurvivesAKilledWriter(t *testing.T) {
	t.Parallel()

	path := journalPath(t)

	//nolint:gosec // Re-runs this test binary.
	child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestOpenJournal_KilledWriterChild$")

	child.Env = append(os.Environ(), "RUNBOOK_KILL_TEST_JOURNAL="+path)
	require.NoError(t, child.Start())

	t.Cleanup(func() { _ = child.Process.Kill() })

	// Wait until the child's step has recorded its value and is "working".
	require.Eventually(t, func() bool {
		state, err := pipeline.Inspect(path)
		if err != nil {
			return false
		}

		_, recorded := state.Value("p/interrupted", "previous-version")

		return recorded && state.Live
	}, 30*time.Second, 10*time.Millisecond)

	_, err := pipeline.OpenJournal(path)
	require.ErrorIs(t, err, pipeline.ErrJournalBusy, "the child holds the journal")

	var busy *pipeline.JournalBusyError
	require.ErrorAs(t, err, &busy)
	assert.Equal(t, child.Process.Pid, busy.PID)

	require.NoError(t, child.Process.Kill())
	_ = child.Wait()

	state, err := pipeline.Inspect(path)
	require.NoError(t, err)
	assert.False(t, state.Live, "the kernel released the lock")
	assert.Equal(t, pipeline.SituationResume, state.Next().Situation)

	j, err := pipeline.OpenJournal(path)
	require.NoError(t, err)

	state, err = j.State()
	require.NoError(t, err)
	assert.Equal(t, pipeline.StatusPassed, state.Element("p/done").Status)

	interrupted := state.Element("p/interrupted")
	assert.Equal(t, pipeline.StatusStarted, interrupted.Status)
	assert.True(t, interrupted.RunCalled)

	v, ok := state.Value("p/interrupted", "previous-version")
	require.True(t, ok, "what the step recorded before it died is there for Undo and resume")
	assert.JSONEq(t, `"8.1.2"`, string(v))
	require.NoError(t, j.Close())
}

// The point of the file journal: a run that failed in one process is resumed
// by another, from what is on disk.
func TestOpenJournal_ResumeAcrossAReopen(t *testing.T) {
	t.Parallel()

	path := journalPath(t)
	c := &calls{}
	failing := true

	plan := func() *pipeline.Plan {
		return mustPlan(t,
			pipeline.Effect("a", pipeline.StepFunc(func(_ context.Context, s *pipeline.StepContext) error {
				c.add("a")

				return putValue(s, "dir", "/var/backups/42")
			})),
			pipeline.Effect("b", counted(c, "b", &failing)),
			pipeline.Effect("c", pipeline.StepFunc(func(_ context.Context, s *pipeline.StepContext) error {
				var dir string

				if found, err := getValue(s, "p/a", "dir", &dir); err != nil || !found || dir != "/var/backups/42" {
					return fmt.Errorf("recorded dir: found=%v dir=%q: %w", found, dir, err)
				}

				return nil
			})),
		)
	}

	first, err := pipeline.OpenJournal(path)
	require.NoError(t, err)

	_, err = pipeline.Run(t.Context(), plan(), first)
	require.ErrorContains(t, err, "p/b: b failed")
	require.NoError(t, first.Close())

	failing = false

	second, err := pipeline.OpenJournal(path)
	require.NoError(t, err)

	res, err := pipeline.Run(t.Context(), plan(), second)
	require.NoError(t, err)
	assert.Equal(t, 2, res.Attempt)
	require.NoError(t, second.Close())

	assert.Equal(t, 1, c.get("a"), "a ran in the first process only")
	assert.Equal(t, 2, c.get("b"))

	state, err := pipeline.Inspect(path)
	require.NoError(t, err)
	require.Len(t, state.Attempts, 2)
	assert.Equal(t, pipeline.OutcomeFailed, state.Attempts[0].Outcome)
	assert.Equal(t, pipeline.OutcomePassed, state.Attempts[1].Outcome)
	assert.Equal(t, pipeline.SituationFinished, state.Next().Situation)
	assert.False(t, state.Live)
}

// State computed by passing over output undecoded must equal the state
// computed by decoding every event.
func TestInspect_FastReplayMatchesAFullDecode(t *testing.T) {
	t.Parallel()

	path := journalPath(t)
	failing := true

	plan := mustPlan(t,
		pipeline.Group("g",
			pipeline.Effect("chatty", pipeline.StepFunc(func(_ context.Context, s *pipeline.StepContext) error {
				s.Info(`a message with "kind":"run.finished" in it`)
				s.Warn(strings.Repeat("long ", 30000)) // longer than the reader's buffer
				s.Progress("copy", "copying", 1, 2)
				_, _ = s.Stdout().Write([]byte("line one\nline two\n"))

				if err := s.Custom("x.y", map[string]any{"kind": "step.finished"}); err != nil {
					return err
				}

				if err := putItem(s, "node1", pipeline.ItemFailed, "busy", nil); err != nil {
					return err
				}

				return putValue(s, "dir", "/var/backups/42")
			})),
			pipeline.Effect("flaky", counted(&calls{}, "flaky", &failing)).Tries(2, time.Millisecond),
		),
	)

	j, err := pipeline.OpenJournal(path)
	require.NoError(t, err)

	_, err = pipeline.Run(t.Context(), plan, j)
	require.Error(t, err)

	failing = false

	_, err = pipeline.Run(t.Context(), plan, j)
	require.NoError(t, err)

	events, err := j.Events()
	require.NoError(t, err)

	decoded, err := pipeline.Replay(events)
	require.NoError(t, err)

	fromJournal, err := j.State()
	require.NoError(t, err)
	require.NoError(t, j.Close())

	inspected, err := pipeline.Inspect(path)
	require.NoError(t, err)

	assert.Equal(t, decoded, fromJournal, "Journal.State")
	assert.Equal(t, decoded, inspected, "Inspect")
}

// Damage inside an output line: OpenJournal, which checks every line before
// a run builds on the journal, refuses it. Inspect reads only the envelope of
// output lines, and passes over it.
func TestOpenJournal_ChecksOutputLinesThatInspectPassesOver(t *testing.T) {
	t.Parallel()

	path := journalPath(t)
	written := runToFile(t, path, mustPlan(t, pipeline.Effect("a", ok())))
	next := written[len(written)-1].Seq + 1

	appendBytes(t, path, fmt.Sprintf(
		`{"v":1,"seq":%d,"ts":"2026-11-11T09:00:00Z","kind":"output","line":"a bad \x escape"}`+"\n", next))

	state, err := pipeline.Inspect(path)
	require.NoError(t, err)
	assert.Equal(t, next, state.LastSeq)

	_, err = pipeline.OpenJournal(path)
	require.ErrorIs(t, err, pipeline.ErrJournalCorrupt)
}

// A line that sets its sequence number twice: the decoder uses the later
// one, and so must every reader, fast path or not.
func TestInspect_ALaterDuplicateKeyIsReadAsTheDecoderReadsIt(t *testing.T) {
	t.Parallel()

	path := journalPath(t)
	written := runToFile(t, path, mustPlan(t, pipeline.Effect("a", ok())))
	last := written[len(written)-1].Seq

	appendBytes(t, path, fmt.Sprintf(
		`{"v":1,"seq":%d,"ts":"2026-11-11T09:00:00Z","kind":"output","line":"x","seq":%d}`+"\n", last+1, last+50))

	state, err := pipeline.Inspect(path)
	require.NoError(t, err)
	assert.Equal(t, last+50, state.LastSeq, "Inspect")

	j, err := pipeline.OpenJournal(path)
	require.NoError(t, err)

	t.Cleanup(func() { _ = j.Close() })

	state, err = j.State()
	require.NoError(t, err)
	assert.Equal(t, last+50, state.LastSeq, "Journal.State")
}

// A reader ignores event kinds and fields it doesn't know, so an addition
// that only informs viewers needs no new schema version.
func TestJournal_ReadersIgnoreKindsAndFieldsTheyDontKnow(t *testing.T) {
	t.Parallel()

	path := journalPath(t)
	runToFile(t, path, mustPlan(t, pipeline.Effect("a", ok()), pipeline.Effect("b", fail("boom"))))

	before, err := pipeline.Inspect(path)
	require.NoError(t, err)

	data, err := os.ReadFile(path) //nolint:gosec // A file in the test's own temp dir.
	require.NoError(t, err)

	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	added := 0

	for i, line := range lines {
		if strings.Contains(line, `"kind":"step.finished"`) && strings.Contains(line, `"path":"p/a"`) {
			lines[i] = `{"future":{"x":1},` + line[1:]
			added++
		}
	}

	require.Equal(t, 1, added)

	lines = append(lines, fmt.Sprintf(`{"v":%d,"seq":%d,"ts":"2026-11-13T00:00:00Z","kind":"future.kind","path":"p/a","future":true}`,
		pipeline.SchemaVersion, before.LastSeq+1))
	//nolint:gosec // A file in the test's own temp dir.
	require.NoError(t, os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600))

	after, err := pipeline.Inspect(path)
	require.NoError(t, err)
	assert.Equal(t, before.Attempts, after.Attempts)

	for _, p := range []string{"p", "p/a", "p/b"} {
		assert.Equal(t, before.Element(p), after.Element(p), p)
	}

	j, err := pipeline.OpenJournal(path)
	require.NoError(t, err, "a line of an unknown kind is not corruption")

	defer func() { _ = j.Close() }()

	state, err := j.State()
	require.NoError(t, err)
	assert.Equal(t, before.Element("p/a"), state.Element("p/a"))

	_, err = pipeline.Run(t.Context(), mustPlan(t, pipeline.Effect("a", ok()), pipeline.Effect("b", ok())), j)
	require.NoError(t, err, "the run resumes")
}

// ReadEvents gives a tool a journal's events and the state they replay to
// from one reading, without the writer's lock: here from inside a step, with
// the run still writing.
func TestReadEvents_ReadsWhatARunHasWrittenSoFar(t *testing.T) {
	t.Parallel()

	path := journalPath(t)

	_, _, err := pipeline.ReadEvents(path)
	require.ErrorIs(t, err, pipeline.ErrNoJournal, "a journal that doesn't exist yet")

	created, err := pipeline.OpenJournal(path)
	require.NoError(t, err)
	require.NoError(t, created.Close())

	events, state, err := pipeline.ReadEvents(path)
	require.NoError(t, err, "a journal that is empty has no events")
	assert.Empty(t, events)
	assert.Empty(t, state.Attempts)
	assert.False(t, state.Live)

	var (
		during []pipeline.Event
		then   *pipeline.State
	)

	reads := pipeline.StepFunc(func(_ context.Context, s *pipeline.StepContext) error {
		s.Info("half-way")

		var err error

		during, then, err = pipeline.ReadEvents(path)

		return err
	})

	j, err := pipeline.OpenJournal(path)
	require.NoError(t, err)

	_, err = pipeline.Run(t.Context(), mustPlan(t,
		pipeline.Effect("a", ok()), pipeline.Effect("b", reads), pipeline.Effect("c", ok()),
	), j)
	require.NoError(t, err)

	require.NotEmpty(t, during)
	assert.Equal(t, "half-way", during[len(during)-1].Message, "best-effort events are among them")
	assert.Equal(t, during[len(during)-1].Seq, then.LastSeq, "the state is of the same reading")
	assert.True(t, then.Live, "a writer holds the journal")
	assert.Equal(t, pipeline.StatusPassed, then.Element("p/a").Status)
	assert.Equal(t, pipeline.StatusStarted, then.Element("p/b").Status)
	assert.Equal(t, pipeline.StatusNotReached, then.Element("p/c").Status)

	written, err := j.Events()
	require.NoError(t, err)
	require.NoError(t, j.Close())

	events, state, err = pipeline.ReadEvents(path)
	require.NoError(t, err)
	assert.Equal(t, written, events, "every event, as the journal holds it")
	assert.Equal(t, during, events[:len(during)])
	assert.False(t, state.Live)

	inspected, err := pipeline.Inspect(path)
	require.NoError(t, err)
	assert.Equal(t, inspected.LastSeq, state.LastSeq)
	assert.Equal(t, inspected.Element("p/c"), state.Element("p/c"))
	assert.Equal(t, pipeline.SituationFinished, state.Next().Situation)
}

// A half-written last line is left out, as it is by Inspect. A whole line
// that is not an event is damage.
func TestReadEvents_LeavesAHalfWrittenLineAndReportsDamage(t *testing.T) {
	t.Parallel()

	path := journalPath(t)
	runToFile(t, path, mustPlan(t, pipeline.Effect("a", ok())))

	whole, _, err := pipeline.ReadEvents(path)
	require.NoError(t, err)
	require.NotEmpty(t, whole)

	appendBytes(t, path, `{"v":1,"seq":999,"kind":"mess`)

	events, state, err := pipeline.ReadEvents(path)
	require.NoError(t, err)
	assert.Equal(t, whole, events)
	assert.Equal(t, whole[len(whole)-1].Seq, state.LastSeq)

	appendBytes(t, path, "\n")

	events, state, err = pipeline.ReadEvents(path)
	require.ErrorIs(t, err, pipeline.ErrJournalCorrupt)
	assert.Nil(t, events)
	assert.Nil(t, state)
}
