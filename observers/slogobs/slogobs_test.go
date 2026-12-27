package slogobs_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ruffel/pipeline"
	"github.com/ruffel/pipeline/observers/slogobs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// slogObsTime is when every event of these tests happens: readyNow's time,
// far from the time the records are written.
var slogObsTime = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) //nolint:gochecknoglobals // A fixed time, read only.

// slogObsRecord is one record as slog.JSONHandler wrote it.
type slogObsRecord map[string]any

func (r slogObsRecord) msg() string   { return fmt.Sprint(r["msg"]) }
func (r slogObsRecord) level() string { return fmt.Sprint(r["level"]) }

// keys returns the record's attribute names, sorted, without the three
// every record has from the handler.
func (r slogObsRecord) keys() []string {
	var keys []string

	for k := range maps.Keys(r) {
		if k != "time" && k != "level" && k != "msg" {
			keys = append(keys, k)
		}
	}

	slices.Sort(keys)

	return keys
}

// slogObsParse decodes the records a JSON handler wrote to buf.
func slogObsParse(t *testing.T, buf *bytes.Buffer) []slogObsRecord {
	t.Helper()

	var records []slogObsRecord

	for line := range strings.Lines(buf.String()) {
		var r slogObsRecord

		require.NoError(t, json.Unmarshal([]byte(line), &r), line)

		records = append(records, r)
	}

	return records
}

// slogObsRun runs plan, writing its events through a Observer with opts
// to a JSON handler that writes every level, and returns the records and
// the run's error.
func slogObsRun(t *testing.T, plan *pipeline.Plan, opts slogobs.Options) ([]slogObsRecord, error) {
	t.Helper()

	var buf bytes.Buffer

	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	_, err := pipeline.Run(context.Background(), plan, pipeline.MemoryJournal(),
		pipeline.WithObservers(slogobs.New(logger, opts)), pipeline.WithClock(readyNow{}))

	return slogObsParse(t, &buf), err
}

// slogObsFind returns the first record with the message msg, and at the
// element given if path is not empty.
func slogObsFind(t *testing.T, records []slogObsRecord, msg, path string) slogObsRecord {
	t.Helper()

	for _, r := range records {
		if r.msg() == msg && (path == "" || r["path"] == path) {
			return r
		}
	}

	require.Failf(t, "no record", "found no %q record at %q", msg, path)

	return nil
}

// slogObsMsgs returns the message of every record, in order.
func slogObsMsgs(records []slogObsRecord) []string {
	msgs := make([]string, 0, len(records))

	for _, r := range records {
		msgs = append(msgs, r.msg())
	}

	return msgs
}

func slogObsPlan(t *testing.T, name string, elements ...pipeline.Element) *pipeline.Plan {
	t.Helper()

	plan, err := pipeline.NewPlan(name, elements...)
	require.NoError(t, err)

	return plan
}

// slogObsBusy is a step that does a little of everything a step can report.
func slogObsBusy(_ context.Context, sc *pipeline.StepContext) error {
	sc.Info("starting")
	sc.Warn("disk is nearly full")
	sc.Progress("copy", "copying", 1, 2)

	_, _ = io.WriteString(sc.Stdout(), "copied a\n")

	if err := putValue(sc, "archive", "/var/backups/a.tar"); err != nil {
		return err
	}

	sc.NewItems().Warn("node1", "held back")

	if err := sc.RecordWarning("the snapshot is large"); err != nil {
		return err
	}

	return sc.Custom("backup.done", map[string]int{"files": 2})
}

func TestObserver_LogsAPassingRun(t *testing.T) {
	t.Parallel()

	plan := slogObsPlan(t, "upgrade", pipeline.Group("prepare", pipeline.Effect("backup", pipeline.StepFunc(slogObsBusy))))

	records, err := slogObsRun(t, plan, slogobs.Options{})
	require.NoError(t, err)

	assert.Equal(t, []string{
		"run.started",
		"group.started",
		"step.started",
		"step.running",
		"starting",
		"disk is nearly full",
		"value",
		"item",
		"the snapshot is large",
		"custom",
		"step.finished",
		"group.finished",
		"run.finished",
	}, slogObsMsgs(records), "output and progress are left out by default")

	run := records[0]["run"]
	require.NotEmpty(t, run)

	for _, r := range records {
		assert.Equal(t, run, r["run"], "every record names the attempt: %v", r)

		at, err := time.Parse(time.RFC3339Nano, fmt.Sprint(r["time"]))
		require.NoError(t, err)
		assert.True(t, at.Equal(slogObsTime), "the record's time is the event's: %v", r)
		assert.NotEqual(t, "output", r["kind"])
		assert.NotEqual(t, "progress", r.msg())
	}

	started := slogObsFind(t, records, "run.started", "")
	assert.Equal(t, "INFO", started.level())
	assert.Equal(t, "upgrade", started["path"])
	assert.InDelta(t, 1, started["attempt"], 0)
	assert.InDelta(t, os.Getpid(), started["pid"], 0)
	assert.NotContains(t, started, "rollback")
	assert.NotContains(t, started, "plan")

	assert.Equal(t, "DEBUG", slogObsFind(t, records, "step.running", "").level())

	info := slogObsFind(t, records, "starting", "")
	assert.Equal(t, "INFO", info.level())
	assert.Equal(t, "message", info["kind"])
	assert.Equal(t, "upgrade/prepare/backup", info["path"])

	assert.Equal(t, "WARN", slogObsFind(t, records, "disk is nearly full", "").level())

	value := slogObsFind(t, records, "value", "")
	assert.Equal(t, "INFO", value.level())
	assert.Equal(t, "archive", value["key"])
	assert.NotContains(t, value, "value", "recorded values are left out by default")

	item := slogObsFind(t, records, "item", "")
	assert.Equal(t, "WARN", item.level())
	assert.Equal(t, "node1", item["item"])
	assert.Equal(t, "warned", item["item_status"])
	assert.Equal(t, "held back", item["message"])

	warning := slogObsFind(t, records, "the snapshot is large", "")
	assert.Equal(t, "WARN", warning.level())
	assert.Equal(t, "warning", warning["kind"])

	custom := slogObsFind(t, records, "custom", "")
	assert.Equal(t, "DEBUG", custom.level())
	assert.Equal(t, "backup.done", custom["type"])
	assert.JSONEq(t, `{"files":2}`, fmt.Sprint(custom["data"]))

	for _, path := range []string{"upgrade/prepare/backup", "upgrade/prepare", "upgrade"} {
		msg := map[string]string{"upgrade/prepare/backup": "step.finished", "upgrade/prepare": "group.finished", "upgrade": "run.finished"}[path]
		finished := slogObsFind(t, records, msg, path)
		assert.Equal(t, "INFO", finished.level(), msg)
		assert.Equal(t, "passed", finished["outcome"], msg)
		assert.Contains(t, finished, "ms", msg)
		assert.NotContains(t, finished, "error", msg)
	}
}

func TestObserver_LogsAFailureAtError(t *testing.T) {
	t.Parallel()

	plan := slogObsPlan(t, "deploy", pipeline.Effect("apply", pipeline.StepFunc(func(context.Context, *pipeline.StepContext) error {
		return errors.New("exit status 1")
	})))

	records, err := slogObsRun(t, plan, slogobs.Options{})
	require.Error(t, err)

	apply := slogObsFind(t, records, "step.finished", "deploy/apply")
	assert.Equal(t, "ERROR", apply.level())
	assert.Equal(t, "failed", apply["outcome"])
	assert.Equal(t, "exit status 1", apply["error"])
	assert.Equal(t, "error", apply["error_kind"])
	assert.NotContains(t, apply, "error_stack")

	run := slogObsFind(t, records, "run.finished", "")
	assert.Equal(t, "ERROR", run.level())
	assert.Equal(t, "failed", run["outcome"])
	assert.Contains(t, run["error"], "exit status 1")
}

// slogRejectedError is an error with a code and details of its own.
type slogRejectedError struct {
	host string
}

func (e *slogRejectedError) Error() string     { return "release rejected by " + e.host }
func (e *slogRejectedError) ErrorCode() string { return "RELEASE_REJECTED" }
func (e *slogRejectedError) ErrorDetails() any { return map[string]string{"host": e.host} }

func TestObserver_LogsAnErrorsCodeAndDetails(t *testing.T) {
	t.Parallel()

	plan := slogObsPlan(t, "deploy", pipeline.Effect("apply", pipeline.StepFunc(func(_ context.Context, sc *pipeline.StepContext) error {
		items := sc.NewItems()
		items.Add("node1", &slogRejectedError{host: "node1"}, "")

		return pipeline.Permanent(&slogRejectedError{host: "registry"})
	})))

	records, err := slogObsRun(t, plan, slogobs.Options{})
	require.Error(t, err)

	apply := slogObsFind(t, records, "step.finished", "deploy/apply")
	assert.Equal(t, []string{
		"error", "error_code", "error_details", "error_kind", "error_permanent", "ms", "outcome", "path", "run",
	}, apply.keys())
	assert.Equal(t, "RELEASE_REJECTED", apply["error_code"])
	assert.Equal(t, true, apply["error_permanent"])
	assert.JSONEq(t, `{"host":"registry"}`, fmt.Sprint(apply["error_details"]), "details are JSON text")

	// A failed item's error is logged as a step's is.
	item := slogObsFind(t, records, "item", "deploy/apply")
	assert.Equal(t, "ERROR", item.level())
	assert.Equal(t, []string{
		"error", "error_code", "error_details", "error_kind", "item", "item_status", "message", "path", "run",
	}, item.keys())
	assert.Equal(t, "RELEASE_REJECTED", item["error_code"])
	assert.JSONEq(t, `{"host":"node1"}`, fmt.Sprint(item["error_details"]))

	// The run's error joins its steps', whose codes are on their own events.
	run := slogObsFind(t, records, "run.finished", "")
	assert.NotContains(t, run, "error_code")
	assert.NotContains(t, run, "error_details")
	assert.NotContains(t, run, "error_permanent")
}

func TestObserver_CutsAnErrorsDetails(t *testing.T) {
	t.Parallel()

	long := strings.Repeat("é", 400) // 800 bytes, two to a character.
	plan := slogObsPlan(t, "deploy", pipeline.Effect("apply", pipeline.StepFunc(func(context.Context, *pipeline.StepContext) error {
		return &slogRejectedError{host: long}
	})))

	tests := []struct {
		name string
		opts slogobs.Options
		want func(t *testing.T, v string)
	}{
		{
			name: "cut to the default limit",
			opts: slogobs.Options{},
			want: func(t *testing.T, v string) {
				t.Helper()

				assert.True(t, utf8.ValidString(v), "a character is never split")
				assert.True(t, strings.HasSuffix(v, "…"), v)
				assert.LessOrEqual(t, len(strings.TrimSuffix(v, "…")), slogobs.DefaultValueLimit)
			},
		},
		{
			name: "cut to a limit given",
			opts: slogobs.Options{ValueLimit: 12},
			want: func(t *testing.T, v string) {
				t.Helper()
				assert.Equal(t, "é…", strings.TrimPrefix(v, `{"host":"`), v)
			},
		},
		{
			name: "uncut",
			opts: slogobs.Options{ValueLimit: -1},
			want: func(t *testing.T, v string) { t.Helper(); assert.JSONEq(t, `{"host":"`+long+`"}`, v) },
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			records, err := slogObsRun(t, plan, tt.opts)
			require.Error(t, err)

			apply := slogObsFind(t, records, "step.finished", "deploy/apply")
			assert.NotContains(t, apply, "error_permanent", "left out when false")
			tt.want(t, fmt.Sprint(apply["error_details"]))
		})
	}
}

func TestObserver_LogsAPanicsStack(t *testing.T) {
	t.Parallel()

	plan := slogObsPlan(t, "deploy", pipeline.Effect("apply", pipeline.StepFunc(func(context.Context, *pipeline.StepContext) error {
		panic("boom")
	})))

	records, err := slogObsRun(t, plan, slogobs.Options{})
	require.Error(t, err)

	apply := slogObsFind(t, records, "step.finished", "deploy/apply")
	assert.Equal(t, "ERROR", apply.level())
	assert.Equal(t, "panic", apply["error_kind"])
	assert.Contains(t, apply["error_stack"], "goroutine")
}

func TestObserver_LogsARetryAtWarn(t *testing.T) {
	t.Parallel()

	tries := 0
	plan := slogObsPlan(t, "fetch", pipeline.Effect("download", pipeline.StepFunc(func(context.Context, *pipeline.StepContext) error {
		tries++
		if tries == 1 {
			return errors.New("connection reset")
		}

		return nil
	})).
		Tries(3, time.Second))

	records, err := slogObsRun(t, plan, slogobs.Options{})
	require.NoError(t, err)

	retry := slogObsFind(t, records, "step.retry", "fetch/download")
	assert.Equal(t, "WARN", retry.level())
	assert.InDelta(t, 1, retry["try"], 0)
	assert.Equal(t, "connection reset", retry["error"])
	assert.Equal(t, "error", retry["error_kind"])

	assert.Equal(t, "INFO", slogObsFind(t, records, "step.finished", "fetch/download").level())
}

func TestObserver_LogsAGate(t *testing.T) {
	t.Parallel()

	plan := slogObsPlan(t, "upgrade",
		pipeline.Gate("continue", pipeline.GateOptions{
			Prompt:    "Upgrade the rest?",
			Approvers: []pipeline.Approver{always("ada")},
		}),
	)

	records, err := slogObsRun(t, plan, slogobs.Options{})
	require.NoError(t, err)

	waiting := slogObsFind(t, records, "gate.waiting", "upgrade/continue")
	assert.Equal(t, "INFO", waiting.level())
	assert.Equal(t, "Upgrade the rest?", waiting["prompt"])
	assert.NotContains(t, waiting, "deadline", "the gate does not time out")

	released := slogObsFind(t, records, "gate.released", "upgrade/continue")
	assert.Equal(t, "INFO", released.level())
	assert.Equal(t, "example", released["by"])
	assert.Equal(t, "ada", released["who"])
	assert.NotContains(t, released, "policy")
}

func TestObserver_LogsAGatesDeadline(t *testing.T) {
	t.Parallel()

	plan := slogObsPlan(t, "upgrade",
		pipeline.Gate("continue", pipeline.GateOptions{
			Prompt:    "Upgrade the rest?",
			Timeout:   time.Hour,
			OnTimeout: pipeline.TimeoutContinue,
		}),
	)

	records, err := slogObsRun(t, plan, slogobs.Options{})
	require.NoError(t, err)

	waiting := slogObsFind(t, records, "gate.waiting", "upgrade/continue")
	deadline, err := time.Parse(time.RFC3339Nano, fmt.Sprint(waiting["deadline"]))
	require.NoError(t, err)
	assert.True(t, deadline.Equal(slogObsTime.Add(time.Hour)), "deadline %v", deadline)

	released := slogObsFind(t, records, "gate.released", "upgrade/continue")
	assert.Equal(t, "continue", released["policy"])
}

func TestObserver_LogsARollback(t *testing.T) {
	t.Parallel()

	undo := func(_ context.Context, sc *pipeline.StepContext) error {
		if sc.Path() == "release/config" {
			return errors.New("config is locked")
		}

		return nil
	}

	plan := slogObsPlan(t, "release",
		pipeline.Effect("binary", pipeline.StepFuncs{Run: nothing, Undo: undo}.Step()),
		pipeline.Effect("config", pipeline.StepFuncs{Run: nothing, Undo: undo}.Step()),
	)
	journal := pipeline.MemoryJournal()

	_, err := pipeline.Run(context.Background(), plan, journal)
	require.NoError(t, err)

	var buf bytes.Buffer

	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	_, err = pipeline.Rollback(context.Background(), plan, journal,
		pipeline.WithObservers(slogobs.New(logger, slogobs.Options{})), pipeline.WithClock(readyNow{}))
	require.Error(t, err)

	records := slogObsParse(t, &buf)

	started := slogObsFind(t, records, "run.started", "")
	assert.Equal(t, true, started["rollback"])
	assert.InDelta(t, 2, started["attempt"], 0)

	assert.Equal(t, "INFO", slogObsFind(t, records, "undo.started", "release/config").level())

	config := slogObsFind(t, records, "undo.finished", "release/config")
	assert.Equal(t, "ERROR", config.level())
	assert.Equal(t, "failed", config["outcome"])
	assert.Equal(t, "config is locked", config["error"])

	assert.Equal(t, "ERROR", slogObsFind(t, records, "run.finished", "").level())
}

// A step marked NoUndo has its reason on its undo.finished, as the journal
// has it, and the undo.finished of a step that has an Undo has none.
func TestObserver_LogsWhyAStepHasNoUndo(t *testing.T) {
	t.Parallel()

	plan := slogObsPlan(t, "release",
		pipeline.Effect("archive", pipeline.StepFuncs{Run: nothing, Undo: nothing}.Step()),
		pipeline.Effect("edit", pipeline.StepFunc(nothing)).NoUndo("archive's Undo restores it"),
	)
	journal := pipeline.MemoryJournal()

	_, err := pipeline.Run(context.Background(), plan, journal)
	require.NoError(t, err)

	var buf bytes.Buffer

	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	_, err = pipeline.Rollback(context.Background(), plan, journal,
		pipeline.WithObservers(slogobs.New(logger, slogobs.Options{})), pipeline.WithClock(readyNow{}))
	require.NoError(t, err)

	records := slogObsParse(t, &buf)

	edit := slogObsFind(t, records, "undo.finished", "release/edit")
	assert.Equal(t, "INFO", edit.level())
	assert.Equal(t, []string{"ms", "no_undo", "outcome", "path", "reason", "run"}, edit.keys())
	assert.Equal(t, "skipped", edit["outcome"])
	assert.Equal(t, "no-undo", edit["reason"])
	assert.Equal(t, "archive's Undo restores it", edit["no_undo"])

	archive := slogObsFind(t, records, "undo.finished", "release/archive")
	assert.Equal(t, []string{"ms", "outcome", "path", "run"}, archive.keys())
}

func TestObserver_LogsAStopAndAPlanChange(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer

	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	o := slogobs.New(logger, slogobs.Options{})
	uid := 501

	o.OnEvent(context.Background(), pipeline.Event{
		TS: slogObsTime, Kind: pipeline.EventStopRequested, Run: "r1", Path: "upgrade",
		Mode: pipeline.StopGraceful, By: "control", Who: "ada", UID: &uid,
	})
	o.OnEvent(context.Background(), pipeline.Event{
		TS: slogObsTime, Kind: pipeline.EventPlanChanged, Run: "r1", Path: "upgrade",
		Added: []string{"upgrade/b"}, Removed: []string{"upgrade/a"},
	})

	records := slogObsParse(t, &buf)
	require.Len(t, records, 2)

	stop := records[0]
	assert.Equal(t, "stop.requested", stop.msg())
	assert.Equal(t, "INFO", stop.level())
	assert.Equal(t, []string{"by", "mode", "path", "run", "uid", "who"}, stop.keys())
	assert.Equal(t, "graceful", stop["mode"])
	assert.Equal(t, "control", stop["by"])
	assert.Equal(t, "ada", stop["who"])
	assert.InDelta(t, 501, stop["uid"], 0)

	changed := records[1]
	assert.Equal(t, "plan.changed", changed.msg())
	assert.Equal(t, "WARN", changed.level())
	assert.Equal(t, []any{"upgrade/b"}, changed["added"])
	assert.Equal(t, []any{"upgrade/a"}, changed["removed"])
}

func TestObserver_LogsOutputAndProgressWhenAsked(t *testing.T) {
	t.Parallel()

	plan := slogObsPlan(t, "backup", pipeline.Effect("copy", pipeline.StepFunc(slogObsBusy)))

	records, err := slogObsRun(t, plan, slogobs.Options{Output: true, Progress: true})
	require.NoError(t, err)

	output := slogObsFind(t, records, "copied a", "")
	assert.Equal(t, "DEBUG", output.level())
	assert.Equal(t, "output", output["kind"])
	assert.Equal(t, "stdout", output["stream"])
	assert.Equal(t, "backup/copy", output["path"])

	progress := slogObsFind(t, records, "progress", "")
	assert.Equal(t, "DEBUG", progress.level())
	assert.Equal(t, "copy", progress["key"])
	assert.Equal(t, "copying", progress["message"])
	assert.InDelta(t, 1, progress["current"], 0)
	assert.InDelta(t, 2, progress["total"], 0)
}

func TestObserver_LogsValuesOnlyWhenAsked(t *testing.T) {
	t.Parallel()

	long := strings.Repeat("é", 400) // 800 bytes, two to a character.
	record := func(_ context.Context, sc *pipeline.StepContext) error {
		if err := putValue(sc, "short", "plain-value"); err != nil {
			return err
		}

		return putValue(sc, "long", long)
	}
	plan := slogObsPlan(t, "build", pipeline.Effect("tag", pipeline.StepFunc(record)))

	tests := []struct {
		name  string
		opts  slogobs.Options
		short any
		long  func(t *testing.T, v any)
	}{
		{
			name: "off by default",
			opts: slogobs.Options{ValueLimit: -1},
			long: func(t *testing.T, v any) { t.Helper(); assert.Nil(t, v) },
		},
		{
			name:  "cut to the default limit",
			opts:  slogobs.Options{Values: true},
			short: `"plain-value"`,
			long: func(t *testing.T, v any) {
				t.Helper()

				s := fmt.Sprint(v)
				assert.True(t, utf8.ValidString(s), "a character is never split")
				assert.True(t, strings.HasSuffix(s, "…"), s)
				assert.LessOrEqual(t, len(strings.TrimSuffix(s, "…")), slogobs.DefaultValueLimit)
				assert.Greater(t, len(strings.TrimSuffix(s, "…")), slogobs.DefaultValueLimit-2)
			},
		},
		{
			name:  "cut to a limit given",
			opts:  slogobs.Options{Values: true, ValueLimit: 6},
			short: `"plain…`,
			long:  func(t *testing.T, v any) { t.Helper(); assert.Equal(t, `"éé…`, v) },
		},
		{
			name:  "uncut",
			opts:  slogobs.Options{Values: true, ValueLimit: -1},
			short: `"plain-value"`,
			long:  func(t *testing.T, v any) { t.Helper(); assert.Equal(t, `"`+long+`"`, v) },
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			records, err := slogObsRun(t, plan, tt.opts)
			require.NoError(t, err)

			assert.Equal(t, tt.short, slogObsFind(t, records, "value", "")["value"])

			var long slogObsRecord

			for _, r := range records {
				if r.msg() == "value" && r["key"] == "long" {
					long = r
				}
			}

			require.NotNil(t, long)
			tt.long(t, long["value"])
		})
	}
}

func TestObserver_LogsNothingRedactionPassesOver(t *testing.T) {
	t.Parallel()

	type inputs struct {
		Password pipeline.Secret `json:"password"`
		Region   string          `json:"region"`
	}

	step := func(_ context.Context, sc *pipeline.StepContext) error {
		in, _ := pipeline.InputsOf[inputs](sc)
		sc.Info("logging in with " + in.Password.Reveal())
		sc.Info("token tok-123 issued")

		return putValue(sc, "note", "recorded-but-private")
	}
	plan := slogObsPlan(t, "deploy", pipeline.Effect("login", pipeline.StepFunc(step)).Labels(pipeline.Labels{"team": "label-private"}))

	var buf bytes.Buffer

	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	_, err := pipeline.Run(context.Background(), plan, pipeline.MemoryJournal(),
		pipeline.WithObservers(slogobs.New(logger, slogobs.Options{Output: true, Progress: true})),
		pipeline.WithInputs(inputs{Password: pipeline.NewSecret("hunter2"), Region: "input-private"}),
		pipeline.WithRunData(map[string]string{"ticket": "data-private"}),
		pipeline.WithRedactor(func(s string) string { return strings.ReplaceAll(s, "tok-123", "[token]") }),
	)
	require.NoError(t, err)

	out := buf.String()
	for _, private := range []string{"hunter2", "tok-123", "recorded-but-private", "label-private", "input-private", "data-private"} {
		assert.NotContains(t, out, private)
	}

	assert.Contains(t, out, "token [token] issued")
}

// slogObsCounter is a handler that counts what it is asked, and enables
// only the levels from min up.
type slogObsCounter struct {
	min             slog.Level
	enabled, handle atomic.Int64
}

func (h *slogObsCounter) Enabled(_ context.Context, level slog.Level) bool {
	h.enabled.Add(1)

	return level >= h.min
}

func (h *slogObsCounter) Handle(_ context.Context, r slog.Record) error {
	h.handle.Add(1)

	if r.Level < h.min {
		return fmt.Errorf("handled a record at %s", r.Level)
	}

	return errors.New("the handler's error is ignored")
}

func (h *slogObsCounter) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *slogObsCounter) WithGroup(string) slog.Handler      { return h }

func TestObserver_AsksTheHandlerFirst(t *testing.T) {
	t.Parallel()

	plan := slogObsPlan(t, "backup", pipeline.Effect("copy", pipeline.StepFunc(slogObsBusy)))

	h := &slogObsCounter{min: slog.LevelError + 1}

	_, err := pipeline.Run(context.Background(), plan, pipeline.MemoryJournal(),
		pipeline.WithObservers(slogobs.New(slog.New(h), slogobs.Options{Output: true, Progress: true, Values: true})))
	require.NoError(t, err)

	assert.Positive(t, h.enabled.Load())
	assert.Zero(t, h.handle.Load(), "nothing is built for a level the handler leaves out")

	h = &slogObsCounter{min: slog.LevelWarn}

	_, err = pipeline.Run(context.Background(), plan, pipeline.MemoryJournal(),
		pipeline.WithObservers(slogobs.New(slog.New(h), slogobs.Options{})))
	require.NoError(t, err)

	assert.Equal(t, int64(3), h.handle.Load(), "the warn message, the warned item, the warning, and nothing else")
}

func TestObserver_KeepsTheLoggersAttributes(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer

	logger := slog.New(slog.NewJSONHandler(&buf, nil)).With("component", "upgrader")
	plan := slogObsPlan(t, "upgrade", pipeline.Effect("apply", pipeline.StepFunc(nothing)))

	_, err := pipeline.Run(context.Background(), plan, pipeline.MemoryJournal(),
		pipeline.WithObservers(slogobs.New(logger, slogobs.Options{})))
	require.NoError(t, err)

	for _, r := range slogObsParse(t, &buf) {
		assert.Equal(t, "upgrader", r["component"])
	}
}

// The attributes of each kind are part of the API: a log query depends on
// them.
func TestObserver_AttributesAreStable(t *testing.T) {
	t.Parallel()

	plan := slogObsPlan(t, "upgrade",
		pipeline.Group("prepare", pipeline.Effect("backup", pipeline.StepFunc(slogObsBusy))),
		pipeline.Gate("continue", pipeline.GateOptions{Prompt: "Go on?", Approvers: []pipeline.Approver{always("ada")}}),
	)

	records, err := slogObsRun(t, plan, slogobs.Options{Output: true, Progress: true, Values: true})
	require.NoError(t, err)

	got := map[string][]string{}
	for _, r := range records {
		got[r.msg()] = r.keys()
	}

	assert.Equal(t, map[string][]string{
		"run.started":           {"attempt", "host", "path", "pid", "run"},
		"group.started":         {"path", "run"},
		"step.started":          {"path", "run"},
		"step.running":          {"path", "run", "try"},
		"starting":              {"kind", "path", "run"},
		"disk is nearly full":   {"kind", "path", "run"},
		"progress":              {"current", "key", "message", "path", "run", "started", "total"},
		"copied a":              {"kind", "path", "run", "stream"},
		"value":                 {"key", "path", "run", "value"},
		"item":                  {"item", "item_status", "message", "path", "run"},
		"the snapshot is large": {"kind", "path", "run", "try"},
		"custom":                {"data", "path", "run", "type"},
		"step.finished":         {"ms", "outcome", "path", "run"},
		"group.finished":        {"ms", "outcome", "path", "run"},
		"gate.waiting":          {"path", "prompt", "run"},
		"gate.released":         {"by", "path", "run", "who"},
		"run.finished":          {"ms", "outcome", "path", "run"},
	}, got)
}

// One observer can watch several runs at once, from their own goroutines,
// and steps of a parallel group within each.
func TestObserver_ServesRunsAtOnce(t *testing.T) {
	t.Parallel()

	var buf slogObsSyncBuffer

	o := slogobs.New(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})),
		slogobs.Options{Output: true, Progress: true, Values: true})

	steps := make([]pipeline.Element, 0, 8)
	for i := range 8 {
		steps = append(steps, pipeline.Effect(fmt.Sprintf("s%d", i), pipeline.StepFunc(slogObsBusy)))
	}

	plan := slogObsPlan(t, "fleet", pipeline.Group("nodes", steps...).Parallel(0))

	var wg sync.WaitGroup

	for range 4 {
		wg.Go(func() {
			_, err := pipeline.Run(context.Background(), plan, pipeline.MemoryJournal(), pipeline.WithObservers(o))
			assert.NoError(t, err)
		})
	}

	wg.Wait()

	runs := map[any]int{}

	for line := range strings.Lines(buf.String()) {
		var r slogObsRecord

		require.NoError(t, json.Unmarshal([]byte(line), &r), line)

		if r.msg() == "step.finished" {
			runs[r["run"]]++
		}
	}

	assert.Len(t, runs, 4)

	for run, n := range runs {
		assert.Equal(t, 8, n, "run %v", run)
	}
}

// slogObsSyncBuffer is a buffer that several handlers can share.
type slogObsSyncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *slogObsSyncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

func (b *slogObsSyncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

// NewObserver writes a run to a structured logger. Here the records'
// time, attempt ID, process and host are left out, so the output stays the
// same from one run to the next.
func ExampleNew() {
	migrate := func(_ context.Context, sc *pipeline.StepContext) error {
		sc.Info("applying 3 migrations")

		return putValue(sc, "version", 42)
	}

	plan, err := pipeline.NewPlan("deploy",
		pipeline.Effect("migrate", pipeline.StepFunc(migrate)),
		pipeline.Gate("approve", pipeline.GateOptions{Prompt: "Release?", Approvers: []pipeline.Approver{always("ada")}}),
		pipeline.Effect("release", pipeline.StepFunc(func(context.Context, *pipeline.StepContext) error {
			return errors.New("registry unreachable")
		})),
	)
	if err != nil {
		fmt.Println(err)

		return
	}

	drop := func(_ []string, a slog.Attr) slog.Attr {
		switch a.Key {
		case slog.TimeKey, "run", "pid", "host":
			return slog.Attr{}
		}

		return a
	}
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{ReplaceAttr: drop}))

	_, err = pipeline.Run(context.Background(), plan, pipeline.MemoryJournal(),
		pipeline.WithObservers(slogobs.New(logger, slogobs.Options{})),
		pipeline.WithClock(readyNow{}))
	fmt.Println("error:", err)

	// Output:
	// level=INFO msg=run.started path=deploy attempt=1
	// level=INFO msg=step.started path=deploy/migrate
	// level=INFO msg="applying 3 migrations" path=deploy/migrate kind=message
	// level=INFO msg=value path=deploy/migrate key=version
	// level=INFO msg=step.finished path=deploy/migrate outcome=passed ms=0
	// level=INFO msg=step.started path=deploy/approve
	// level=INFO msg=gate.waiting path=deploy/approve prompt=Release?
	// level=INFO msg=gate.released path=deploy/approve by=example who=ada
	// level=INFO msg=step.finished path=deploy/approve outcome=passed ms=0
	// level=INFO msg=step.started path=deploy/release
	// level=ERROR msg=step.finished path=deploy/release outcome=failed ms=0 error="registry unreachable" error_kind=error
	// level=ERROR msg=run.finished path=deploy outcome=failed ms=0 error="deploy/release: registry unreachable" error_kind=error
	// error: deploy/release: registry unreachable
}

func TestObserver_LogsWhyAStepWasSkipped(t *testing.T) {
	t.Parallel()

	done := pipeline.StepFuncs{
		Run:   nothing,
		Check: func(context.Context, *pipeline.StepContext) (bool, error) { return true, nil },
	}
	plan := slogObsPlan(t, "deploy", pipeline.Effect("apply", done.Step()))

	records, err := slogObsRun(t, plan, slogobs.Options{})
	require.NoError(t, err)

	apply := slogObsFind(t, records, "step.finished", "deploy/apply")
	assert.Equal(t, "INFO", apply.level())
	assert.Equal(t, "skipped", apply["outcome"])
	assert.Equal(t, "done", apply["reason"])
}

func TestObserver_ChoosesTheLevel(t *testing.T) {
	t.Parallel()

	tests := []struct {
		event pipeline.Event
		want  string
	}{
		{pipeline.Event{Kind: pipeline.EventRunFinished, Outcome: pipeline.OutcomePassed}, "INFO"},
		{pipeline.Event{Kind: pipeline.EventRunFinished, Outcome: pipeline.OutcomeStopped}, "WARN"},
		{pipeline.Event{Kind: pipeline.EventRunFinished, Outcome: pipeline.OutcomeCancelled}, "ERROR"},
		{pipeline.Event{Kind: pipeline.EventGroupFinished, Outcome: pipeline.OutcomeStopped}, "WARN"},
		{pipeline.Event{Kind: pipeline.EventStepFinished, Outcome: pipeline.OutcomeSkipped}, "INFO"},
		{pipeline.Event{Kind: pipeline.EventUndoFinished, Outcome: pipeline.OutcomeUndone}, "INFO"},
		{pipeline.Event{Kind: pipeline.EventUndoFinished, Outcome: pipeline.OutcomeSkipped}, "INFO"},
		{pipeline.Event{Kind: pipeline.EventItem, ItemStatus: pipeline.ItemPassed}, "INFO"},
		{pipeline.Event{Kind: pipeline.EventItem, ItemStatus: pipeline.ItemSkipped}, "INFO"},
		{pipeline.Event{Kind: pipeline.EventItem, ItemStatus: pipeline.ItemWarned}, "WARN"},
		{pipeline.Event{Kind: pipeline.EventItem, ItemStatus: pipeline.ItemFailed}, "ERROR"},
		{pipeline.Event{Kind: pipeline.EventMessage, Level: pipeline.LevelInfo}, "INFO"},
		{pipeline.Event{Kind: pipeline.EventMessage, Level: pipeline.LevelWarn}, "WARN"},
		{pipeline.Event{Kind: pipeline.EventGroupReset}, "INFO"},
		{pipeline.Event{Kind: pipeline.EventStopRequested}, "INFO"},
		{pipeline.Event{Kind: "kind.from-a-newer-release"}, "INFO"},
	}

	for _, tt := range tests {
		var buf bytes.Buffer

		o := slogobs.New(slog.New(slog.NewJSONHandler(&buf, nil)), slogobs.Options{})
		o.OnEvent(context.Background(), tt.event)

		records := slogObsParse(t, &buf)
		require.Len(t, records, 1, "%+v", tt.event)
		assert.Equal(t, tt.want, records[0].level(), "%+v", tt.event)
	}
}

// The slog observer logs the targets a step names in one record, at Info.
func TestObserver_LogsTargets(t *testing.T) {
	t.Parallel()

	plan := slogObsPlan(t, "deploy", pipeline.Effect("apply", pipeline.StepFunc(func(_ context.Context, sc *pipeline.StepContext) error {
		items := sc.NewItems("node1", "node2")
		items.Add("node2", nil, "ok")
		items.Add("node1", nil, "ok")

		return items.Err()
	})))

	records, err := slogObsRun(t, plan, slogobs.Options{})
	require.NoError(t, err)

	var targets []slogObsRecord

	for _, r := range records {
		if r.msg() == "targets" {
			targets = append(targets, r)
		}
	}

	require.Len(t, targets, 1)
	assert.Equal(t, "INFO", targets[0].level())
	assert.Equal(t, []string{"item_status", "path", "run", "targets"}, targets[0].keys())
	assert.Equal(t, "pending", targets[0]["item_status"])
	assert.Equal(t, []any{"node1", "node2"}, targets[0]["targets"])
}

func TestObserver_LogsWhatItResumes(t *testing.T) {
	t.Parallel()

	logged := func(e pipeline.Event) slogObsRecord {
		var buf bytes.Buffer

		logger := slog.New(slog.NewJSONHandler(&buf, nil))
		slogobs.New(logger, slogobs.Options{}).OnEvent(context.Background(), e)

		records := slogObsParse(t, &buf)
		require.Len(t, records, 1)

		return records[0]
	}

	r := logged(pipeline.Event{
		Kind: pipeline.EventRunStarted, Run: "r2", Path: "upgrade", Attempt: 2, PID: 7,
		Resumes: &pipeline.ResumeInfo{Run: "r1", Attempt: 1, Interrupted: true, InFlight: []string{"upgrade/apply"}},
	})
	assert.Equal(t, "run.started", r.msg())
	assert.Equal(t, []string{
		"attempt", "path", "pid", "resumes_attempt", "resumes_in_flight", "resumes_interrupted", "resumes_run", "run",
	}, r.keys())
	assert.Equal(t, "r1", r["resumes_run"])
	assert.InDelta(t, 1, r["resumes_attempt"], 0)
	assert.Equal(t, true, r["resumes_interrupted"])
	assert.Equal(t, []any{"upgrade/apply"}, r["resumes_in_flight"])

	r = logged(pipeline.Event{
		Kind: pipeline.EventRunStarted, Run: "r3", Path: "upgrade", Attempt: 3, Rollback: true,
		Resumes: &pipeline.ResumeInfo{Run: "r2", Attempt: 2, Rollback: true, Outcome: pipeline.OutcomeFailed},
	})
	assert.Equal(t, []string{
		"attempt", "path", "pid", "resumes_attempt", "resumes_outcome", "resumes_rollback", "resumes_run", "rollback", "run",
	}, r.keys())
	assert.Equal(t, "failed", r["resumes_outcome"])
	assert.Equal(t, true, r["resumes_rollback"])

	// A first attempt has none of them.
	r = logged(pipeline.Event{Kind: pipeline.EventRunStarted, Run: "r1", Path: "upgrade", Attempt: 1})
	assert.Equal(t, []string{"attempt", "path", "pid", "run"}, r.keys())
}
