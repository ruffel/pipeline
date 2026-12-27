# pipeline

[![Go Reference](https://pkg.go.dev/badge/github.com/ruffel/pipeline.svg)](https://pkg.go.dev/github.com/ruffel/pipeline)
[![CI](https://github.com/ruffel/pipeline/actions/workflows/ci.yaml/badge.svg)](https://github.com/ruffel/pipeline/actions/workflows/ci.yaml)

Durable, resumable pipelines for Go.

Plan it, run it, kill it, resume it, roll it back, and watch it from another
terminal, all recorded in one journal file, with no server. It is for tools
that operators run against real systems: installers, upgrades, migrations,
failovers, data repairs.

![A run that fails, is resumed, and is then rolled back](./.vhs/demo.gif)

The recording is [examples/01-quickstart](./examples/01-quickstart): a run fails
part-way, the next run carries on from the failure, a rollback undoes all of
it, and the journal remembers each attempt.

It sits between a script and a workflow engine:

- Scripts and `errgroup` keep no record, so they can't resume after a failure
  or roll back.
- Workflow engines such as Temporal are durable, but need a server or a
  database.
- pipeline is a library: your tool links it, and the record is a file.

[DESIGN.md](./DESIGN.md) says why it works the way it does, and what it
deliberately leaves out. The [API reference](https://pkg.go.dev/github.com/ruffel/pipeline)
documents every type and function.

This page builds the program in the recording a step at a time, then goes
further:

1. [A first pipeline](#a-first-pipeline): a plan, two steps and a run.
2. [Make it resumable](#make-it-resumable): a journal file, and steps that can
   tell whether their work is done.
3. [Make it undoable](#make-it-undoable): steps that can reverse their work.
4. [A tool around it](#a-tool-around-it): `run`, `rollback` and `status`
   commands.
5. [Writing steps](#writing-steps): the rules every step keeps, and what a
   step has to hand.
6. [Bigger plans](#bigger-plans): groups, parallel work, failure handlers and
   approval gates, with an `approve` command.
7. [Inputs](#inputs): what the plan is built from, secrets, and reading them
   back on a resume.
8. [Operating a run](#operating-a-run): stopping it, in stages too, watching
   it and reading its status from another terminal.

The [reference](./docs/reference.md) has the rules in full, and
[recipes](./docs/recipes.md) has steps and wrappers to copy, such as one that
runs a command on hosts over SSH.

## Install

```bash
go get github.com/ruffel/pipeline
```

The styled terminal view is a separate module, so its dependencies stay opt-in:

```bash
go get github.com/ruffel/pipeline/observers/terminal
```

It needs Go 1.26, and is for Linux, macOS and the BSDs. It builds on Windows,
but `OpenJournal` returns an error there, so a run can only use a
`MemoryJournal`.

## Limits

Worth knowing before a tool depends on it:

- **One machine.** A journal is a file on one host's disk, and its lock keeps
  out other writers on that host. Whether the lock holds between machines
  that share the file depends on the filesystem, and is not to be relied on.
  To resume a run on another host, copy the journal there while nothing has it
  open.
- **One user.** The journal, and the directory beside it that `Approve` and
  `RequestStop` write to, can be read and written only by the user who started
  the run. Viewers and approvers run as that user, and the name given with a
  stop or an approval is whatever the requester says.
- **One operation per journal.** A journal grows with every attempt and is
  never rotated or compacted. Once its latest attempt is a run that passed,
  `Run` refuses it with `ErrAlreadyComplete`: start a new journal for the next
  operation.
- **Every attempt records the plan again.** An attempt's `run.started` event
  holds the whole plan and the inputs, and the inputs alone may come to
  `MaxInputsBytes`, 4 MiB. A journal resumed again and again grows by that
  much each time, and `Inspect` reads all of it. Don't have an automated loop
  resume one journal over and over: stop after a few failed attempts, and
  leave the rest to an operator.
- **A plan fixed before it runs.** There are no loops, and nothing adds steps
  during a run. Anything dynamic is worked out first and passed in with
  `WithInputs`.
- **Damage is refused, not repaired.** `OpenJournal` removes the half-written
  last line a crash can leave. It checks every other line, and refuses one
  that is not a valid event with `ErrJournalCorrupt`, naming the file and the
  line, and leaves the file as it was. `Inspect` passes over the contents of
  output and messages without decoding them, for speed, as `Follow` does with
  old ones under `HistoryLifecycle` unless `HistoryInclude` lists them, so
  only `OpenJournal` finds damage there.
  A journal written by a newer release returns `ErrJournalTooNew`: upgrade the
  program reading it.

## A first pipeline

A plan is a list of named steps, and the simplest step is a function:

```go
package main

import (
	"context"
	"fmt"
	"os"

	"github.com/ruffel/pipeline"
)

func main() {
	plan, err := pipeline.NewPlan("publish",
		pipeline.Effect("style.css", pipeline.StepFunc(style)),
		pipeline.Effect("index.html", pipeline.StepFunc(index)),
	)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	_, err = pipeline.Run(context.Background(), plan, pipeline.MemoryJournal(),
		pipeline.WithObservers(pipeline.NewPlainObserver(os.Stdout)))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func style(_ context.Context, sc *pipeline.StepContext) error {
	sc.Info("writing style.css")

	return os.WriteFile("style.css", []byte("h1 { color: teal }\n"), 0o600)
}

func index(_ context.Context, sc *pipeline.StepContext) error {
	sc.Info("writing index.html")

	return os.WriteFile("index.html", []byte("<h1>hello</h1>\n"), 0o600)
}
```

```text
$ go run .
▶ publish
    │ style.css: [INFO] writing style.css
  ✓ style.css
    │ index.html: [INFO] writing index.html
  ✓ index.html
✓ publish passed
```

- **`NewPlan`** checks the plan and returns it. Nothing has run yet.
- **`Effect`** marks a step as one that changes something. There are [two
  other kinds](#three-kinds-of-step). `StepFunc` makes a step of a function.
- **`Run`** runs the steps in order, stops at the first one that fails, and
  returns its error.
- **The observer** shows the run. `NewPlainObserver` writes these lines, and
  there is a [styled terminal view and a JSON one](#observers).
- **`MemoryJournal`** keeps the record of the run in memory, so it is lost when
  the program ends. The next step changes that.

The whole program so far is
[examples/internal/readme/first](./examples/internal/readme/first/main.go).

## Make it resumable

Give `Run` a file journal in place of the memory one. This replaces the call
to `Run`, and the error check after it stays:

```go
	j, err := pipeline.OpenJournal("site.jsonl")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	_, err = pipeline.Run(context.Background(), plan, j,
		pipeline.WithObservers(pipeline.NewPlainObserver(os.Stdout)))
	j.Close()
```

Every outcome is now written to `site.jsonl`, and synced, before the run moves
on. Calling `Run` again with the same plan and the same journal doesn't start
over. It starts a new **attempt**, which does only what is left.

To see that, make the second step fail on the first attempt (and import
`errors`):

```go
func index(_ context.Context, sc *pipeline.StepContext) error {
	if sc.Attempt() == 1 {
		return errors.New("disk full")
	}

	sc.Info("writing index.html")

	return os.WriteFile("index.html", []byte("<h1>hello</h1>\n"), 0o600)
}
```

```text
$ go run .
▶ publish
    │ style.css: [INFO] writing style.css
  ✓ style.css (10ms)
  ✗ index.html — disk full (4ms)
✗ publish failed — publish/index.html: disk full (23ms)
publish/index.html: disk full
exit status 1

$ go run .
▶ publish
  ↻ resuming after attempt 1, which failed
  ⊘ style.css — earlier-attempt
    │ index.html: [INFO] writing index.html
  ✓ index.html (4ms)
✓ publish passed (12ms)
```

The second attempt skipped `style.css`, because the journal says it passed, and
ran `index.html`, which had failed. A third `go run .` is refused with
`ErrAlreadyComplete`, "the journal's latest attempt already passed": the
operation is finished.

It is the same when the process dies instead of failing. After a crash, a
`kill -9` or a reboot, the next run carries on from the journal. A step that
was running when the process died is run again, so **a step's `Run` must be
safe to call again** on work it has already partly done.

The whole program so far is
[examples/internal/readme/resumable](./examples/internal/readme/resumable/main.go).

### Steps that check their own work

The journal knows what the run did. It can't know what has happened to the
system since: `style.css` is skipped even if somebody has deleted it. A step
that can tell whether its work is done says so with a `Check` method. A
function can't have one, so the step becomes a type:

```go
// file is a step that writes one file.
type file struct{ path, content string }

func (f file) Run(_ context.Context, sc *pipeline.StepContext) error {
	sc.Info("writing " + f.path)

	return os.WriteFile(f.path, []byte(f.content), 0o600)
}

// Check reports whether the file is already as it should be.
func (f file) Check(context.Context, *pipeline.StepContext) (bool, error) {
	got, err := os.ReadFile(f.path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}

	return string(got) == f.content, err
}
```

One type now serves both steps: `Effect` takes any step, not only a
function. Delete the two functions, the failure with them, and import
`io/fs`:

```go
	plan, err := pipeline.NewPlan("publish",
		pipeline.Effect("style.css", file{"style.css", "h1 { color: teal }\n"}),
		pipeline.Effect("index.html", file{"index.html", "<h1>hello</h1>\n"}),
	)
```

The journal from the last run is finished with, so remove it to start a new
operation. The two files are still there:

```text
$ rm site.jsonl
$ go run .
▶ publish
  ⊘ style.css — done (1ms)
  ⊘ index.html — done (1ms)
✓ publish passed (10ms)
```

Nothing was written, because each step asked the disk first. `Check` runs
before every `Run`, on a first attempt too, and it must not change anything. A
step whose file had gone would be run again, whatever a journal said.

Two things `Check` is not:

- **It is not a check of `Run`'s work.** Nothing calls it after a `Run` that
  returned nil: the step has passed. A step that must be verified once it is
  done verifies it at the end of its own `Run`, or is followed by an `Observe`
  step. And a passed `Effect` step with no `Check` is taken at the journal's
  word when a later attempt resumes.
- **`false` is not "don't know".** It sends the step on to `Run`. When `Check`
  can't reach the system, or finds something `Run` should not be let loose on,
  such as work half done by hand, it returns an error, and the step fails with
  nothing changed. The `Check` above returns the error from a file it could
  not read, and `false` only for one that is missing or stale, which writing
  it again puts right.

The whole program so far is
[examples/internal/readme/checked](./examples/internal/readme/checked/main.go).

### Three kinds of step

`Effect` is one of three kinds. The kind says what a later attempt does with a
step that has already passed:

| Kind      | For                                       | Once it has passed, a later attempt…                     |
| --------- | ----------------------------------------- | -------------------------------------------------------- |
| `Effect`  | Work that changes the system once         | Checks it again if it has a `Check`, otherwise skips it  |
| `Ensure`  | A setting that can drift between attempts | Applies it again, until its group has passed             |
| `Observe` | Reading the system, such as health checks | Runs it again                                            |

Make a health check an `Observe` step, so that a resumed run makes it again.
Make a setting that something else can change back between attempts, such as a
maintenance mode, an `Ensure` step. An `Ensure` step is applied again only
while its group is unfinished: put one that must hold for the whole run at the
root of the plan. [Resume rules](./docs/reference.md#resume-rules) has every case.

## Make it undoable

A step that can reverse its work says how with an `Undo` method:

```go
// Undo removes the file. A file already gone is not an error: Undo can be
// called twice.
func (f file) Undo(_ context.Context, sc *pipeline.StepContext) error {
	sc.Info("removing " + f.path)

	err := os.Remove(f.path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	return err
}
```

`Rollback` takes what `Run` takes, the same plan and the same journal, so one
argument can choose between them. This replaces the call to `Run` again:

```go
	do := pipeline.Run
	if len(os.Args) > 1 && os.Args[1] == "rollback" {
		do = pipeline.Rollback
	}

	_, err = do(context.Background(), plan, j,
		pipeline.WithObservers(pipeline.NewPlainObserver(os.Stdout)))
```

Remove `site.jsonl` and the two files to start from nothing, run it, and then
roll it back:

```text
$ go run . rollback
▶ publish (rollback)
    │ index.html: [INFO] removing index.html
  ↶ index.html undone (1ms)
    │ style.css: [INFO] removing style.css
  ↶ style.css undone (1ms)
✓ publish rolled back (11ms)
```

Nobody wrote a reverse plan. `Rollback` reads the journal, and:

- **It undoes the steps whose `Run` was called, last one first.** A step that
  `Check` found already done when it was first reached was never run, so it is
  left alone: a rollback undoes what the operation did, and nothing else. That
  is why this one started from nothing. Rolling back the operation before it,
  which wrote no files, is refused with `ErrNothingToRollBack`: there is
  nothing to roll back, and nothing is written to the journal.
- **A step with no `Undo` is reported and keeps its outcome.** The rollback
  carries on, and still passes. Mark a step `Irreversible()` if a rollback
  must not go back past it, and `NoUndo(reason)` if another step's `Undo`
  takes its work back. `WithStrictUndo()` refuses a rollback that would pass
  a step with neither.
- **It is an attempt like any other.** If an `Undo` fails, call `Rollback`
  again and it carries on from that step. Like `Run`, an `Undo` must be safe
  to call again.
- **After a rollback, `Run` does again what it undid.**

[Rollback rules](./docs/reference.md#rollback-rules) has the rest.

The whole program so far is
[examples/internal/readme/undoable](./examples/internal/readme/undoable/main.go).

## A tool around it

A tool wants three commands: one to run or resume, one to roll back, and one
to say where things stand. Each is a few lines around the journal.

`run` is the same call for a first run and for a resume. What matters is what
it tells the operator when it doesn't pass:

```go
const journal = "site.jsonl"

func run(ctx context.Context, plan *pipeline.Plan, view pipeline.Observer) error {
	j, err := pipeline.OpenJournal(journal)
	if err != nil {
		return err // ErrJournalBusy: another process is running it
	}
	defer j.Close()

	// Ctrl-C stops the run once its running step finishes.
	stopper := pipeline.NewStopper()
	defer pipeline.HandleSignals(stopper, pipeline.SignalOptions{})()

	res, err := pipeline.Run(ctx, plan, j, pipeline.WithObservers(view), pipeline.WithStopper(stopper))

	switch {
	case err == nil:
		return nil
	case errors.Is(err, pipeline.ErrAlreadyComplete):
		return errors.New("already published: roll it back, or use a new journal to publish again")
	case errors.Is(err, pipeline.ErrRollbackUnfinished):
		return errors.New("a rollback has not finished: run rollback again")
	case res == nil:
		return err // refused before anything ran: a changed plan, or a busy journal
	case res.Outcome == pipeline.OutcomeStopped, res.Outcome == pipeline.OutcomeCancelled:
		return fmt.Errorf("%s: run again to resume: %w", res.Outcome, err)
	default:
		return fmt.Errorf("failed: fix the cause and run again to resume, or roll back: %w", err)
	}
}
```

`Run` returns nil when everything passed. Otherwise its error is the cause:
the failed steps' errors, each in a `StepError` with its path, or the
journal's own error if it could not be written. `res.Outcome` says how the
attempt ended, `failed`, `stopped` or `cancelled`, and `res` is nil when
`Run` refuses the journal before starting an attempt. `run` wraps the error
rather than replacing it, so the operator sees the cause as well as what to
do next.

`rollback` has nothing to work from without a journal, so it opens one with
`OpenExistingJournal`, which creates nothing: `OpenJournal` would create an
empty one at a mistyped path. With no journal there, its error matches
`ErrNoJournal`:

```go
func rollback(ctx context.Context, plan *pipeline.Plan, view pipeline.Observer) error {
	j, err := pipeline.OpenExistingJournal(journal)

	switch {
	case errors.Is(err, pipeline.ErrNoJournal):
		return fmt.Errorf("no journal at %s: nothing has been published from here", journal)
	case err != nil:
		return err
	}

	defer j.Close()

	_, err = pipeline.Rollback(ctx, plan, j, pipeline.WithObservers(view))
	if errors.Is(err, pipeline.ErrNothingToRollBack) {
		return errors.New("nothing to roll back: nothing was published, or it has been rolled back")
	}

	return err // if an Undo failed, rollback again carries on from it
}
```

`status` needs no plan and no lock. `Inspect` reads the journal, even while a
run is writing it, and `DescribeState` renders what it finds: every attempt,
the plan with where each group and step stands, the warnings, and what to do
next:

```go
func status() error {
	st, err := pipeline.Inspect(journal)

	switch {
	case errors.Is(err, pipeline.ErrNoJournal):
		return fmt.Errorf("no journal at %s: nothing has been published from here", journal)
	case err != nil:
		return err
	}

	fmt.Print(pipeline.DescribeState(st)) // "nothing has run yet" for an empty journal

	return nil
}
```

A `main` then only builds the plan and picks a command by its first argument.
`run` and `rollback` open the journal themselves, so the earlier
`OpenJournal` goes. The whole program is
[examples/internal/readme/tool](./examples/internal/readme/tool/main.go).

The journal is the record that a resume and a rollback work from, so a tool
should never tell its operator to delete one that isn't finished with.

[examples/01-quickstart](./examples/01-quickstart) is this program with two
more steps, a check that reads each file back, the styled terminal view and a
`-fail` flag. It is what the recording at the top shows:

```bash
cd examples/01-quickstart
go run . run -fail index.html   # fails part-way
go run . run                    # resumes: only what is left
go run . status
go run . rollback               # undoes it, last step first
```

```text
attempt 1  run       failed
attempt 2  run       passed

passed       publish
skipped      ├── style.css  (done)
skipped      ├── script.js  (done)
passed       ├── index.html
passed       └── verify

next: nothing to do; rollback undoes it
```

A step reads `skipped` when a run found its work already done, which is as
good as `passed`, and says `done` beside it:
[Reading the status](#reading-the-status) says how to tell.

Later sections add to the tool: an `approve` command for a
[gate](#gates), and a `--stop-after` flag to run it
[in stages](#stopping).

## How it fits together

That is the whole model. Its parts have names:

- A **plan** is a tree of groups and steps, built once and validated by
  `NewPlan`. It is data: `Describe` renders it before anything changes, and it
  doesn't change during a run.
- Every element has a **path**: the root's name, then each group's down to
  its own, so `NewPlan("upgrade", Effect("backup", …))` makes
  `upgrade/backup`. The path is its identity.
- A **name** may use only letters, digits, `.`, `_` and `-`, and starts with
  a letter or digit. A value such as `db1:5432`, an IPv6 address or
  `eu-west/a` is not a name, and `NewPlan` refuses it: map it to a safe name,
  and keep the value in `Labels` or `Description`.
- A **step** is your code: a value with a `Run` method, and optionally `Check`
  and `Undo`.
- A **journal** is the record of one operation: an append-only file of events.
  Every outcome is written to it before the run moves on.
- Each call to `Run` or `Rollback` on a journal is an **attempt**. The first
  attempt starts the operation, and later ones resume it or undo it, by reading
  what the journal says earlier attempts did.
- **Observers** are told each event after it is stored. They show the run; they
  are never the record.

```text
 your tool ── Run / Rollback ──▶ journal file ◀── Follow / Inspect ── viewers
                                      ▲
            journal.control/ ◀── Approve / RequestStop ── other terminals
```

Everything else follows from the journal being the one record: resume reads
it, rollback reads it, and so does a viewer in another process.

## Writing steps

### Rules for a step

Every step keeps these, whatever it does:

- **`Run` and `Undo` can be called again on work they already did.** A process
  can die after a step changed the system and before the journal says so, and
  the next attempt calls it again. Make each safe to repeat: create only what
  is missing, and treat something already gone as removed.
  `pipelinetest.CheckIdempotent` tests a step for it.
- **Watch the context.** It is the only way a step is stopped: a `Timeout`, a
  cancel and a second Ctrl-C all cancel it. A step that returns after that has
  failed, whatever it returns. Pass `ctx` to everything that can block.
- **`Check` only looks.** It runs before every `Run` and must change nothing.
  Return `false` only when calling `Run` now is the right thing to do. When it
  can't tell, return an error, and the step fails with nothing changed.
- **Record before acting.** What an `Undo` or a later attempt will need, such
  as where a backup goes, is stored with `Record` before the step makes the
  change. Messages and output are best-effort: a crash can lose the last of
  them.
- **Nothing secret in a recorded value, an item's ID, a label or a path.**
  Input `Secret`s, and what a `WithRedactor` function catches, are masked in
  messages, output, errors and event data, and nowhere else. `Record` and
  `Item` refuse an input `Secret`'s value with `ErrSecretRecorded`, as event
  data does one in an object's key or a number.
- **A wrapper forwards `Check` and `Undo`.** They are found on the value given
  to the plan, so a step that wraps another, such as one that adds logging,
  loses them unless it has them too. `Wrap` and `WrapWith` build one that
  keeps them, as [Steps from functions](#steps-from-functions) shows.
  `Describe` shows what each step has.

### Steps from functions

A step need not be a type of its own. `StepFuncs` builds one from a `Run`
function, and a `Check` and an `Undo` if you set them. The step has only the
ones set:

```go
// writeConfig writes a file, unless it is already as it should be.
func writeConfig(path, content string) pipeline.Step {
	return pipeline.StepFuncs{
		Run: func(_ context.Context, sc *pipeline.StepContext) error {
			sc.Info("writing " + path)

			return os.WriteFile(path, []byte(content), 0o600)
		},
		Check: func(context.Context, *pipeline.StepContext) (bool, error) {
			got, err := os.ReadFile(path)
			if errors.Is(err, fs.ErrNotExist) {
				return false, nil
			}

			return string(got) == content, err
		},
	}.Step()
}
```

`WrapWith` puts something around another step's `Run`, such as logging or a
metric. The step it returns has the other step's own `Check` and `Undo`, and
no others:

```go
// timed reports how long a step's Run takes.
func timed(inner pipeline.Step) pipeline.Step {
	return pipeline.WrapWith(inner, pipeline.StepHooks{
		Run: func(ctx context.Context, sc *pipeline.StepContext, next pipeline.StepFunc) error {
			start := sc.Now()
			err := next(ctx, sc)
			sc.Info(fmt.Sprintf("took %s", sc.Now().Sub(start).Round(time.Millisecond)))

			return err
		},
	})
}
```

`next` is the inner step's `Run`. The wrapper decides whether to call it, and
what to return. It tells the time with `sc.Now`, on the run's clock, so a
test's fake clock times it too.

`StepHooks` takes a hook around `Check` and one around `Undo` too.
[Recipes](./docs/recipes.md) has a wrapper built with it, and two more: one
that [classifies errors](./docs/recipes.md#classifying-errors), giving each
step's failure a code and details from the tool's own classifiers, and one
that leaves an `Ensure` or `Effect` step
[standing](./docs/recipes.md#a-step-left-standing) once a later step has
started.

### What a step has to hand

Beyond `Info`, a step's `StepContext` has a few things that most tools need
sooner or later:

- **`sc.NewItems(ids...)`** gives a step that works on many targets a result
  for each, and its `Err` fails the step at the end if any of them failed.
  The IDs name the targets up front, as pending, so a viewer can draw "2 of 3
  nodes back".
- **`sc.Heartbeat(key, interval, fn)`** reports that a call which may be
  silent for minutes is still running, so it can be told from a hung one.
- **`sc.Sleep` and `sc.Now`** wait and tell the time on the run's clock, so a
  step's waits and its `Timeout` agree, and a test's fake clock drives both:
  [What a step can do](./docs/reference.md#what-a-step-can-do) has a step
  that waits for a service to come up.
- **`sc.Logger()`** is a `*slog.Logger` to give a library that logs: its
  records become the step's messages, redacted as they are.

```go
// restartAll restarts the app on every node with one call, which answers
// node by node as each comes back.
type restartAll struct {
	fleet *fleet
	nodes []string
}

func (r restartAll) Run(ctx context.Context, sc *pipeline.StepContext) error {
	// Every node is shown as pending until it answers.
	items := sc.NewItems(r.nodes...)

	// The call can be silent for minutes: report that it is still running.
	err := sc.Heartbeat("restart", 30*time.Second, func() error {
		return r.fleet.restart(ctx, r.nodes, func(node string, err error) {
			items.Add(node, err, "restarted")
		})
	})
	if err != nil {
		return err
	}

	// A node that failed, or never answered, fails the step.
	return items.Err()
}
```

[What a step can do](./docs/reference.md#what-a-step-can-do) lists all of
the `StepContext`, with the rules of each.

### Running a command

Most steps in an installer or an upgrade run a program. Give it the step's
context, so that its `Timeout`, a cancel or a second Ctrl-C kills it, and
`sc.Stdout()` and `sc.Stderr()`, so that each line it prints is recorded in
the journal with secrets masked. The program has to be safe to run again too:
`systemctl restart` is; a command that isn't needs a `Check` that asks first.

[Running a command](./docs/recipes.md#running-a-command) has the step in full,
with what `exec.CommandContext` alone gets wrong: a process the program
started goes on running after a cancel, and output it left open can keep the
step from ever returning.
[Running a command with invoke](./docs/recipes.md#running-a-command-with-invoke)
does the same with a library that also reaches hosts over SSH.

## Bigger plans

A real plan has structure: checks first, work in batches, an approval before
the risky part. Steps go in groups, and a group is built by a function:

```go
func newPlan(c *cluster) (*pipeline.Plan, error) {
	return pipeline.NewPlan("upgrade",
		prechecks(c),
		pipeline.Effect("backup", backup{c}),
		nodes("canary", c, c.nodes[:1]),
		pipeline.Gate("continue", pipeline.GateOptions{
			Prompt:    "The canary is upgraded. Upgrade the rest?",
			Approvers: []pipeline.Approver{pipeline.StdinApprover()},
		}),
		nodes("rest", c, c.nodes[1:]),
		pipeline.Observe("verify", verify{c}),
	)
}

// prechecks only read the cluster, so a resumed run makes them again.
func prechecks(c *cluster) pipeline.GroupNode {
	return pipeline.Group("prechecks",
		pipeline.Observe("disk-space", diskSpace{c}),
		pipeline.Observe("ring-healthy", ringHealthy{c}),
	).Parallel(2)
}

// nodes upgrades a batch of nodes, two at a time.
func nodes(name string, c *cluster, batch []string) pipeline.GroupNode {
	groups := make([]pipeline.Element, 0, len(batch))

	for _, n := range batch {
		groups = append(groups, node(c, n))
	}

	return pipeline.Group(name, groups...).Parallel(2)
}

// node upgrades one node. If that fails, the node is put back on its old
// version, and a later attempt upgrades it from the start.
func node(c *cluster, name string) pipeline.GroupNode {
	return pipeline.Group(name,
		pipeline.Effect("drain", drain{c, name}),
		pipeline.Effect("packages", packages{c, name}).Tries(3, 10*time.Second),
		pipeline.Effect("restart", restart{c, name}).Timeout(2*time.Minute),
	).
		RecoverOnFailure(pipeline.Effect("restore", restore{c, name})).
		Labels(pipeline.Labels{"node": name})
}
```

`Describe` prints what that builds, before anything runs:

```text
upgrade
├── prechecks (parallel, limit 2)
│   ├── disk-space (observe)
│   └── ring-healthy (observe)
├── backup (effect, undo)
├── canary (parallel, limit 2)
│   └── node1
│       ├── drain (effect)
│       ├── packages (effect, 3 tries, 10s apart)
│       ├── restart (effect, timeout 2m0s)
│       └── restore (effect, recovers the group on failure)
├── continue (gate)
├── rest (parallel, limit 2)
│   ├── node2
│   │   ├── drain (effect)
│   │   ├── packages (effect, 3 tries, 10s apart)
│   │   ├── restart (effect, timeout 2m0s)
│   │   └── restore (effect, recovers the group on failure)
│   └── node3
│       ├── drain (effect)
│       ├── packages (effect, 3 tries, 10s apart)
│       ├── restart (effect, timeout 2m0s)
│       └── restore (effect, recovers the group on failure)
└── verify (observe)
```

### Groups

A group runs its children in order, or `Parallel(n)` at most `n` at a time.
`Parallel(0)` sets no limit, and a child that is itself a group counts as one.
Groups nest to any depth.

The plan itself is a group: `NewPlan` makes a sequential one. To give the
root settings of its own, such as running its children in parallel or a
failure handler for the whole run, build it with `Group` and pass it to
`NewPlanFromGroup`.

When a child fails, a group starts nothing new and lets running children
finish. In a `Parallel` group `CancelOnError` cancels them too: `NewPlan`
refuses it on a sequential group, where nothing else is running. With
`ContinueOnError` the group runs every child and fails at the end. A group has
one of the two, if any.

On a resume, a group that passed is skipped whole, with one exception: a group
that holds nothing but `Observe` steps, like `prechecks`, runs again, unless a
condition skips it, as the next section shows. So does an empty group, and a
failure handler doesn't count: a group of `Observe` steps with one still runs
again.

### Prechecks on a resume

Running a group of `Observe` steps again is right for most checks, but not for
one that is only true before the work starts. A check that every node of a
cluster is healthy fails once an attempt has taken a node down for its upgrade
and then failed: every resume fails the check, and none reaches the work that
would bring the node back. `SkipWhen` gives such a step or group a condition
that skips it:

```go
// prechecks read the whole cluster, which is right before the upgrade
// starts. Once it has, a node may be down until it is finished, and the
// checks would fail every resume before it reached the node.
func prechecks(c *cluster) pipeline.GroupNode {
	return pipeline.Group("prechecks",
		pipeline.Observe("disk-space", diskSpace{c}),
		pipeline.Observe("ring-healthy", ringHealthy{c}),
	).Parallel(2).SkipWhen(upgradeBegun)
}

// upgradeBegun skips the prechecks once an earlier attempt has reached the
// canary.
func upgradeBegun(sc *pipeline.SkipContext) (string, bool) {
	if sc.Prior("upgrade/canary").Status == pipeline.StatusNotReached {
		return "", false
	}

	return "the upgrade has begun: a node may be down until it is finished", true
}
```

The condition is asked each time an attempt reaches the group, before it
starts. It reads what `StepContext` reads of the run, `Prior`, `Recorded`,
`Inputs` and `Attempt`, and a `Record[T]` with `FromSkipContext`, and can
change nothing. A group it skips is recorded as `skipped` with reason
`condition`, after a message with the reason it gave, and nothing in it runs.
The skip is not the group passing, and the next attempt asks again.

Only an `Observe` step, or a group of nothing but those, can have a
condition: [Conditions that skip a check](./docs/reference.md#conditions-that-skip-a-check)
has the rules.

### When a group fails

A group can name one step to run when it fails. Which one depends on what a
resume should do:

- **`OnFailure(step)`** cleans up around the group's work, such as turning
  monitoring back on. The work itself is left as it is, and a later attempt
  resumes the group **from where it failed**.
- **`RecoverOnFailure(step)`** takes the group back to where it started, such
  as putting a node back on its old version. The group is reset, as if none of
  it had run, and a later attempt runs the whole group **from the start**.

The handler runs when the group fails, not when it is stopped, and the group
still fails afterwards.

Take care when an `OnFailure` step reverses one of the group's own steps, such
as turning a maintenance mode off again. That step is still recorded as passed,
and if it is an `Effect` with no `Check`, a resumed attempt skips it. Make it
an `Ensure` step, which is applied again whenever its group is entered, or give
it a `Check`.

### Passing values between steps

`Record` stores a small value in the journal, and `Recorded` reads it by the
path of the step that stored it: from a later step, a later attempt, or an
`Undo`. `Load` reads the step's own, and a path that is no step of the plan is
an error, `ErrUnknownPath`, not a value never recorded.

```go
func (b backup) Run(ctx context.Context, sc *pipeline.StepContext) error {
	archive := filepath.Join(b.c.backups, "upgrade.tar")
	if err := sc.Record("archive", archive); err != nil {
		return err
	}

	return b.c.archive(ctx, archive)
}

// Undo loads what its own Run recorded.
func (b backup) Undo(_ context.Context, sc *pipeline.StepContext) error {
	var archive string
	if found, err := sc.Load("archive", &archive); err != nil || !found {
		return err
	}

	return os.RemoveAll(archive)
}

// restore reads it from another step, by that step's path.
func (r restore) Run(ctx context.Context, sc *pipeline.StepContext) error {
	var archive string

	found, err := sc.Recorded("upgrade/backup", "archive", &archive)
	if err != nil {
		return err
	}

	if !found {
		return errors.New("no backup was recorded")
	}

	return r.c.restore(ctx, r.node, archive)
}
```

The value is stored before `Record` returns, so it is there even if the step
that recorded it is killed a moment later. Record what an `Undo` will need
before acting, not after.

`Record` is for small values, up to `MaxRecordBytes` in all for a step in
an attempt: record where a large result is kept, not the result.

A key and a path written out at every `Record` and `Recorded` are easy to
mistype. A `Record[T]` names the value once, with its type, for every step and
status command that stores or reads it:
[Typed recorded values and inputs](./docs/reference.md#typed-recorded-values-and-inputs).

### An order decided during the run

When the order of a group's children is only known part-way through the run,
such as which node holds a service's master and so goes last, `OrderFrom`
runs them in an order that an earlier step records.
[An order decided during the run](./docs/reference.md#an-order-decided-during-the-run) has
the rules and an example.

### Gates

A `Gate` waits for an approval before the run goes on, as `continue` does
between the two batches above. It can also give up waiting:

```go
pipeline.Gate("continue", pipeline.GateOptions{
	Prompt:    "The canary is upgraded. Upgrade the rest?",
	Approvers: []pipeline.Approver{pipeline.StdinApprover()},
	Timeout:   30 * time.Minute,
	OnTimeout: pipeline.TimeoutStop,
})
```

`StdinApprover` asks on the terminal, `LineApprover` on any reader and writer,
such as a socket, and `FileApprover` waits for a flag file.
`Approve` releases a gate from another process, by its path, so nothing has to
wait on a terminal. `Timeout` is optional. When it passes, `TimeoutStop` stops
the run, `TimeoutDecline` fails the gate, and `TimeoutContinue` releases it as
if approved. A gate released in an earlier attempt doesn't wait again.

A gate needs something that can release it: on a `MemoryJournal`, which
`Approve` can't reach, one that nothing could release is refused, or fails,
with `ErrGateUnreleasable`. An approver that can no longer answer, such as
`StdinApprover` with no terminal, withdraws, and the gate waits on for the
others. [Resume rules](./docs/reference.md#resume-rules) has the cases.

On a file journal, a tool gives its operator an `approve` command. Here the
publish tool of [A tool around it](#a-tool-around-it) waits for an approval
between the stylesheet and the page:

```go
	return pipeline.NewPlan("publish",
		pipeline.Effect("style.css", file{"style.css", "h1 { color: teal }\n"}),
		pipeline.Gate("go-live", pipeline.GateOptions{Prompt: "Publish index.html?"}),
		pipeline.Effect("index.html", file{"index.html", "<h1>hello</h1>\n"}),
	)
```

The run waits at `go-live` until `approve`, from another terminal, releases
it with `Approve`. That needs the gate's path, which the operator shouldn't
have to type when only one gate could be meant: `Next` lists the gates the
run is waiting at, from the journal, so `approve` picks the only one, and
names them all when a parallel group has several:

```go
func approve(ctx context.Context, gate string) error {
	if gate == "" {
		st, err := pipeline.Inspect(journal)

		switch {
		case errors.Is(err, pipeline.ErrNoJournal):
			return fmt.Errorf("no journal at %s: nothing has been published from here", journal)
		case err != nil:
			return err
		}

		waiting := st.Next().Gates

		switch len(waiting) {
		case 0:
			return errors.New("no gate is waiting for approval")
		case 1:
			gate = waiting[0].Path
		default:
			paths := make([]string, len(waiting))
			for i, g := range waiting {
				paths[i] = g.Path
			}

			return fmt.Errorf("%d gates are waiting: name one of %s", len(waiting), strings.Join(paths, ", "))
		}
	}

	err := pipeline.Approve(ctx, journal, gate, "publish approve")

	switch {
	case errors.Is(err, pipeline.ErrGateNotWaiting):
		return fmt.Errorf("%s is not waiting for approval", gate)
	case errors.Is(err, pipeline.ErrNotRunning):
		return fmt.Errorf("no run is waiting at %s: start one with publish run", gate)
	case err != nil:
		return err
	}

	fmt.Println("approved " + gate)

	return nil
}
```

`Approve` returns once the journal shows the gate released. A gate that a run
which has since died was waiting at is listed too, until a resume reaches it
again, and `Approve` says `ErrNotRunning` for it. The whole program, with the
`--stop-after` flag of [Stopping](#stopping), is
[examples/internal/readme/staged](./examples/internal/readme/staged/main.go).

### Settings on a step

- **`Tries(3, 10*time.Second)`** allows up to three tries within an attempt,
  ten seconds apart: the first and two retries.
- **`Timeout(d)`** bounds each try, by cancelling the step's context. A try that
  returns after its timeout has failed, whatever it returns.
- **`Irreversible()`** marks a step that can't be undone, such as a schema
  change. Once it has run, `Rollback` refuses: see
  [Rollback rules](./docs/reference.md#rollback-rules).
- **`NoUndo(reason)`** marks a step with nothing of its own to undo, because
  another step's `Undo` takes its work back, so a rollback puts it back at
  never started: see [Make it undoable](#make-it-undoable) and
  [What a rollback does](./docs/model.md#what-a-rollback-does).
- **`SkipWhen(fn)`** skips an `Observe` step, or a group of nothing but those,
  when `fn` says so: see [Prechecks on a resume](#prechecks-on-a-resume).
- **`Description(text)`** is a line for the views to show beside the name.
- **`Labels(l)`** are for observers and viewers of your own, to group or filter
  by node, region or tenant. A group's labels pass down to everything in it.
  They are in the plan that every viewer is given, and a step reads its own
  with `sc.Labels()`. The built-in views don't show them.

A step's `Run` can return `ErrSkipGroup` or `ErrSkipRun` to end its group, or
the run, early and as passed.

A failure that another try can't fix, such as bad input, can be wrapped in
`pipeline.Permanent(err)`. The step then fails at once with `err`, however many
tries it has left. A later attempt runs it again as usual.

An error can carry a code, such as `SSH_AUTH_FAILED`, and details for an
operator's tool, recorded with the failure: see
[What a step can do](./docs/reference.md#what-a-step-can-do).

### Laying out a plan

A plan written as one nested expression gets hard to read. The plan above is
laid out like any other code:

- **One function for each group.** The top of the plan then reads as a table
  of contents, and each group's settings sit beside its few lines.
- **A loop for repeated structure,** with one function building the group for
  one node, datacenter or tenant. Name each group with a
  [safe name](#how-it-fits-together), not the host and port or the region it
  works on, which may not be one.
- **A struct for each step,** holding what it works on. The plan names the
  step, and its `Check`, `Run` and `Undo` live together elsewhere.

Every builder method returns a changed copy and leaves the original alone, so
use what it returns: `g.Parallel(2)` on a line of its own changes nothing.

## Inputs

A plan is built from something: answers to questions, flags, what discovery
found. `WithInputs` records that with the attempt, so that a resume builds
the same plan and is held to it. The inputs are a struct with JSON tags:

```go
// inputs are what the plan is built from. WithInputs records them with the
// attempt, all but the password: a Secret is never stored.
type inputs struct {
	Hosts    []string        `json:"hosts"`
	Edition  string          `json:"edition"`
	Password pipeline.Secret `json:"password"`
}

func newPlan(in inputs) (*pipeline.Plan, error) {
	steps := make([]pipeline.Element, 0, len(in.Hosts)+1)

	for i, host := range in.Hosts {
		// A host such as "10.0.0.7:22" is not a valid name, so the step is
		// named by its place in the list, and the host goes in a label.
		name := fmt.Sprintf("node%d", i+1)
		steps = append(steps, pipeline.Effect(name, deploy{host}).Labels(pipeline.Labels{"host": host}))
	}

	steps = append(steps, pipeline.Effect("activate", activate{}))

	return pipeline.NewPlan("install", steps...)
}

// Run reads the inputs the run was given. Its Secret holds its value.
func (activate) Run(ctx context.Context, sc *pipeline.StepContext) error {
	in, ok := pipeline.InputsOf[inputs](sc)
	if !ok {
		return errors.New("the run was given no inputs")
	}

	sc.Info("activating the " + in.Edition + " edition")

	return activateLicense(ctx, in.Edition, in.Password.Reveal())
}
```

`Run` is given the same value:

```go
_, err = pipeline.Run(ctx, plan, j, pipeline.WithInputs(in))
```

- **`WithInputs`** encodes the inputs as JSON and stores them with the
  attempt. A step that needs one of them can be given it when the plan is
  built, as `deploy` is given its host.
- **`InputsOf[T](sc)`** returns the value given to `Run` itself, as a `T`,
  not a copy read back from the journal, so its `Secret` holds its value. It
  reports false if the run was given no inputs, or inputs of another type.
- **A `Secret` is never stored.** It is written as `null`, so it is supplied
  on every attempt, and its value is masked in messages, output, errors and
  event data. `WithRedactor` masks anything else.
- **A host is not a name.** `NewPlan` refuses `10.0.0.7:22` as a step's name,
  so the step is named `node1` and the host is kept in a label. See
  [names and paths](#how-it-fits-together).

### Resuming with the same inputs

A resume must be given the same inputs, or `Run` returns `ErrInputsChanged`.
A tool doesn't have to ask for them again: `Inspect` reads the journal, and
`DecodeInputsOf[T]` returns what the latest attempt recorded, as a `T`.

```go
// Install is a tool's run command: a first run with the inputs it was given,
// or a resume with those the journal recorded and the password given now.
func Install(ctx context.Context, journal string, hosts []string, password string) error {
	in, found, err := load(journal, pipeline.NewSecret(password))
	if err != nil {
		return err
	}

	if !found {
		in.Hosts, in.Edition = hosts, "standard"
	}

	return run(ctx, journal, in)
}

// load returns the inputs the journal recorded, if it has any, with the
// password given now.
func load(journal string, password pipeline.Secret) (inputs, bool, error) {
	st, err := pipeline.Inspect(journal)

	switch {
	case errors.Is(err, pipeline.ErrNoJournal):
		return inputs{Password: password}, false, nil // a first run
	case err != nil:
		return inputs{}, false, err
	}

	in, found, err := pipeline.DecodeInputsOf[inputs](st)
	in.Password = password

	return in, found, err
}
```

`run` builds the plan with `newPlan` and runs it, as above. The hosts come
back from the journal, so the plan has the same steps with the same names.
The password comes back empty, and is the one given now. A journal that
doesn't exist yet is a first run: `Inspect` returns an error that matches
`ErrNoJournal`, and `load` finds no inputs. One that exists and has no
attempts has none to read either. Either way `found` is false, and `Install`
uses what it was given.

### Changing an input

The usual fix after a failed run is to correct one input and run again.
`WithInputConsumers` says which steps use which fields of the inputs, so that
a resume accepts a change to a field none of them has used yet, and
`WithNewInputs` accepts any change:
[Changing an input](./docs/reference.md#changing-an-input) shows how. A
`Secret` is not compared, so a resume can be given a new password.

## Operating a run

### Stopping

- **`Stopper`** stops a run gracefully: running steps finish and nothing new
  starts. `HandleSignals` wires it to Ctrl-C: the first stops, the second
  cancels the running steps. `Stopper.Cancel` cancels from code, and unlike
  cancelling the context, records who asked.
- **`RequestStop`** does either from another process.
- **`WithStopAfter`** stops the run once the step or group it names has
  finished.
- **Cancelling the context** cancels the running steps.

A stopped, cancelled or crashed attempt leaves the operation unfinished, and
the next `Run` resumes it. When `Run` returns after a stop or a cancel, its
error matches `ErrStopped`, joined with the errors of any steps that failed,
`res.Outcome` says which it was, and `res.Stop` who asked for it.
`StoppedCleanly(res, err)` tells a stop with nothing failed from one that
found a failure too.

`WithStopAfter` runs an operation in stages, leaving the operator to look at
what a step did before the next `Run` carries on. The run stops itself as the
element finishes, so nothing after it starts, not even a sibling in a
parallel group. The publish tool's `run` takes a `--stop-after` flag for it:

```go
	opts := []pipeline.Option{pipeline.WithObservers(view), pipeline.WithStopper(stopper)}
	if stopAfter != "" {
		opts = append(opts, pipeline.WithStopAfter(stopAfter))
	}

	res, err := pipeline.Run(ctx, plan, j, opts...)
```

and two cases join its `switch`, after `err == nil`:

```go
	case pipeline.StoppedAfter(res, err): // not Ctrl-C, another process, or a gate's timeout
		fmt.Println("stopped, and nothing failed: run again to carry on")

		return nil
	case errors.Is(err, pipeline.ErrBadStopAfter):
		return fmt.Errorf("--stop-after %s: %w", stopAfter, err) // nothing ran
```

A run that stopped there with nothing failed, as `StoppedAfter` says, went as
asked, and `run` returns nil for it. Any other stop, by Ctrl-C, by another
process with `RequestStop` or by a gate's timeout, left the run short of the
step, and `run` says to run again. A path the run can't stop after, such as a
mistyped one or a gate, is refused with `ErrBadStopAfter` before anything
runs. With the gate of [Gates](#gates), a run in stages goes:

```bash
publish run --stop-after style.css   # writes style.css, and stops
publish run                          # carries on, and waits at go-live
publish approve                      # in the second terminal: approves publish/go-live
```

A test can stop a run after each element in turn, and resume it each time,
to show that the plan carries on from anywhere.
[Stopping after an element](./docs/reference.md#stopping-after-an-element)
has the rules.

A stop takes effect between two steps, which can be the wrong place: a node
that has been stopped for its upgrade and not yet started again. Mark such a
sequence as one unit:

```go
pipeline.Group("node1", stop, install, start, verify).DrainOnStop()
```

The group then runs to its end before a stop takes effect.
[A group that finishes before a stop](./docs/reference.md#a-group-that-finishes-before-a-stop)
has the rules, and what `NewPlan` checks.

### Watching and controlling from elsewhere

Any process can read the journal while a run writes it:

- **`Follow`** delivers its events to observers as they are written, like
  `tail -f`. A viewer sees exactly what the runner's own observers saw, and
  `Follow` returns the `State` as it read it, so a viewer can exit with the
  run's outcome. A viewer that joins late can skip the old output, or attach
  to the running attempt alone: see
  [Following a run](./docs/reference.md#following-a-run).
- **`Inspect`** replays it into a `State`: every attempt, and where each
  element stands.

A viewer can also show data the run was given for it with `WithRunData`,
and must tell a journal that isn't there from one that has had no attempts:
[Reading a journal from another process](./docs/reference.md#reading-a-journal-from-another-process).

An observer of your own, or a viewer in another language, reads the events
themselves. [JOURNAL.md](./JOURNAL.md) lists every kind of event and its fields.
[examples/06-web](./examples/06-web) is such a viewer: a web page built on
`Inspect`, `State.Next`, `Follow`, `Approve` and `RequestStop`.

`Approve` and `RequestStop` work through a directory beside the journal, as
its owner, and a journal has one writer at a time, as [Limits](#limits) says:
[Reading a journal from another process](./docs/reference.md#reading-a-journal-from-another-process)
has the rules, and what the journal's lock does not do.

### Reading the status

`State.Attempts` lists every run and rollback with its outcome, and
`State.Element(path)` says where a group or a step stands:

| Status        | The element…                                                      |
| ------------- | ----------------------------------------------------------------- |
| `not-reached` | Has not been started by any attempt, or was undone by a rollback  |
| `started`     | Started and has not finished                                      |
| `passed`      | Finished its work                                                 |
| `skipped`     | Was not run, for the reason in `Reason`                           |
| `failed`      | Failed or was cancelled, with the error in `Error`                |
| `stopped`     | Is a group or a gate that a stop cut short                        |

`skipped` usually means done, `started` is not always running, `stopped` is
not always clean, and `not-reached` after a rollback means undone:
[A status command](./docs/reference.md#a-status-command) says how to tell, and
`ElementState.Done` gives the answer.

A run that passed may still have something to say: `State.Warnings()` lists
what its steps recorded as wrong without failing, so a tool can exit
differently for a run that passed with warnings. `ReadEvents(path)` returns
the events with the state, for a report that shows messages and output.
[A status command](./docs/reference.md#a-status-command) has both.

`DescribeState(st)` puts all of this into text for a status command: the
attempts, every element's status with its reason or error, the warnings, the
point of no return, and the next step from the table below.

What an operator can do next depends only on the latest attempt:

| Latest attempt             | Next                                                  |
| -------------------------- | ----------------------------------------------------- |
| A run that passed          | Nothing to do. `Rollback` undoes it                   |
| A run that didn't          | `Run` resumes it, or `Rollback` undoes it             |
| A rollback that passed     | `Run` does again what the rollback undid, below       |
| A rollback that didn't     | `Rollback` again. `Run` is refused until it passes    |

A run that called no step's `Run`, because `Check` found every step done or
it failed before any ran, has nothing to roll back, and the status says so:
`Rollback` would refuse it with `ErrNothingToRollBack`.

A rollback that passed has not undone a step with no `Undo`: see
[A status command](./docs/reference.md#a-status-command).

`State.Next()` gives the same decision as a value, for a status command that
says which of its own commands to run: whether an attempt is running, waiting
at a gate or stopping, what to do if not, and whether a rollback would start.

## Reference

[docs/reference.md](./docs/reference.md) has the rules in full: what a
resume does with each step, what a rollback undoes, and what a step can do
through its `StepContext`.
[docs/model.md](./docs/model.md) has the run model in one place: states, tables and what may combine.
[docs/recipes.md](./docs/recipes.md) has steps and wrappers built on the
library: running a command, locally or over SSH with invoke, wrapping a
step's `Check` and `Undo`, classifying errors, and leaving a step standing.

### Observers

| Observer | Package                 | Output                                |
| -------- | ----------------------- | ------------------------------------- |
| Terminal | `observers/terminal`    | Styled boxes, colors, aligned columns |
| Plain    | `pipeline`              | Simple text lines                     |
| JSON     | `pipeline`              | JSON Lines, in the journal's format   |
| slog     | `pipeline`              | Records to a `*slog.Logger`           |
| Custom   | `pipeline.ObserverFunc` | Any function                          |

Observers are called in journal order, after each event is stored, on the
goroutine that wrote it, so an observer that blocks stalls the run. Wrap one
that might, such as a socket or a pipe, in `NewAsyncObserver`. The exception is
a terminal view beside a `StdinApprover`: call it directly, so a gate's line is
printed before its question.

During a run, a panic in an observer is recovered and that observer is dropped.
`Run`, `Rollback` and `Follow` wait a while for an `AsyncObserver` to catch up
before they return: see
[Observers that deliver later](./docs/reference.md#observers-that-deliver-later).
`NewSlogObserver(logger, SlogOptions{})` writes each event to a program's own
logger: see
[Logging a run through slog](./docs/reference.md#logging-a-run-through-slog).

### Testing

The `pipelinetest` package tests steps without a real system. `RunStep` runs
one step on its own, `Check` before `Run` as a run would, and returns what it
did. Here it tests the tutorial's `file` step:

```go
func TestFile_WritesTheFile(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "index.html")

	r := pipelinetest.RunStep(t, pipeline.Effect("index.html", file{path, "<h1>hello</h1>\n"}))
	if r.Err != nil {
		t.Fatal(r.Err)
	}

	if got := r.Messages(); !slices.Equal(got, []string{"writing " + path}) {
		t.Errorf("messages %q", got)
	}

	if got, _ := os.ReadFile(path); string(got) != "<h1>hello</h1>\n" {
		t.Errorf("index.html holds %q", got)
	}
}
```

`r.Err` is the step's error, in a `StepError`, and `r.Recorded` reads a value
the step recorded. `Under` and `Given` place the step in a plan, and give it
what earlier steps would have recorded. `Ran` gives it an earlier step that
recorded nothing; see [Testing what a step reads](docs/reference.md#testing-what-a-step-reads).

`CheckIdempotent` tests the [first rule of a step](#rules-for-a-step). It
crashes the step after every event it writes, resumes it, and fails if the
resumed run does not pass:
[Testing a step against crashes](./docs/reference.md#testing-a-step-against-crashes)
tests the `file` step with it.

An observer or a status command is tested against journals recorded from
real runs, checked in under `testdata`, and golden files of what it makes of
them: see [Golden files of a journal](./docs/reference.md#golden-files-of-a-journal).

These tests, and the golden one, are in
[examples/internal/readme/tool](./examples/internal/readme/tool/main_test.go).
[examples/05-migrate](./examples/05-migrate/steps_test.go) tests a whole
tool's steps the same way. The package has more helpers:

- **`CrashAfter`** crashes a whole run at a chosen point, such as just after a
  step is recorded as running, so a test can resume the plan from there.
- **`RunUndo`** runs a step and rolls it back, and **`CheckUndoIdempotent`**
  is `CheckIdempotent` for its `Undo`.
- **`FakeClock`** moves time on by hand, so retry backoffs, gate timeouts,
  step timeouts and a step's own `Sleep` don't sleep.
- **`Trace`** renders a run's events as short lines, such as
  `step.finished upgrade/backup passed`, so a test can compare the sequence.

A simulated crash finds a step that changed the system with nothing
recorded, but it is not a process dying:
[What a simulated crash finds](./docs/reference.md#what-a-simulated-crash-finds)
says what it can't find.

## Examples

They are numbered in the order to read them. Each runs with `go run .` from
its own directory, and says at the top of its `main.go` what to try.

1. **[01-quickstart](./examples/01-quickstart)**: the program this page builds.
   Three steps with `Check` and `Undo`, and `run`, `rollback` and `status`
   commands
2. **[02-demo](./examples/02-demo)**: what a run shows. Groups, parallelism,
   progress, output, a step that runs a program, retries and a timeout, in
   each observer's format
3. **[03-runbook](./examples/03-runbook)**: a failover runbook with approval
   gates, descriptions, and resuming from the journal
4. **[04-detached](./examples/04-detached)**: a run that other terminals watch,
   approve and stop
5. **[05-migrate](./examples/05-migrate)**: a complete tool. A failure handler,
   a typed recorded value used by an `Undo` and the status command, inputs
   read back from the journal, a secret, a step with nothing of its own to
   undo, a heartbeat on a long silent step, a result for each migration, and
   tests that crash its steps
6. **[06-web](./examples/06-web)**: a viewer in a browser, in a process of its
   own. Where every step stands, the events as they are written, and buttons
   to approve a gate or stop the run

## Stability

pipeline follows [semantic versioning](https://semver.org) from v1.0.0, and
makes the promises below. [UPGRADING.md](./UPGRADING.md) says what to do
about each change a release makes that a working tool can see, and what
changed before v1.0.0, when a minor release could change the API.

### The API

Code written for a v1 release of `pipeline`, `pipelinetest` or
`observers/terminal` builds and means the same with every later v1 release.
A minor release can still:

- **add values to an enumeration**, such as `EventKind`, `Outcome`, `Reason`,
  `Status`, `ItemStatus`, `ErrorKind`, `Situation` or `RollbackVerdict`. Give
  every `switch` over one a `default`;
- **add fields to a struct.** Use keyed struct literals. Comparing structs
  with `==`, or using them as map keys, is covered only where a type's
  documentation says so: a new field can be a slice;
- **raise a limit**, a `Max…` constant. A limit is never lowered;
- **change text meant for people**: error messages, `Describe`,
  `DescribeSpec`, `DescribeState`, and what the plain, slog and terminal
  observers write. Match errors with `errors.Is` and `errors.As`, read
  `State` and `State.Next` rather than parsing that text, and treat golden
  files of it as yours to update. `pipelinetest.Trace` is the exception: its
  lines, `kind path [outcome[/reason]]`, are made of the journal's own words,
  and keep their form.

No interface you implement, such as `Step`, `Observer` or `Approver`, gains
a method: a new capability comes as an optional interface, as `Checker` and
`Flusher` did.

New behaviour comes by composition where it can: a step wrapped with
`WrapWith`, code in the step itself, or a recipe on this page built from
those. The core grows only for what needs the journal's rules, such as what
counts as done, which a tool built on it can't reach.

### The journal

[JOURNAL.md](./JOURNAL.md) is part of the API.

- **Each attempt carries a schema version**, written as the oldest that can
  say everything about the attempt, so a journal that uses nothing new stays
  readable by older releases. A rollback, for one, is written as version 4
  only if it reaches a step marked `NoUndo`.
- **A release refuses a newer version** with `ErrJournalTooNew`, and changes
  nothing in the journal. UPGRADING.md says which features raise the version:
  upgrade whatever else reads the journal, such as a status command, before a
  tool starts using one.
- **A new event kind, field or value comes without a new version** only if a
  reader that treats it as JOURNAL.md says, ignoring kinds and fields it
  doesn't know, still gets every element's state right.
- **A release reads every journal written by v0.3.0 or later** in versions
  it knows, and from v1.0.0 resumes and rolls one back as the release that
  wrote it would have, unless UPGRADING.md says a fix changed that.
- **`Approve` and `RequestStop` work with a run of another release**, as long
  as they can read its journal's version.

### Go and platforms

pipeline needs the Go that its `go.mod` names, Go 1.26 today, and CI tests
with that version. A minor release can raise it, but not past the older of
the two releases the Go project supports at the time. File journals need
Linux, macOS or a BSD. Elsewhere, Windows included, the packages build, and
`OpenJournal` and `OpenExistingJournal` return an error matching
`errors.ErrUnsupported`.

### The terminal module

`observers/terminal` is a module of its own, to keep its dependencies out of
the core, but it shares the core's version. The release workflow tags both
together, and `observers/terminal` vX.Y.Z requires core vX.Y.Z, which
`go get` brings with it: use the same version of both. Between releases,
main's `observers/terminal/go.mod` requires a commit of the core on main, so
the terminal view keeps up with what the core adds in the same release; only
the tags matter to a tool. The terminal's output, and the versions of its own
dependencies, can change in a minor release.
