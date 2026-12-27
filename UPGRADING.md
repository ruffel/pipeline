# Upgrading

What each release changes for a tool built on the one before, newest first.
[Stability](./README.md#stability) says what is kept between releases.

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

## Upgrading from v0.11.0

v1.0.0 is v0.11.0 with the promises of the README's
[Stability](./README.md#stability) section in force. It changes no API and
no behaviour, and the journal is the same: a tool built on v0.11.0 needs
only the new version, of both modules. From here a release keeps code built
on any v1 release compiling and meaning the same, and CI fails a change to
the API that would not.

## Upgrading from v0.10.0

v0.11.0 is the candidate for v1.0. It removes and renames nothing, so code
built on v0.10.0 compiles as it is: it adds a little API and fixes
behaviour. It changes six things a working tool can see:

- **An input secret in an object's key or a number is refused** (#265).
  The data of `Custom`, `ItemWith`, `Items.AddWith` and `WithRunData` is
  masked string by string, so an input `Secret`'s value used as a map key,
  or a PIN given as a number, reached the journal and every observer
  unmasked. `Custom`, `ItemWith` and `Items.AddWith` now return an error
  matching `ErrSecretRecorded` for such data, and record nothing, as
  `Record` does for a secret value. `Run` and `Rollback` refuse such run
  data with that error, and start no attempt. A secret in a string is
  still masked, and one shorter than four bytes is neither masked nor
  refused. A step that keyed data by a secret now fails
  where it used to leak it: key the data by what names the secret, such as
  where it is kept.
- **Which warnings stand has changed twice over** (#266). What an `Undo`
  that passed records now stands: a rollback still forgets what the step's
  `Run` recorded, but keeps its `Undo`'s warnings, and the items it marked
  warned, as warnings with `Warning.Item` set, not as items. They stand
  through the rest of the rollback, its groups going back to never started
  included, until the step's `Run` is called again, a recovery handler
  resets its group, or a forced attempt starts over. And under `Tries`, a
  try that failed no longer leaves its warnings once the next try calls
  `Run`, so a warning that every try repeats is listed once, where it was
  listed once a try. What a try's `Check` records before its `Run` stands,
  and a try whose `Check` finds the work done leaves the warnings of the
  try before. Items are unchanged: a target's latest result stands, from
  whichever try. `State.Warnings`, `DescribeState` and the closing lists of
  the plain and terminal observers all show it so. Update tests that count
  the warnings of a step with several tries, or compare such output, such
  as a `pipelinetest.Golden` file.
- **`StoppedCleanly` doesn't say who stopped the run** (#263). It is true
  for any clean stop: one by `WithStopAfter`, a `Stopper`, `RequestStop`
  from another process or a gate's `TimeoutStop`. The README's tool took it
  to mean "stopped where `--stop-after` asked", ruling out only its own
  Ctrl-C with `stopper.Done()`, so a stop by another process or a gate's
  timeout before the run reached the element was reported as going as
  asked. If you copied that, use the new `StoppedAfter(res, err)` and drop
  the `stopper.Done()` check, as the README's tool now does.
  `StoppedCleanly` is unchanged. A `Stopper`'s cancel made just as the
  work ends is now recorded, as a `stop.requested`, where it was lost.
- **The "A step left standing" recipe called `Run`** (#262). Its `Check`
  sent a standing step on to `Run`, so the step's `Run` counted as called.
  If an earlier attempt's `Check` had found the work in place, a rollback
  then called its `Undo` on work it never did, and an `Irreversible` one
  made `Rollback` refuse with `ErrIrreversible`. If you copied it, have the
  `Check` hook say why it stands and return true, done, when the condition
  holds, as [the recipe](./docs/reference.md#a-step-left-standing) now
  does: the step is recorded as skipped, `done`, not passed, and its
  `Run` isn't called. A step with no `Check` still stands in its `Run`;
  give it one if it can first be reached while standing.
- **The terminal view draws named targets and resumes** (#268).
  `NewItems(ids...)` gets one line, `◌ 12 targets pending`, with the ids
  when there are five or fewer; each result for a named target says
  `· 2 of 12 back`; the step's last line counts the targets left
  `answered` or `pending`; an answer writes no line. An attempt that
  carries on from one that did not pass writes
  `↻ resuming after attempt 1, interrupted during …` under its opening
  box, as the plain observer does. A `SkipWhen` reason of several lines is
  drawn on one. Update tests that compare its output. `observers/terminal`
  v0.11.0 requires core v0.11.0, which `go get` brings in with it.
- **The slog observer logs `no_undo` and `try`** (#265, #266): `no_undo`,
  the reason given, on the `undo.finished` of a step marked `NoUndo`, and
  `try` on `step.running` and on a step's `warning`.

The journal has no new kinds and no new schema version (#266). Each try
that calls `Run` writes a `step.running` of its own, with `try`, its
number from 1, where v0.10.0 wrote one for the first such try of an
attempt, without `try`. A step's `warning` carries `try` too, the try whose
`Check` or `Run` recorded it; one an `Undo` recorded has none. A tool that
counts a step's `step.running` events, or expects one an attempt, must
expect one a try; `pipelinetest.Trace` shows each. v0.10.0 reads a journal
v0.11.0 wrote, and has every element's state right: it takes a repeated
`step.running` as the first again, and passes over `try`. It keeps every
try's warnings, as it did, and forgets an `Undo`'s. v0.11.0 reads journals
written by v0.10.0, keeping every try's warnings, as there is no `try` to
tell them apart, and now an `Undo`'s too.

And things worth adopting:

- **`Result.Stop` says who stopped the run** (#263): the stop or cancel
  the attempt was asked for, as `AttemptState.Stop` reads it from the
  journal. Its `By` is `stopper`, `control`, `timeout` or `stop-after`.
  The first graceful stop counts, and a cancel outranks it. It is nil when
  nothing asked, a cancel of `Run`'s context included. `Rollback`'s
  `Result` has it too. `StoppedAfter(res, err)` is `StoppedCleanly` where
  the stop was the one `WithStopAfter` made.
- **`AttemptState.Seq` attaches a viewer to a running attempt** (#264).
  It is the sequence number of the attempt's `run.started`, read from
  journals of every release. `Follow` with `After: attempt.Seq - 1`,
  `Next: true` and `History: HistoryLifecycle` gives the observers that
  attempt from its start, plan included, and nothing of the attempts
  before, and returns at its `run.finished`. Following from `After: 0`
  replays every attempt before it, and from `LastSeq` misses its
  `run.started`. [Following a run](./docs/reference.md#following-a-run)
  has the code.
- **`Plan.Element(path)` finds one element** (#264): what
  `plan.Spec().Element(path)` returns, without describing the whole plan.
- **What `NoUndo` relies on is written down** (#265). A rollback calls only
  the `Undo` of a step whose `Run` was called, so if the step whose `Undo`
  covers a `NoUndo` step had its `Check` find the work done when first
  reached, a rollback that passes puts the marked step back at never
  started with its work in place. Give the covering step no `Check` that
  can skip it, and make its `Run` safe to call again.
- **CI fails on an incompatible API change once the module is v1** (#261),
  as the README's Stability section promises from v1.0.0.

## Upgrading from v0.9.0

v0.10.0 removes the deprecated API and renames or tightens a few things
before v1.0, so some code no longer compiles. It changes eight things a
working tool can see:

- **The deprecated API is gone** (#248). `StepNode.Retry(n, d)` is
  `Tries(n, d)`, which takes the same arguments. `WithRunLabels`,
  `State.Labels` and `Event.Labels` are gone: record what a run is for with
  `WithRunData`, and read it back for each attempt from `AttemptState.Data`.
  A journal an older release wrote with run labels still reads and resumes,
  and its labels are ignored. Labels on groups, steps and gates stay, as do
  `StepContext.Labels`, `SkipContext.Labels` and `NodeSpec.Labels`.
- **`sc.Items()` is `sc.NewItems()`** (#252). It always returned a new,
  empty collector, which the old name hid, and the name clashed with
  `State.Items` and `StepRun.Items`, which return results. Rename the call:
  it does what it did. Call it once in a try and share what it returns.
- **`pipelinetest.Attempts` is `pipeline.SplitAttempts`** (#251). It moves
  to the core package, for a status command as much as a test, and does what
  it did.
- **`NewPlan` refuses two failure policies, and `ReasonNotReached` is gone**
  (#254). `CancelOnError` on a group that isn't `Parallel` did nothing, as
  nothing else is running when a child fails, and `CancelOnError` with
  `ContinueOnError` let the last call win, in either order. `NewPlan` now
  refuses both. Take the `CancelOnError` off, or make the group `Parallel`:
  the plan's fingerprint doesn't change, so a journal in flight resumes with
  the fixed plan. `ReasonNotReached` was never written, as an element that a
  failure, a stop or a cancel kept from starting has no event. Drop any case
  for it.
- **A `NoUndo` step is done again once a rollback passes** (#256). A
  rollback used to leave a step marked `NoUndo(reason)` with its outcome, so
  the next `Run` skipped it, although the `Undo` that covers it had taken its
  work back. Now, once a rollback passes, every marked step it reached is
  back at never started, as a step whose `Undo` passed is: what it recorded
  is forgotten, the groups around it are no longer settled, and the next
  `Run` does it again. Until the rollback passes, the step keeps its
  outcome. `State`, `DescribeState` and `pipelinetest.RunUndo` show it so. A
  step marked so that `WithStrictUndo` lets it through, though nothing takes
  its work back, such as one that sends a notification, now runs again after
  a rollback. A plan that marks no step `NoUndo` is unaffected. A rollback
  that reaches a marked step is written as schema version 4, which older
  releases refuse: see the journal, below. A rollback v0.9.0 wrote reads as
  it did, its marked steps done. To have them done again, `Rollback` once
  more with v0.10.0: it reaches only those steps, undoes nothing, and passes.
- **The plain and slog observers say what a resumed attempt carries on
  from** (#246). The plain observer writes a line under the run's first
  line, such as
  `↻ resuming after attempt 1, interrupted during upgrade/apply` or
  `↻ rolling back after attempt 2, which failed`. The slog observer adds
  `resumes_run`, `resumes_attempt`, `resumes_rollback`, `resumes_outcome`,
  `resumes_interrupted` and `resumes_in_flight` to the `run.started` record.
  Update tests that compare the output of a resumed run, such as a
  `pipelinetest.Golden` file.
- **The terminal palette has a colour type of its own** (#249).
  `observers/terminal` v0.10.0 requires core v0.10.0, which `go get` brings
  in with it. `Palette`'s fields were lipgloss types, and are now
  `terminal.Color`, a `Light` and a `Dark` form, each a hex colour or an ANSI
  code from "0" to "255". Write `lipgloss.Color("63")` as
  `terminal.Fixed("63")`, `lipgloss.AdaptiveColor{Light: l, Dark: d}` as
  `terminal.Color{Light: l, Dark: d}`, and `lipgloss.NoColor{}` as
  `terminal.Color{}`. The default palette draws as before. A palette with no
  colour that differs between a light background and a dark one no longer
  asks the terminal for its background. The terminal view doesn't yet draw a
  step's named targets or what a resumed attempt carries on from: it is built
  against the core release before its own, so it shows them from v0.11.0.
- **`ErrorInfo` no longer promises `==`** (#258). A later release may add a
  slice field to it, such as the codes of a joined error's parts. Compare the
  fields you need, and don't use an `ErrorInfo` as a map key. The README's
  Stability section now says what v1.0 will promise.

The journal has new values (#246, #252, #256). A tool that reads the
events, or switches over their values, must handle them:

- a `targets` event, `EventTargets`, that names targets of a step with no
  result yet: its `itemStatus` is `pending`, `ItemPending`, or `answered`,
  `ItemAnswered`. `State.Items` and `sc.PreviousItems` give a target either
  status until its `item` comes, and keep it if none does: treat both as not
  done. A switch over `EventKind` or `ItemStatus` that names every value
  needs the new ones;
- `resumes` on a `run.started`, `Event.Resumes`, a `ResumeInfo`: the attempt
  before, when that one did not pass, how it ended and what it was in the
  middle of. A forced attempt has none;
- `noUndo` on an `undo.finished`, `Event.NoUndo`: the reason of a step marked
  `NoUndo`, which goes back to never started once the rollback passes.

A `run.started` no longer has `labels` (#248). v0.9.0 reads a journal
v0.10.0 wrote, passing over `targets` and `resumes`, and has each target's
latest result, if it has one, unless a rollback in it reached a `NoUndo`
step. Such a rollback is written as schema version 4, and `SchemaVersion` is
now 4: older releases refuse the journal from then on, v0.6.0 to v0.9.0
with `ErrJournalTooNew`. Upgrade every tool that reads the journal, such as a
status command or a viewer, before rolling back with v0.10.0 a plan that
marks a step `NoUndo`. v0.10.0 reads journals written by v0.9.0 as before.

And things worth adopting:

- **`State.Next()` says what comes next, as data** (#255). Its `Situation`
  is where the latest attempt leaves the journal: `nothing-run`, `running`,
  `waiting`, `draining`, `stopping`, `rolling-back`, `resume`,
  `finish-rollback`, `finished` or `rolled-back`. Its `Rollback`, a
  `RollbackVerdict`, says whether `Rollback` would start, and if not why:
  `undoes`, `busy`, `nothing-to-undo`, `irreversible` or
  `removed-with-undo`. It also gives the gates waiting, the groups draining,
  the point of no return or the removed steps. `DescribeState`'s last line is
  written from it, and reads as before. A status command that worked this out
  from `Outcome`, `Rollback`, `Live`, `Draining` and `WaitingGates` can
  switch on it to say which of its own commands to run. Give the switch a
  default case: a minor release may add values.
- **`FollowOptions.Next` follows the attempt a launcher starts** (#251,
  #253). A launcher that starts a run in another process notes where the
  journal ends before it starts it, `st.LastSeq` from `Inspect`, or zero on
  `ErrNoJournal`, and then calls `Follow` with
  `FollowOptions{After: lastSeq, Next: true}`. `Follow` waits for the first
  attempt to start after `After`, a rollback as much as a run, and for the
  journal to appear, until its context is done. It gives the observers that
  attempt's events alone, and returns at its `run.finished`, or with
  `ErrRunnerGone` if its runner died or another attempt started after it. It
  can't be used with `KeepFollowing`. Without it, a viewer started at once
  could find the attempt before, which has finished, and return with it.
  [Following a run](./docs/reference.md#following-a-run) has the code.
- **`sc.NewItems(ids...)` names a fan-out step's targets up front** (#252),
  all in one `targets` event, as `ItemPending`, so a status command or a
  viewer has every target before any result comes in. `items.Answered(id)`
  marks one `ItemAnswered`, replied with its result still to come, and
  `Add`, `Warn` or `Skip` replace either. `items.Err()` adds an error
  matching the new `ErrNoResult` for a named or answered target that never
  got a result, so a step that returns it fails if a target never replied.
  The plain observer counts the named targets on one line, and
  `DescribeState` says how many have no result. Use it for a step that acts
  on many targets at once and waits for their replies.
- **`sc.Sleep(ctx, d)` and `sc.Now()` wait and tell the time on the run's
  `Clock`** (#250). `Sleep` returns nil once `d` has passed, and `ctx`'s
  cause, a cancel's or the step's timeout's, if `ctx` ends first. Under
  `pipelinetest.FakeClock` a test moves it on with `Advance`, and the wait
  and the step's `Timeout` agree. Use them in place of `time.Sleep`,
  `time.After` and `time.Now` in a step that waits or times something. There
  is no `Poll`: a step that polls is a loop around `Sleep`.
- **`Interrupted()` closes a terminal view's unfinished attempt** (#244).
  When the latest attempt's runner crashed or was killed, `Follow` without
  `KeepFollowing` returns `ErrRunnerGone`, and no next attempt comes to close
  the view, so it stopped mid-tree. Keep the `*terminal.Observer` and call
  `view.Interrupted()` once `Follow` returns: it draws what the next
  attempt's start would, `↯` beside each step in flight and a
  `Pipeline interrupted` or `Rollback interrupted` box. It does nothing if no
  attempt is open, so it is safe to call whatever `Follow` returned, and more
  than once. A replay of a journal that ends on such an attempt can call it
  too.
- **`SkipWhen` takes a group of `Observe` steps with a failure handler**
  (#254), its own or one beneath it, which `NewPlan` refused. A group that
  its condition skips can't fail, so its handler doesn't run.
- **[The run model](./docs/model.md) has what an attempt does to any
  element in one place** (#247): its states, what a resume, a stop and a
  rollback do, and what may combine.

## Upgrading from v0.8.0

v0.9.0 adds to the API. It changes four things a working tool can see:

- **A gate waits for its approvers to stop** (#237). Once a gate is
  released, by an approver, `Approve`, its timeout, a stop or a cancel, the
  run waits up to a second for every other approver's `Wait` to return before
  it goes on. So a `LineApprover` or `StdinApprover` has stopped reading its
  input by the time the run passes the gate, or `Run` returns, and the
  program can read standard input straight away. A custom `Approver` must
  return promptly once its context is done. One that is still in `Wait` after
  a second is left to return on its own, and the run writes a `warn` message
  at the gate, `approver <name> did not stop within 1s`. A run with such an
  approver takes up to a second longer at each gate, also when it is stopped
  or cancelled. A gate whose `TimeoutStop` timeout fires still asks for the
  stop at once, before that wait.
- **A dropped error code or details says why** (#236). v0.8.0 leaves out a
  code that is invalid or would show a secret, and details that are too
  large, can't be encoded or would show a secret, silently. Now the run
  writes a `warn` message at the same path just before the event that
  carries the error, a `step.finished`, `undo.finished`, `step.retry` or
  failed `item`, as `error code dropped: 65 bytes, over the 64 limit` or
  `error details dropped: would show an input secret`. A failed item's
  message starts `item "<id>": `. It never holds the code or the details. It
  is a message, not a recorded warning, so it doesn't make a step "passed
  with warnings" or show in `State.Warnings`. A test that expects no
  `message` events around a failure may see one.
- **`slog` writes a `Secret` as `"[secret]"`** (#235). `Secret` has a
  `LogValue` method, so every `slog` handler writes a `Secret` or `*Secret`
  attribute the way the text handler and a step's `Logger` already did. The
  JSON handler wrote `null`. A log query or test that matched `null` will see
  `"[secret]"`. A nil `*Secret` passed to `slog`'s own handlers now gives
  `slog`'s "LogValue panicked" text, never a value; a step's `Logger` still
  writes `<nil>`. A struct that holds a `Secret`, passed to `slog.Any`, is
  unchanged, as `slog` doesn't look inside it. The journal still stores an
  input secret as `null`.
- **The terminal view shows what v0.7.0 and v0.8.0 record** (#233, #240).
  `observers/terminal` v0.9.0 requires core v0.9.0, which `go get` brings in
  with it. An error's code follows its message in brackets, as in
  `✗ connect — ssh: handshake failed [SSH_AUTH_FAILED]`, and a failure
  wrapped with `Permanent` adds `(permanent)`, on a step's line, a retry, a
  failed item, an `Undo`'s failure and the closing box. Its details are not
  shown. A `SkipWhen` skip gives the condition's reason on the element's
  line, as `⊘ ring — condition: the upgrade has started`, where it wrote an
  `[INFO]` line and a bare `condition`. A rollback gives a `NoUndo` step's
  reason as `⊘ edit not undone — no undo: <reason>`, where it wrote the
  reason as an `[INFO]` line. A run that `WithStopAfter` stopped says
  `Stopped after prechecks, as asked.` in its closing box, in place of the
  stop's error. A view that replays a journal, or follows it from one attempt
  to the next, now closes an attempt that never finished before the next
  one's box: `↯ apply interrupted` marks each step it was in the middle of,
  and a `Pipeline interrupted` box lists them under `Interrupted during:`.
  Update tests that compare the view's output.

The journal is unchanged: v0.8.0 reads a journal v0.9.0 wrote, and v0.9.0
reads one v0.8.0 wrote.

And things worth adopting:

- **`Record[T].FromSkipContext(c)` reads a typed record in a `SkipWhen`
  condition** (#234), in place of the untyped `c.Recorded(path, key, &v)`. It
  returns the errors `Load` does. A private record, with no `Step`, is the
  step's own value as earlier attempts left it, on that step's condition. A
  group records nothing, so on a group's condition it is an error matching
  `ErrUnknownPath`.
- **`pipelinetest` compares a replayed journal with a golden file** (#238).
  `ReadJournal(t, path)` reads a journal checked in under `testdata`,
  `Attempts` splits its events by attempt (`pipeline.SplitAttempts` from
  v0.10.0), and `Play(t, events, observers...)` gives them to observers as a
  run would, flushing any that buffer.
  `Golden(t, name, got)` compares `got` with `testdata/<name>.golden` and
  fails with a line diff. Run `PIPELINETEST_UPDATE=1 go test ./...` to write
  the golden files; it is an environment variable, not a flag, so it doesn't
  clash with a test's own `-update`. Add `*.golden -text` and `*.jsonl -text`
  to a `.gitattributes` beside them, so a Windows checkout keeps their line
  ends. Use it to test an observer or a status command against a real run.

## Upgrading from v0.7.0

v0.8.0 adds to the API. It changes three things a working tool can see:

- **`FollowOptions` is no longer comparable** (#217). It holds a slice now,
  `HistoryInclude`, so code that compares two with `==`, or uses one as a map
  key, no longer compiles. Compare the fields it needs instead.
- **`DescribeState` and the plain observer say more** (#220, #227, #228). An
  attempt that was interrupted says what it was in the middle of, as
  `interrupted during upgrade/node1/packages`, where it said `interrupted`.
  With nothing in flight it still says `interrupted`. An error with a code
  shows it after the message, as `ssh: handshake failed [SSH_AUTH_FAILED]`, in
  `DescribeState` and on the plain observer's lines. An error has a code if
  anything in its chain has an `ErrorCode() string` method, and some
  libraries' errors already do. An attempt that `WithStopAfter` stopped says
  `asked to stop after upgrade/prechecks`, and the plain observer writes
  `■ stop requested after upgrade/prechecks; running steps will finish`.
  A gate that an earlier, interrupted attempt left waiting is no longer shown
  as `waiting for approval` until an attempt reaches it again, as
  `State.WaitingGates` has it (#230). Update tests that compare that text.
- **The journal has new values** (#222, #225, #227, #228). A tool that reads
  the events, or switches over their values, must handle them all:
  - the reason `condition`, `ReasonCondition`, on a `step.finished` or
    `group.finished` that a `SkipWhen` condition skipped, with no started
    event before it;
  - `stop-after` as a `stop.requested` event's `by`, with the full path of the
    element it stopped after as `who`;
  - `noUndo` and `skipWhen` on a node of the plan, `NodeSpec.NoUndo` and
    `NodeSpec.SkipWhen`;
  - `code`, `details` and `permanent` in an `error`, `ErrorInfo.Code`,
    `ErrorInfo.Details` and `ErrorInfo.Permanent`;
  - `error` on an `item` event, for a failed item recorded with `Items.Add`,
    which `ItemState.Error` has.

  There is no new schema version, so v0.7.0 reads a journal v0.8.0 wrote. It
  ignores the new fields, and reads a skip on a condition as a skip that
  leaves the element as it was, which it is. But it doesn't know `NoUndo`, so
  its `Rollback` with `WithStrictUndo` refuses a step marked with it. Upgrade
  every tool that rolls back before marking a step `NoUndo`.

And things worth adopting, for writing steps:

- **`sc.Items()` collects a fan-out step's results** (#216), as
  `sc.NewItems()` does from v0.10.0.
  `items.Add(id, err, msg)` records the target as passed, or as failed with
  the error, and keeps the error as `"id: err"`, which `errors.Is` and
  `errors.As` still see through. `Warn` and `Skip` don't fail the step, and
  each method has a `…With` form that adds data. `return items.Err()` fails
  the step if a target failed or a result couldn't be recorded. It is safe to
  share between goroutines. Use it in place of a loop that records items and
  joins their errors by hand.
- **`sc.Heartbeat(key, interval, fn)` says a silent call is still running**
  (#219). It calls `fn`, and until `fn` returns reports `still running (1m0s)`
  as progress on `key` every interval, timed on the run's `Clock`. It returns
  `fn`'s error unchanged. Wrap a call that can block for minutes with no
  output, so it can be told from a hung one.
- **`sc.Logger()` gives a library that logs a `*slog.Logger`** (#218). Its
  records are the step's messages, redacted as `Info` and `Warn` are: Debug is
  dropped, Info is an `info` message, and Warn and Error are `warn` messages.
  An Error record doesn't fail the step.
- **`Record[T]` declares a recorded value once** (#223), with its key, the
  step that owns it and its type:
  `pipeline.Record[string]{Step: "upgrade/backup", Key: "archive"}`.
  `Store` and `StoreOnce` refuse any step but the owner with the new
  `ErrNotOwner`, `Load` reads it from any step, and `FromState` from a
  `State`, for a status command. With no `Step` it is private to the step
  that uses it, as `sc.Load` is: the
  [reference](./docs/reference.md#recorded-values-and-inputs) uses a
  `Record[bool]` as a latch, so a step does an irreversible part of its work
  only once. `InputsOf[T](sc)` is `sc.Inputs().(T)` that also accepts inputs
  given as a `*T`, and `DecodeInputsOf[T](st)` is `State.DecodeInputs` into a
  new `T`.
- **`WrapWith(inner, StepHooks{Run, Check, Undo})` wraps all three** (#221).
  Each hook runs in place of `inner`'s method, with that method as `next`. The
  result has a `Check` or an `Undo` only if `inner` has one, and a hook for a
  method `inner` lacks is never called, so one `StepHooks` can wrap every step
  of a plan. `Wrap(inner, run)` is `WrapWith(inner, StepHooks{Run: run})`.

For plans and runs:

- **`NoUndo(reason)` marks a step with nothing of its own to undo** (#222),
  such as an edit inside a directory that an earlier step archived and its
  `Undo` restores whole. `WithStrictUndo` lets it through, and a rollback
  leaves it as it leaves a step with no `Undo`, after a message with the
  reason. Use it in place of an `Undo` that does nothing, which records the
  step undone before its work is. `NewPlan` refuses an empty reason, and the
  mark on an `Observe` step, a step with an `Undo` and an `Irreversible` one.
  `Describe` shows `no undo: <reason>`.
- **`SkipWhen` keeps a precheck from blocking every resume** (#225). An
  `Observe` step, or a group of nothing but those with no failure handler
  (v0.10.0 allows one with a handler), runs on every attempt, so a check
  that holds only before the work starts fails every resume once the work
  has begun. `SkipWhen(cond)` skips it when `cond` says so, asked each time
  an attempt reaches it. Its `SkipContext`
  reads `Prior`, `Recorded`, `Inputs`, `Attempt`, `Labels` and `Path`, and
  changes nothing. The skip is recorded with `ReasonCondition`, after a
  message with the reason, and isn't a pass. `NewPlan` refuses it anywhere
  else, and in or on a `DrainOnStop` group. It isn't part of the plan's
  fingerprint, so a fixed build can add one to resume a journal stuck on its
  checks. `Describe` marks such an element `conditional`.
- **`WithStopAfter(path)` stops a run after an element** (#228), for a staged
  `--stop-after prechecks`, or a test that stops after each element in turn.
  Once the step or group at `path`, in full or from below the root, finishes
  as passed or skipped, the run stops gracefully before its group goes on. A
  run with the same option stops there again; one without it carries on.
  `Run` refuses a path it can't stop after, such as an unknown one, the root,
  a gate or a failure handler, with `ErrBadStopAfter` and a nil `Result`, and
  writes nothing. `Rollback` refuses the option. Use it in place of an
  observer that calls `Stopper.Stop` on `step.finished`, which races with what
  starts next.
- **`StoppedCleanly(res, err)` tells a clean stop from the rest** (#228). It
  is true only for an attempt that was stopped with nothing else wrong: not
  for a stop that also found a failure, a cancel, a failure or a pass. Use it
  where `errors.Is(err, pipeline.ErrStopped)` was taken to mean the stop went
  as asked.

For errors:

- **A failure records its error's code and details** (#227). An error with
  an `ErrorCode() string` method, an `ErrorCoder`, has a stable code such as
  `SSH_AUTH_FAILED` recorded in `ErrorInfo.Code`, and one with an
  `ErrorDetails() any` method, an `ErrorDetailer`, its details as JSON in
  `ErrorInfo.Details`. That is a `DetailsJSON`, read with `Decode(&v)` or
  `Raw()`. Each is found through wrapping and joins, the outermost winning, on
  a step's error, an `Undo`'s and a failed item's. A code is up to
  `MaxErrorCodeBytes`, 64, of ASCII letters, digits and `_-.:/`, and details
  are up to `MaxErrorDetailsBytes`, 4 KiB, with their strings redacted. One
  that is invalid, or would show a secret, is left out. Give an operator's
  tool a code to act on, not a message to parse.
- **`ErrorInfo.Permanent` marks a failure wrapped with `Permanent`** (#227),
  so a viewer can show that the step wasn't tried again.

For watching a run:

- **`FollowOptions.HistoryInclude` keeps chosen kinds in a late viewer's
  history** (#217). With `HistoryLifecycle`, `Follow` replays the kinds it
  lists too, such as `EventCustom` and `EventStepRetry`, and still passes
  over old output without decoding it. Use it in place of `HistoryAll` for a
  viewer that shows custom events or counts retries.
- **`NewSlogObserver(logger, SlogOptions{})` logs a run through `log/slog`**
  (#226). Each event is a record at the event's time, with attributes such as
  `run`, `path`, `outcome` and `error`: failures at Error, and retries,
  warnings and stopped runs at Warn. An error's code, details and permanent
  flag are `error_code`, `error_details` and `error_permanent` (#229).
  Output, progress and recorded values
  are left out unless `SlogOptions` asks for them, and recorded values
  aren't redacted. Use it in place of an `ObserverFunc` that switches over
  every kind, and wrap it in `NewAsyncObserver` if the handler can block.
- **A status or approve command has three new helpers** (#220).
  `State.WaitingGates()` returns the gates the latest attempt waits at, in
  plan order, so an approve command can release the only one without being
  told which. `AttemptState.InFlight` lists the steps and gates an attempt
  started and didn't finish, and an interrupted attempt keeps them; journals
  written before have it too. `NodeSpec.Element(path)` finds an element
  anywhere in a spec, failure handlers included, as `st.Plan.Element(path)`
  or `p.Spec().Element(path)`.

Journals written by v0.7.0 are read as before.

## Upgrading from v0.6.1

v0.7.0 changes eight things a working tool can see:

- **A secret is refused where it would be recorded** (#198). `Record` and
  `RecordOnce` store a value as it is, never redacted, so a value that held
  an input `Secret`'s value went into the journal in plain text. They now
  return an error matching `ErrSecretRecorded`, and record nothing, when the
  key or the value holds the value of an input `Secret`: one of four bytes
  or more, or a line of one that spans several, however JSON escapes it.
  They also refuse a value that holds a `Secret` itself, set or not, such as
  a struct with a `Secret` field or a map keyed by one: a `Secret` encodes
  as `null`, so it used to come back empty. `Item` and `ItemWith` refuse an
  ID that holds an input secret. A step that returns the error now fails
  where it passed. Record something that names the secret without holding
  it, such as the credential's name or where it is kept, or don't record it:
  the inputs give it to every attempt.
- **A gate that nothing can release fails** (#204, #212). On a
  `MemoryJournal`, which `Approve` can't reach, a gate with no `Timeout`
  used to wait until the run was stopped or cancelled once nothing was left
  that could release it. If it has no `Approvers`, `Run` now refuses the
  plan before the attempt starts, with a nil `Result` and an error matching
  the new `ErrGateUnreleasable` that names every such gate. Nothing is run
  or written. The check covers every gate in the plan, reached or not, and
  comes before refusals such as `ErrAlreadyComplete`. If its approvers all
  withdraw while it waits, as `StdinApprover` does at the end of its input
  or with no terminal, the gate fails then: `Run` returns a `Result` and a
  `*StepError` for the gate's path, whose error matches
  `ErrGateUnreleasable` too, and a later attempt waits at the gate again.
  Tell the two apart by the `Result`. On a file journal, or with a
  `Timeout`, nothing changes. Give such a gate an approver that can answer,
  a `Timeout`, or a file journal and `Approve`.
- **A missing journal is an error, and so is an empty rollback** (#208,
  #213). `Inspect` and `ReadEvents` read a path with no journal file, or no
  directory for it, as an empty journal, so a mistyped path looked like
  nothing had run yet. They now return an error matching the new
  `ErrNoJournal`, and `fs.ErrNotExist` too. So does `Follow` without
  `KeepFollowing`, with its empty `State`; with it, `Follow` still waits for
  the file. A journal file that exists and is empty is still no error.
  `RequestStop` and `Approve` still return `ErrNotRunning`, which now
  matches `ErrNoJournal` too when there is no journal. A status command
  should say there is no journal, or treat it as a first run where that is
  what it means. `Rollback` used to record an attempt that did nothing, and
  passed, when it would reach no step: on a journal with no attempts, one
  whose steps `Check` found done, or one already rolled back. It now
  returns `ErrNothingToRollBack` with a nil `Result`, and writes nothing.
  Open the journal for a rollback with the new `OpenExistingJournal`, which
  opens one as `OpenJournal` does but creates nothing: with no journal at
  the path its error matches `ErrNoJournal`, where `OpenJournal` would leave
  an empty journal behind with nothing to roll back.
- **`Recorded` refuses a path that isn't a step of the plan** (#206, #210).
  It returned `false, nil` for a mistyped path, a group, a gate, the root or
  another plan's step, as if nothing had been recorded yet. It now returns
  an error matching the new `ErrUnknownPath`, so a step that returns it
  fails. Failure and recovery handlers count as steps. `sc.Load(key, &v)`
  reads the step's own value: it is `Recorded(sc.Path(), key, &v)`. In
  `pipelinetest.RunStep` the plan has a step only at the paths a test gives
  it, so a step that reads another step's value needs a `Given` for that
  path, or the new `Ran(path)` for a step there that recorded nothing.
- **The closing summaries list warnings** (#199, #209). After the run's last
  line, the plain observer writes `! 2 warnings` and a line for each warning
  recorded in that attempt, and the terminal view's closing box has a
  `2 warnings:` section. A run with no warnings ends as before. An item ID
  of several lines is kept on one line, joined with "; ", in the summaries
  and on the item's live line in both views. `Describe` gives a step's wait
  between tries and its timeout, as in
  `(effect, 3 tries, 10s apart, timeout 2m0s)`, where it said only
  `3 tries`. Update anything that compares that text.
- **A step's timeout is timed on the run's `Clock`** (#200). It was a
  deadline in real time, whatever `WithClock` gave. With the system clock
  nothing changes. Under any other clock, such as `pipelinetest.FakeClock`,
  the step's context ends once the clock has moved past its timeout, and not
  before, with `ctx.Err()` and `context.Cause(ctx)` both
  `context.DeadlineExceeded`. That context has no deadline of its own. A test
  that let a short `Timeout` run out in real time under a `FakeClock` now has
  to `Advance` the clock past it. `FakeClock.Waiters` counts a step's timeout
  while each try and its `Undo` run, so a test that waits for one waiter to
  find a backoff can find the timeout instead.
- **`Run` waits for observers that deliver later** (#196). `Run`,
  `Rollback` and `Follow` call `Flush` on every observer that is a
  `Flusher`, after the last event, and wait for up to `DefaultFlushTimeout`,
  5s, in all. So they can return later than before. `WithFlushTimeout` and
  `FollowOptions.FlushTimeout` change the wait, and a negative one skips it.
  An observer of your own with a method `Flush(context.Context) error` is
  now called too. Its error or panic never changes the result.
- **A run leaves standard input, and the journal's directory, as it found
  them** (#207, #211). `StdinApprover` read standard input from the first
  gate until the process ended, a buffer at a time, so it could swallow a
  line typed after `Run` returned, or piped input past the answer. It now
  reads only while a gate asks, a byte at a time, and nothing past the
  answer's line, so the program can read the rest itself. A line read once
  its gate has gone is dropped, and the rest of a line begun for it is no
  answer: the next gate asks again. When a gate is released some other way,
  the read is ended if the reader allows it; one that doesn't can take one
  more byte. "Answering a gate from a terminal" in
  [the reference](./docs/reference.md#answering-a-gate-from-a-terminal)
  says which readers. The terminal view asks the terminal for its
  background colour, whose answer comes on standard input, only when it
  shows colours, and then once, in `New`. `Run` and `Rollback` remove the
  `<journal>.control` directory as the attempt ends, if it is empty.

And six things worth adopting:

- **An `AsyncObserver` can be passed inline** (#196). Its `Flush` waits
  until everything queued has been delivered, then flushes the observer it
  wraps if that is a `Flusher` too. `Run` calls it, so
  `pipeline.WithObservers(pipeline.NewAsyncObserver(view, 0))` delivers the
  run's last events, and its summary, before `Run` returns. Code that kept
  the pointer to `Close` it after the run still works, and can drop the
  call. An idle `AsyncObserver` holds no goroutine.
- **`DescribeState` is a status command** (#201). Replace status code
  written over `Inspect` with `fmt.Print(pipeline.DescribeState(st))`: every
  attempt and how it ended, the plan as a tree with where each element
  stands and why, the elements a change of plan removed, the warnings, and
  what to do next, including when a rollback would be refused. It has no
  times in it, so a test can compare it. `DescribeSpec(*st.Plan)` draws the
  plan from the journal alone, as `Describe` does from a `Plan`, and
  `AttemptState.Forced` says an attempt was made with `Force`.
- **`pipelinetest` tests an `Undo`** (#200). `RunUndo` runs a step, rolls it
  back, and returns what the rollback did to it. `CheckUndoIdempotent` is
  `CheckIdempotent` for `Undo`: it crashes the rollback after each event the
  `Undo` writes, and the run just after `step.running`, and checks that a
  rollback after the restart passes.
- **`Tries` names a step's tries, and `Permanent` ends them** (#202).
  `Tries(n, backoff)` is `Retry`'s new name: n was always the number of
  tries, the first and n-1 retries. `Retry` still works, and is deprecated
  (removed in v0.10.0).
  `NewPlan`'s error for fewer than one try says `Tries allows 0 tries` where
  it said `retry allows 0 tries`. A `Check` or `Run` that returns
  `Permanent(err)` isn't tried again, whatever tries are left: the step
  fails with `err`, which `errors.Is` and `errors.As` find through it, and
  `errors.As(err, new(*pipeline.PermanentError))` tells such a failure
  apart. It isn't recorded, so a resumed run tries the step again from its
  first try. Return it for an error that trying again won't mend, such as a
  bad input or a refused permission.
- **A step can be built from functions** (#203, #206).
  `EffectFunc(name, run)` is `Effect(name, pipeline.StepFunc(run))`, and
  `EnsureFunc` and `ObserveFunc` are the same for theirs.
  `StepFuncs{Run, Check, Undo}.Step()` builds a step that has a `Check` only
  if `Check` is set and an `Undo` only if `Undo` is set. `Wrap(inner, run)`
  calls `run` with `inner`'s `Run` as `next`, and keeps `inner`'s own
  `Check` and `Undo`, which a wrapper type of your own keeps only if it
  forwards both. `NewPlan` refuses a step with no `Run`, through any number
  of wrappers.
- **`LineApprover(r, w)` answers a gate from any reader** (#211), such as a
  pseudo-terminal or a socket a tool serves. It asks on `w` and reads `r` as
  `StdinApprover` now reads standard input, but records no `who`.

Journals written by v0.6.1 are read as before.

## Upgrading from v0.6.0

v0.6.1 fixes seven bugs. Four of them change what a working tool can see:

- **A skip joined with a failure fails the step** (#182). A step whose
  `Run` returned `ErrSkipGroup` or `ErrSkipRun` together with another error,
  such as `errors.Join(err, pipeline.ErrSkipRun)`, was recorded as passed
  and ended its group or the run early, and the failure was lost. It now
  fails the step, which is tried again if it has tries left, and `Run`
  returns the whole error. An error counts as a skip only when skipping is
  all it says: the sentinel, an error whose own `Is` method says it is one,
  an error that wraps one and nothing else, such as
  `fmt.Errorf("done: %w", pipeline.ErrSkipRun)`, or a join of nothing but
  skips. A step that returns a skip that way is unaffected. A journal
  written by v0.6.0 keeps what it recorded: a step it recorded as passed
  this way stays passed.
- **A second attempt on a journal in progress is refused** (#186). Two
  calls to `Run` or `Rollback` on the same `*Journal` at once used to both
  run every step, with their events mixed in the one journal. The second
  now fails at once, before it reads or writes anything, with a nil
  `Result` and an error that matches `ErrJournalBusy`. A tool that handles
  `ErrJournalBusy` from `OpenJournal` handles this too. Make the attempts
  one after another: once one returns, the journal takes the next.
- **The plain observer keeps an error on one line** (#181). An error of
  several lines, such as a joined error or a stopped run's, used to break
  its element's line in two, leaving the duration on a line of its own. Its
  lines are now joined with "; ". A message, warning, item or progress
  report of several lines is written a line at a time, each marked and named
  by its step. The journal and the terminal view are unchanged. Update
  anything that compares the plain observer's text.
- **A journal must be a regular file of the run's user** (#193). `OpenJournal`
  used to follow a symlink at the journal's path, and its repair of a
  half-written last line could cut the end off the file it pointed to. It
  also waited for good on a named pipe, and left an existing journal's
  permissions as they were. It now refuses a path that is a symlink, a
  named pipe or anything but a regular file, and a file another user owns,
  before it reads or changes anything, and makes an existing journal 0600.
  `Inspect`, `ReadEvents`, `Follow`, `RequestStop` and `Approve` refuse
  the same paths rather than follow or wait on them. Point a tool at the
  journal itself, not a link to it.

Journals written by v0.6.0 are read as before.

## Upgrading from v0.5

v0.6.0 changes what happens when a `DrainOnStop` group fails under a stop,
adds a schema version, and changes two things in the API:

- **The failure handlers around the group now run.** In v0.5, when a step of
  a draining group failed while a stop was pending, the handlers of the
  groups around it were held back by the stop, and the run ended stopped. Now
  they run, the nearest first, and the run ends failed, unless a group around
  it carries on past failures: its next child is still kept from starting,
  and the run ends stopped. A `RecoverOnFailure` step around the group puts
  the unit back, and a later attempt starts it again from its first step.
- **`NewPlan` needs a `Timeout` on such a handler.** The stop waits for it,
  so a plan with a failure handler that has no `Timeout`, on a group around a
  `DrainOnStop` group, is refused. Give the handler one.
- **A stop that ends a wait between tries leaves the run failed.** In v0.5, a
  stop that came while a step of a `DrainOnStop` group waited to be tried
  again left the run stopped. It now leaves it failed, as a step that fails
  once a stop is pending already did. Anywhere else, such a stop still leaves
  the run stopped.
- **A journal can be schema version 3.** An attempt whose plan has an
  `OrderFrom` group is written as version 3, which v0.5 and earlier refuse to
  read. Before a tool starts using `OrderFrom`, upgrade everything else that
  reads its journal.
- **A journal from a newer release is not corrupt.** Every reader used to
  refuse one with `ErrJournalCorrupt`. It now returns `ErrJournalTooNew`,
  which does not match `ErrJournalCorrupt`. A tool that handles a corrupt
  journal should handle this too, by telling the operator to upgrade it.
- **`Follow` returns the state.** It is `Follow(...) (*State, error)`, and
  `FollowOptions.Result` is gone. Write `_, err := pipeline.Follow(...)`, or
  take the state it returns in place of `Result`.
- **Run labels are deprecated.** `WithRunLabels` and `State.Labels` still
  work, and will be removed in a later release (removed in v0.10.0).
  `WithRunData` records any JSON with each attempt, and each attempt reads
  it back as `AttemptState.Data`.

Journals written by v0.5 are read as before.

## Upgrading from v0.4

v0.5.0 changes two things for a tool that already works:

- **A rollback can be refused where v0.4 went ahead.** A point of no return
  is now kept for good. v0.4 asked the latest plan, so a later build that took
  the `Irreversible()` marker off a step that had run could roll back past it,
  and so could one that removed the step and put it back. Both are now refused
  with `ErrIrreversible`. That goes for journals v0.4 wrote too: what a step
  was when it ran is read from the plans they already hold. `Run` resumes them
  as before.
- **A journal can be schema version 2.** A run whose plan has a `DrainOnStop`
  group is written as version 2, which v0.4 and earlier refuse to read. Every
  other journal is still version 1, and v0.4 reads it. So before a tool starts
  using `DrainOnStop`, upgrade everything else that reads its journal, such as
  a status command or a viewer.

Nothing was removed from the API, and journals written by v0.4 are read as
before.

## Upgrading from v0.3

v0.4.0 changes what two kinds of step are recorded as. Both used to pass:

- **A step that returns after its timeout fails**, whatever it returns. A step
  with a `Timeout` that ignores its context and finishes late now fails with an
  error matching `context.DeadlineExceeded`, and is tried again if it has tries
  left. The same goes for an `Undo`.
- **A step that returns after a cancel fails**, whatever it returns. A step
  that was running when the run was cancelled, or when its group cancelled it
  under `CancelOnError`, and then returns nil is recorded as failed, so a
  resume runs it again unless its `Check` finds the work done.

A step that watches its context and returns the context's error is unaffected.

`Describe` now marks an `Ensure` step inside a group, such as
`(ensure, until node1 passes)`, and the plain observer's lines for parallel
groups and rollbacks have changed. Update anything that compares that text.

Nothing was removed from the API, and journals written by v0.3 are read as
before.

## Upgrading from v0.2

v0.3.0 replaces the v0.2 API: `Pipeline`, `Stage` and `Executor` are now
`Plan`, `Group` and `Run`, steps are values with `Run` and optional `Check` and
`Undo`, and the `EmitX` helpers are `StepContext` methods.
