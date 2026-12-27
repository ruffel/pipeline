# Upgrading

What each release changes for a tool built on the one before, newest first.
[Stability](./docs/stability.md) says what is kept between releases.

## Upgrading to v0.12.0

v0.12.0 is the next release after v0.11.0: v1.0.0 and v1.0.1 are retracted.
It takes out of the API what had an exact replacement, what no tool was found
to use, and what was a tool's own business, and moves the parts for a
terminal out of the core. Most of it the compiler finds. Read the first
section even if your tool compiles.

### What a tool that compiles has to act on

- **A rollback refuses a step that has no `Undo` and gives no reason.** It
  used to pass such a step by, leave its work in place, and return no error.
  It now returns an error matching `ErrNoUndo`, which names every such step,
  before it undoes anything. Give each `Effect` and `Ensure` step that a
  rollback can reach an `Undo`, a `NoUndo(reason)` mark, or `Irreversible()`.
  A step that only reads is an `Observe`, and needs none. The marks are not
  part of the plan's shape, so a build that adds them can roll back a journal
  that an older one wrote, and carry on with a rollback that one left
  unfinished. `State.Next()` says so beforehand: `Rollback` is the new
  `RollbackUndeclared`, with the steps in `Undeclared`. `WithStrictUndo`,
  which asked for this, is gone.
- **An operation in flight whose plan has a `RecoverOnFailure` group can't be
  resumed as it is.** No plan of this release has its shape, so `Run` returns
  `ErrPlanChanged`. Finish or roll back such an operation with the build that
  started it, or resume it with `WithPlanChange()`. Its journal still reads
  as it did.
- **Every attempt is written as schema version 4.** v0.10.0 and v0.11.0 read
  it. An older program refuses the journal with `ErrJournalTooNew`, where it
  could read one that used none of the newer features.
- **Journals are promised to be read from v0.11.0 on.** Nothing in the reader
  has changed, so an older one most likely still reads, but no test holds it.
- **`NewPlan` refuses a `Check` or an `Undo` that nothing would call.** On an
  `Effect` or `Ensure` step, a method of that name with another signature, or
  one that only the type's pointer has where the step is given as a value, used
  to be passed over in silence. The error gives the signature. Once it is
  right, a resume asks the `Check` and a rollback calls the `Undo`, for the
  first time: look at what they do. Rename a method that was never meant to be
  one.
- **`HandleSignals` leaves SIGPIPE alone.** A write to a standard output
  whose reader has gone ends the process, as in any Go program. Set
  `cli.SignalOptions{IgnorePipe: true}` for a run that should outlive the
  terminal or the pipe it writes to.
- **A gate that nothing answers waits, on a `MemoryJournal` too.** `Run`
  refused one with no `Approvers` and no `Timeout` there, and failed one whose
  approvers had all withdrawn, with `ErrGateUnreleasable`. The program can now
  release any gate with `Journal.Approve`, so the error is gone. A test that
  relied on it needs a `Timeout` on the gate, or a context with a deadline.
- **The plain observer lists the warnings that stand in the plan's order,** as
  `State.Warnings` does, where it listed them as they came. An item that
  warned twice is listed once, where it was. Update golden files.
- **`DescribeState` says "run resumes it; rollback is refused"** with a
  semicolon, where it said "or rollback is refused". Update golden files.

### Moved

Add the imports `github.com/ruffel/pipeline/cli`,
`github.com/ruffel/pipeline/observers/plain` and
`github.com/ruffel/pipeline/observers/slogobs`, as needed. Each line is a rule
for `gofmt -r`:

```text
pipeline.StdinApprover -> cli.StdinApprover
pipeline.LineApprover -> cli.LineApprover
pipeline.HandleSignals -> cli.HandleSignals
pipeline.SignalOptions -> cli.SignalOptions
pipeline.Describe(p) -> cli.Describe(p.Spec())
pipeline.DescribeSpec -> cli.Describe
pipeline.DescribeState -> cli.DescribeState
pipeline.NewPlainObserver -> plain.New
pipeline.PlainObserver -> plain.Observer
pipeline.NewSlogObserver -> slogobs.New
pipeline.SlogObserver -> slogobs.Observer
pipeline.SlogOptions -> slogobs.Options
pipeline.DefaultSlogValueLimit -> slogobs.DefaultValueLimit
```

### Changed

```text
pipeline.L -> pipeline.Labels
pipeline.EffectFunc(n, f) -> pipeline.Effect(n, pipeline.StepFunc(f))
pipeline.EnsureFunc(n, f) -> pipeline.Ensure(n, pipeline.StepFunc(f))
pipeline.ObserveFunc(n, f) -> pipeline.Observe(n, pipeline.StepFunc(f))
pipeline.StoppedCleanly(r, e) -> r.StoppedCleanly()
pipeline.StoppedAfter(r, e) -> r.StoppedAfter()
pipeline.WithPlanChange(pipeline.MatchByPath) -> pipeline.WithPlanChange()
```

- **`Record[T].Load` reads from anywhere.** Give it a `*StepContext`, a
  `*SkipContext` or a `*State`: `FromSkipContext` and `FromState` are gone.
  `InputsOf[T]` takes a `*SkipContext` too.
- **`GroupNode.OrderFrom` takes the record** that the order is stored in, a
  `Record[[]string]` with its `Step` and `Key`, in place of the two strings.
- **`Items.Record(id, status, msg, data)`** records a result with data, for
  `AddWith`, `WarnWith` and `SkipWith`. To keep an error's code or details on
  a failed target, use `Add`.
- **An error matching `ErrInputsChanged` names the fields that changed.**

### Added

- **`Journal.Follow`, `Journal.Approve` and `Journal.RequestStop`** watch and
  control a run from the program that is running it, with no file and no
  polling, on a `MemoryJournal` too. A server that opened its own journal by
  path to do this can stop.
  [A run in your own process](./docs/reference.md#a-run-in-your-own-process)
  has the rules.
- **`Journal.State` sets `State.Live`** while an attempt is in progress on
  that `Journal`, so `Next` says what the attempt is doing. It was always
  false there, and `Next` said to resume a run that was still going.
- **`State.Apply(e)`** replays one event onto a `State`, for a viewer that is
  given events one at a time. The zero `State` is ready to use.
- **`ClockReleaser`** is an optional interface of a `Clock` of your own, told
  when the run no longer waits on a channel that its `After` returned.
  `pipelinetest.FakeClock` has it.

### Removed

| Gone                                                                                      | Use instead                                                                                       |
| ----------------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------- |
| `StepContext.Record`, `RecordOnce`, `Load`, `Recorded`; `SkipContext.Recorded`              | A `Record[T]`, and its `Store`, `StoreOnce` and `Load`                                             |
| `StepContext.Inputs`, `SkipContext.Inputs`                                                  | `InputsOf[T]`                                                                                     |
| `State.DecodeInputs`                                                                        | `DecodeInputsOf[T]`                                                                               |
| `StepContext.Item`, `ItemWith`, `PreviousItems`                                             | `sc.NewItems()`, and its `Add`, `Warn`, `Skip`, `Record` and `Previous`                            |
| `Items.Answered`, `ItemAnswered`                                                            | `StepContext.Custom`, for a viewer of your own                                                    |
| `StepContext.Heartbeat`                                                                     | [A long, silent call](./docs/recipes.md#a-long-silent-call), a function to copy                     |
| `FileApprover`                                                                              | `Approve` from another process, or an `Approver` of your own                                      |
| `GroupNode.RecoverOnFailure`                                                                | `OnFailure`, or the step's `Undo` called from its `Run`: see below                                |
| `Wrap`                                                                                      | `WrapWith`, with a `Run` hook                                                                     |
| `WithResume`, `ResumeVerify`, `ResumeTrust`                                                 | Nothing: a resume asks each step's `Check`, and skips one that passed and has none                |
| `WithInputConsumers`, `WithInputChange`, `InputChange`, `InputChangeError`                  | Look at `j.State()` before the run, and pass `WithNewInputs()` if the change is fine               |
| `ErrGateUnreleasable`                                                                       | Nothing: such a gate waits, and `Journal.Approve` releases it                                     |
| `State.Unfinished`, `PointOfNoReturn`, `WaitingGates`, `Draining`                           | `State.Next()`: its `Situation`, `PointOfNoReturn`, `Gates` and `Draining`                         |
| `Stopper.Done`                                                                              | `Result.Stop`, which says what asked the run to stop                                              |
| `pipelinetest.Golden`, `UpdateEnv`                                                          | A comparison in the test: see [Golden files](./docs/reference.md#golden-files-of-a-journal)        |

`RecoverOnFailure` put its group back to never started, so that a resume ran
all of it again. A handler given to `OnFailure` leaves the record alone: a
resume goes on at the step that failed. If that step can't start from what the
handler leaves, make it start from a known state itself, as with a `Run` that
loads the archive it needs, or that calls its own `Undo` first.

## v1.0.0 is retracted

v1.0.0 was published before its API was ready to be kept. v1.0.1 retracts
it, and itself, and changes nothing else. The next release is v0.12.0,
which changes the API, as a v0 release may. The next v1 release will be
v1.1.0.

- **A tool on v0.11.0** has nothing to do. Its next upgrade is v0.12.0.
- **A tool on v1.0.0** keeps building: a retracted version stays available.
  To leave it, require v0.11.0 of each module the tool uses. The Go code is
  the same, and so is the journal, so an operation started under one
  resumes under the other.

## Earlier releases

[docs/upgrading-archive.md](./docs/upgrading-archive.md) has the notes for v0.11.0
and every release before it.
