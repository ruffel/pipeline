# Reference

The rules in full, for what the [guide](./guide.md) introduces. The
examples build on the plan in [Bigger plans](./guide.md#bigger-plans).
[The run model](./model.md) has them in one place: states, tables and what may combine.
[Recipes](./recipes.md) has steps and wrappers built from these rules, such as
a step that runs a command.

- [Limits](#limits)
- [Resume rules](#resume-rules)
- [A plan that changes](#a-plan-that-changes)
- [Rollback rules](#rollback-rules)
- [A step that runs when a group fails](#a-step-that-runs-when-a-group-fails)
- [What a step can do](#what-a-step-can-do)
- [Secrets](#secrets)
- [Conditions that skip a check](#conditions-that-skip-a-check)
- [Recorded values and inputs](#recorded-values-and-inputs)
- [An order decided during the run](#an-order-decided-during-the-run)
- [A group that finishes before a stop](#a-group-that-finishes-before-a-stop)
- [Stopping after an element](#stopping-after-an-element)
- [Keeping an incompatible build out](#keeping-an-incompatible-build-out)
- [A status command](#a-status-command)
- [Following a run](#following-a-run)
- [A run in your own process](#a-run-in-your-own-process)
- [Reading a journal from another process](#reading-a-journal-from-another-process)
- [Observers that deliver later](#observers-that-deliver-later)
- [Logging a run through slog](#logging-a-run-through-slog)
- [Testing what a step reads](#testing-what-a-step-reads)
- [Testing an Undo](#testing-an-undo)
- [Testing a step against crashes](#testing-a-step-against-crashes)
- [What a simulated crash finds](#what-a-simulated-crash-finds)
- [Golden files of a journal](#golden-files-of-a-journal)
- [Answering a gate from a terminal](#answering-a-gate-from-a-terminal)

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

## Resume rules

Call `Run` again with the same plan and the same journal. It starts a new
attempt that does only what is left:

1. **A group that passed in an earlier attempt is skipped whole.** Nothing in
   it runs, not even its `Ensure` and `Observe` steps. (A group with nothing but
   `Observe` steps beneath it, or nothing at all, is the exception: it always
   runs again. A failure handler, the group's own or one beneath it, doesn't
   count.)
2. **In every other group, each step is decided by its kind and by what the
   journal says happened to it:**

| What the journal says  | `Effect` with a `Check`           | `Effect` without  | `Ensure`, `Observe` |
| ---------------------- | --------------------------------- | ----------------- | ------------------- |
| It passed              | `Check`, then `Run` if not done   | Skipped           | Runs again          |
| It failed              | `Check`, then `Run` if not done   | `Run`             | Runs again          |
| It was interrupted     | `Check`, then `Run` if not done   | `Run`             | Runs again          |
| It never started       | `Check`, then `Run` if not done   | `Run`             | Runs                |

An `Ensure` step with a `Check` is checked before each `Run`, like any other.

"Runs again" has one exception of its own: an `Observe` step, or a group of
nothing but `Observe` steps, with a `SkipWhen` condition. The condition is
asked each time an attempt reaches the element, before it starts, and a skip
is recorded as `skipped` with reason `condition`, after an info message with
the reason the condition gave. It is for checks that are only true before the
work starts, such as that every host is healthy: after an attempt that took a
host down and failed, they would fail every resume. Keyed on `Prior` or on a
value an earlier attempt recorded, the condition lets the resume reach the
work.

- **The condition reads, and writes nothing.** Its `SkipContext` has `Prior`,
  `Attempt`, `Labels` and `Path`, and `Record[T].Load` and `InputsOf[T]` read
  from it as they do from a `StepContext`. A condition that panics fails the element,
  with a `PanicError`, without starting it.
- **A skipped group is skipped whole**, as a settled one is: nothing beneath
  it starts or is recorded, and its children keep what earlier attempts
  recorded of them.
- **A skip is not a pass.** The element's `Done` is left as it was, and the
  next attempt asks the condition again. `DescribeState` shows the element as
  `skipped` with `condition`, and `Describe` marks it `conditional`.
- **`NewPlan` refuses a condition** that is nil, on an `Effect` or `Ensure`
  step, on a group with anything beneath it but `Observe` steps, on the plan's
  root, and on or in a `DrainOnStop` group, which nothing may cut short once it
  has started. A failure handler, the group's own or one beneath it, does not
  count: it runs only when its group fails, and a skipped group cannot fail,
  so its handler does not run. The groups that may have a condition are the
  ones that never settle, by one rule: failure handlers aside, nothing beneath
  them but `Observe` steps.
- **A condition is not part of the plan's shape.** Adding or removing one
  does not change the fingerprint, so a fixed build can add one to resume a
  journal that its checks have stuck. The journal's plan marks the element
  with `skipWhen`.

Rule 1 comes first, so "runs again" in the table holds only while the step's
group is unfinished. An `Ensure` step in a group that has passed is not applied
again, however many attempts follow. A prelude group that turns off background
maintenance for a deploy passes on the first attempt, and a resume after
something turns maintenance back on does not turn it off again. Put a setting
that must hold for the whole run at the root of the plan, which is unfinished
until the run passes, or in the group whose work needs it. `Describe` marks
each `Ensure` step inside a group with the group it holds until:

```text
deploy
├── maintenance-off (ensure)
└── web1
    └── drained (ensure, until web1 passes)
```

The journal belongs to one operation and one plan:

- **A changed plan is refused** with `ErrPlanChanged`, if its paths or kinds
  differ. Descriptions, labels, limits, timeouts and retries can change, so a
  rebuilt tool can resume.
- **`WithPlanChange()` accepts one**, for a fixed build that adds or
  removes steps: see [A plan that changes](#a-plan-that-changes).
- **A finished journal is refused** with `ErrAlreadyComplete`, once its latest
  attempt has passed. Start a new journal for a new operation, or give `Force`
  to run the whole plan again.
- **`Force` runs every step again**, and `Check` decides each one. An `Effect`
  step with no `Check` has nothing to stop it, so its `Run` is called again.
  To re-apply the settings and repeat the checks of a finished operation
  without redoing its work, don't force it: build a plan of only those
  `Ensure` and `Observe` steps and run it on a new journal.
- **A gate waits until something releases it.** With no `Timeout`, and no
  `Approvers` or none that has not withdrawn, that is `Approve`, on a file
  journal, or the `Journal`'s own `Approve`.
- **If the journal can't be written, the run stops.**

An attempt that follows one that did not pass says so on its `run.started`,
in `Event.Resumes`: that attempt's number and run, how it ended, and, if it
was interrupted, what it was in the middle of, as `AttemptState.InFlight`
lists it. An observer sees only the attempt it watches, and this is how it
can tell that the attempt carries on from a crash during `deploy/apply`,
before any step finishes `recovered`. The plain observer writes it under
the run's first line, and the slog one adds it to the `run.started` record:

```text
▶ deploy
  ↻ resuming after attempt 1, interrupted during deploy/apply
```

An attempt that follows one that passed has none, and nor does a forced one,
which starts over. A rollback has one after a run that did not pass, whose
work it undoes, and after a rollback that did not pass, which it finishes.
`State` takes no notice of it: it has the attempts themselves.

## A plan that changes

`WithPlanChange()` lets `Run` and `Rollback` go ahead with a plan whose shape
differs from the latest attempt's, for a fixed build of a tool resuming what
the broken build left unfinished. Elements are matched by path, which is their
identity:

- **An element in both plans keeps its record.** If its kind differs, the
  attempt is refused with an error that matches `ErrPlanChanged` and names it:
  what a passed outcome means depends on the kind.
- **One only in the new plan has never started.** If it is inside a group that
  had settled, the group is no longer settled, so a resume enters it and runs
  the new element. The group's other steps are treated as on any resume.
- **One only in the old plan keeps its record,** and the values it recorded
  stay readable. `State.Removed` lists it. A later plan that puts it back
  carries on from that record, so it must have the kind it had.
- **A step that moved to another path** is one removed and one added.
- **A group that has settled an order,** as an `OrderFrom` group does, must
  still have the children the order names, whether or not the plan still has
  the option.
- **A rollback can't undo a removed step,** because its `Undo` went with it. If
  such a step ran and had an `Undo`, `Rollback` refuses with an error that
  matches `ErrPlanChanged` and names it.

The attempt records the new plan, and a `plan.changed` event listing what was
added and removed. Later attempts compare with the new plan, so they need no
option unless it changes again. A journal whose latest attempt passed is still
complete: adding a step does not reopen it.

## Rollback rules

`Rollback` undoes what the journal says was done. It takes every `Effect` and
`Ensure` step whose `Run` was called, whether that `Run` passed, failed or was
interrupted, and calls each one's `Undo`, one at a time, in reverse plan order.

- A step whose `Run` no attempt called isn't undone: one that `Check` found
  already done when it was first reached, for example. A step that an earlier
  attempt ran is undone, even if a later attempt skipped it as done.
- The steps of an `OrderFrom` group are undone in the reverse of the order
  they ran in, which is not the order the plan lists them in.
- **A rollback with nothing to reach is refused** with
  `ErrNothingToRollBack`, and nothing is written to the journal: one with no
  attempts, or whose attempts called the `Run` of no step that a rollback
  hasn't undone since, because `Check` found everything done, or a rollback
  has passed and undone it all. A rollback that undid nothing would let `Run`
  start over a journal whose latest attempt passed. A rollback that hasn't
  finished is never refused this way: calling `Rollback` again finishes it.
- **Open the journal for a rollback with `OpenExistingJournal`.** It opens
  the journal as `OpenJournal` does, with the same lock and the same checks,
  but creates nothing: with no file at the path, or no directory for it, its
  error matches `ErrNoJournal` and `fs.ErrNotExist`. `OpenJournal` would
  create an empty journal at a mistyped path, and the rollback would then
  report nothing to roll back. Any command that has nothing to do without a
  journal opens it the same way; `run`, which starts one, uses `OpenJournal`.
- **A step it would reach that has no `Undo`, and no `NoUndo` mark, stops it
  before it undoes anything.** The error matches `ErrNoUndo` and names every
  such step, and `State.Next()` says so beforehand. `Describe` shows which
  steps have an `Undo` before anything runs. To roll back a journal whose plan
  forgot, add the `Undo` or the mark and roll back with that build: neither is
  part of the plan's shape, so the journal takes it. For a step that a change
  of plan has removed, use the build that still had it.
- **Mark a step with nothing of its own to undo** with `NoUndo(reason)`, such
  as an edit to files that an earlier step archived, whose `Undo` restores
  them whole, or one that leaves nothing behind. The rollback skips it, after
  a message that gives the reason, and `Describe` shows it. Don't give such a
  step an `Undo` that does nothing instead: the journal would record the step
  as undone, and forget it, before the `Undo` that really takes its work back
  has run.
  `NewPlan` refuses an empty reason, and the marker on an `Observe` step, a
  step with an `Undo` and an `Irreversible()` one. A step that a change of
  plan removed is let through if the last plan that had it marked it. The
  reason is a setting, not part of the plan's shape: rewording it doesn't
  change the fingerprint.
- **Once the rollback passes, a `NoUndo` step is back at never started**, as
  a step whose `Undo` passed is: what it recorded is forgotten, the groups
  around it are no longer settled, and the next `Run` does it again, with
  the step whose `Undo` took its work back. Not before: until the rollback
  passes, that `Undo` may be still to run, or may have failed, and the step
  keeps its outcome. `Run` is refused until then anyway, and the rollback
  that carries on reaches the step again. A marked step that a change of
  plan removed is not reached, so it keeps its record. A rollback
  written by a release before v0.10.0 left its marked steps done, and reads
  that way still; to have them done again, roll back once more: the rollback
  reaches only those steps, undoes
  nothing, and passes.
- **`NoUndo` relies on the step whose `Undo` covers it having run.** A
  rollback calls only the `Undo` of a step whose `Run` was called. If that
  step's `Check` found it done when it was first reached, such as an archive
  that was already there, its `Undo` is not called, yet the rollback passes
  and puts the `NoUndo` step back at never started, with its changes still
  in place. Give the covering step no `Check` that can skip it, and make its
  `Run` safe to call again instead: an `Effect` with no `Check` that passed
  is not run again when a later attempt resumes, so it runs once, on the
  attempt that first reaches it, and its `Undo` is always there to call.
- A step marked `Irreversible()` is a point of no return. Once any attempt has
  called its `Run`, whether it passed, failed or was interrupted, `Rollback`
  refuses with `ErrIrreversible`, naming the step, and undoes nothing: undoing
  the steps around it would not put the system back where it started. Until
  then a rollback goes ahead as usual. `State.Next()` has the
  step's path as its `PointOfNoReturn`, even while the attempt is live, so a
  status command can say that rolling back is no longer possible, as
  `cli.DescribeState` does. `Run` still resumes the journal.
- The journal keeps what a step was when it ran. A later build that takes the
  marker off, gives the step an `Undo`, or takes the step out of the plan is
  refused all the same, and so is one that marks a step that had already run.
  Nothing clears a point of no return.
- A group's failure handler is undone like any other step, if it ran.
- What an undone step recorded is forgotten.
- `Rollback` needs the same plan and the same inputs as the run.
- It is an attempt of its own. If an `Undo` fails, `Run` is refused with
  `ErrRollbackUnfinished` until `Rollback` is called again and passes; it
  carries on where it stopped, calling again an `Undo` that was interrupted.
- After a rollback passes, `Run` runs what was undone again.

An `Undo` often needs something its `Run` knew, such as where it put a backup.
Record it before acting, and `Undo` can read it even if `Run` was killed
part-way: see [Passing values between steps](./guide.md#passing-values-between-steps).

## A step that runs when a group fails

`OnFailure(step)` names an `Effect` step to run when a group fails, as
[When a group fails](./guide.md#when-a-group-fails) shows.

- **It runs when the group fails,** at a path of its own under the group, and
  whenever it fails, even if the step passed in an earlier attempt. It does not
  run when the group is stopped, or once a stop or cancel has been requested.
- **The group still fails,** whatever the step does. A step that fails or is
  interrupted is not run again on a resume: the next attempt carries on with
  the group's work, and runs it only if the group fails again.
- **One failure is handled even under a stop:** that of a `DrainOnStop` group
  beneath this one. The stop waited for that group to end, and its failure is
  handled as it would have been with no stop pending. The step then needs a
  `Timeout`, which `NewPlan` checks, and is not tried again.
- **A group has one.** A second call replaces the first.

## What a step can do

A step is a value with a `Run` method. It can also have
`Check(ctx, sc) (bool, error)`, which says whether its work is already done and
must not change the system, and `Undo(ctx, sc) error`, which reverses it.

`Run` and `Undo` must be idempotent: a process can die after one of them
changed the system and before the journal said so, and the next attempt calls
it again.

Both are given a context, and that is the only way a step is stopped. A
timeout, a cancel and a second Ctrl-C all cancel it. A step that ignores its
context runs on regardless. When it does return, after its timeout or after a
cancel, it has failed, even if it returns nil.

A timeout is timed on the run's `Clock`. Under the system clock the context
has the timeout's deadline. Under another, such as `pipelinetest.FakeClock`,
it ends once the clock has moved past the timeout, with
`context.DeadlineExceeded`, and has no deadline of its own, since the clock's
time is not the real one. A step that waits or tells the time does it with
its `StepContext`'s `Sleep` and `Now`, on the same clock, so that its waits
and its timeout agree on the time and a test's clock drives both.

Returning is all a cancel asks of a step. Work it started somewhere else, such
as a job on another machine, carries on unless the step stops it, and the
journal then says only that the step failed. Record how to find such work
before starting it, so that the next attempt's `Check` can ask after it.

A step given `Tries(n, backoff)` has up to `n` tries in each attempt, waiting
`backoff` between them; a try is `Check`, then `Run` if the work isn't done. An
error from either is tried again while tries are left, except one wrapped with
`Permanent(err)`: the step then fails with `err` straight away. `errors.As`
finds the `*PermanentError` through further wrapping, and `errors.Is` finds
`err` through it. Permanent ends only this attempt's tries: the failure's
error is marked `permanent` in the journal, for a viewer to show, but a
resumed run tries the step again from its first try. It doesn't
change what is a skip: `Permanent(ErrSkipGroup)` still ends the group, and a
skip joined with a permanent error fails, as a skip joined with any failure
does. A try that passes its timeout is tried again, as any failure is, unless
it returned a permanent error. A failure handler's tries work the same way.
What a try that failed recorded with `RecordWarning` no longer stands once the
next try calls `Run`, which says afresh what is wrong, so a warning that every
try repeats is listed once. An item's result stands until its target's next
one, whichever try recorded it.

A failure is recorded with its error's message, and with a code and details if
the error has them, for an operator or a tool to act on without parsing the
message. An error with an `ErrorCode() string` method, an `ErrorCoder`, gives a
stable code such as `SSH_AUTH_FAILED`, and one with an `ErrorDetails() any`
method, an `ErrorDetailer`, gives structured details, such as what was checked
and what to try next. They are in the journal's `error`, and in
`ErrorInfo.Code` and `ErrorInfo.Details` on the step's `ElementState.Error` and
`UndoError`, and `DescribeState` shows the code after the message. `Details` is
a `DetailsJSON`, the JSON as a string: `Decode(&v)` decodes it, and `Raw()`
returns it as a `json.RawMessage`. Each is found as `errors.As` finds an error,
through `fmt.Errorf("…: %w", err)` and `errors.Join`, and looked for on its
own, so a wrapper can add a code to an error that has details. The one closest
to the outside wins. A code is up to 64 ASCII letters, digits and `_-.:/`, and
is left out if it isn't one, or if redaction would change it. The details are
encoded as JSON, up to 4 KiB, and their strings redacted as a message is;
details that can't be encoded, are too large, or hold an input secret in a key
or a number are left out. A method that panics leaves the failure without what
it would have given; the failure itself is always recorded. Whatever is left
out, a `warn` message at the same path, just before the event that records the
failure, says why, such as `error code dropped: not a valid code (…)`,
`error details dropped: 5120 bytes encoded, over the 4096 limit`,
`error details dropped: would show an input secret` or
`error details dropped: could not be encoded: …`. It never holds the code or
the details, and one about a failed item names the item. A group's and a run's
error don't repeat their steps' codes: each step's own event has them.

`StepFunc` turns a plain function into a step with neither `Check` nor `Undo`,
as in `Effect(name, StepFunc(run))`.
`StepFuncs{Run, Check, Undo}.Step()` builds a step from functions: `Run` is
required, and the step has a `Check` or an `Undo` only if that field is set. A
nil field is the same as a type without the method. `NewPlan` refuses a step
whose `Run` is nil.

`Check` and `Undo` are found on the value you give the plan, so a wrapper
around a step must forward them. `WrapWith(inner, StepHooks{Run, Check,
Undo})` builds one that does: each hook is called in place of `inner`'s
method, with that method as `next`, and decides whether to call it and what
to return. The step has a `Check` if and only if
`inner` has one, and an `Undo` if and only if `inner` has one, whatever hooks
are set: a hook for a method `inner` hasn't got is never called, and adds
nothing, so one `StepHooks` can wrap every step of a plan. A nil hook leaves
`inner`'s method as it is. `NewPlan` refuses a nil `inner`, and a wrapper
around a step it would refuse. `Describe` shows what each step has.

The `StepContext` is the step's way into the run:

- `Info`, `Warn`, `Progress`, `Stdout` and `Stderr` report what it is doing.
  They are best-effort: a crash can lose the last of them, and output past a
  step's allowance is dropped. Nothing a later attempt or an `Undo` needs
  goes here. Each `Progress` report says when its task was first reported, so
  a viewer that joins late can show how long it has run.
- `Now` and `Sleep(ctx, d)` tell the time and wait on the run's clock, for a
  step that polls or waits between tries of its own. `Sleep` returns nil once
  `d` has passed, or the cause of `ctx`'s end if `ctx` ends first, such as
  the step's timeout; a `ctx` that is done by the time `d` has passed wins,
  so a wait as long as the timeout times out. A `d` of zero or less does not
  wait. Waiting with `time.Sleep` or `time.After` instead is on the real
  clock, which a test's clock does not move. There is no `Poll`: a loop
  around `Sleep` says how often to look, for how long, and what to report,
  such as this one, which `Timeout` bounds:

  ```go
  // waitHealthy asks the app whether it is healthy every five seconds, until it
  // is or the step's Timeout ends the wait.
  func waitHealthy(ctx context.Context, sc *pipeline.StepContext, a *app) error {
  	for {
  		healthy, err := a.healthy(ctx)
  		if err != nil || healthy {
  			return err
  		}

  		sc.Info("not healthy yet")

  		if err := sc.Sleep(ctx, 5*time.Second); err != nil {
  			return err
  		}
  	}
  }
  ```

- `Logger` returns a `*slog.Logger` to give a library that logs. Its records
  are the step's messages, written as `Info` and `Warn` write theirs, and as
  best-effort: Debug is dropped, Info is an `info` message, and Warn and
  Error are `warn` messages. An Error does not fail the step, and is not a
  `RecordWarning`. Attributes follow the text as `key=value` pairs, quoted
  as `slog.TextHandler` quotes them, with a group's name and a dot before
  its keys. Each key and value is redacted before it is quoted, so quoting
  cannot hide a secret from the redactor. The record's time is not used:
  the run's clock stamps the message.
- A `Record[T]` names a small value that a step stores durably, for a later
  step, a later attempt or an `Undo`: see
  [Recorded values and inputs](#recorded-values-and-inputs).
  Everything one step records in one attempt may come to `MaxRecordBytes`,
  64 KiB: counted together and not for each key, over every try of the step,
  and a key recorded again is counted again. A `Record` that would go past it
  returns an error and stores nothing. Record where a large result is kept,
  not the result.
  A `Record[T]` declares a key, its owner and its type once; see
  [Recorded values and inputs](#recorded-values-and-inputs).
- `NewItems` returns a collector for a step that fans out over targets, such
  as hosts: it records a result for each, durably, and keeps the errors, so
  that the step goes through all its targets and fails at the end if any of
  them did. It is safe to share between goroutines. Each call returns a new
  one that keeps no errors from any other, so call it once and share it.
  - `Add(id, err, msg)` records the target as passed with `msg` if `err` is
    nil, and otherwise as failed with the error's text. It keeps the error,
    prefixed with the ID, so that `errors.Is` and `errors.As` still find it,
    and records its code and details in `ItemState.Error`.
  - `Warn` and `Skip` record `ItemWarned` and `ItemSkipped`, and don't fail
    the step.
  - `Record(id, status, msg, data)` records any of these with small data of
    the step's own, such as the host a result is about, so that a viewer need
    not parse it out of the ID or the message.
  - `Err` joins, in the order they were kept, the failures and any error
    recording a result returned, such as one matching `ErrSecretRecorded` or a
    journal that can't be written, for the step to return.
  - `Previous` returns the results of earlier attempts, for a retry that skips
    the targets already done.

  The items are records and no more: the run takes no notice of them. What
  fails the step is that it returns `Err`, and what to do about each target
  next time is the step's to decide.
- `NewItems(ids...)` also names the targets the step is about to act on, for
  a step that has nothing to show until they reply, such as one call that
  runs on every host at once. They are recorded at once, in one event, as
  `ItemPending`, so `State.Items`, `Follow` and observers have every target
  before any result: a view can draw "3 of 12 hosts back". A target that never
  gets a result stays pending in the journal, and `Err` returns an error
  matching `ErrNoResult` that names it, so a step that returns `Err` fails if
  a target never replied; one that returns nil passes. A target named again
  goes back to pending, whatever an earlier attempt recorded for it, so a
  retry that reads `Previous` names only the targets it acts on again. There,
  a pending target is one an earlier attempt gave no result: it was
  interrupted, or its step ended without one.
- `RecordWarning` records, durably, that something is wrong which does not
  fail the step, and an item can have the status `ItemWarned`. The run takes
  no notice of either. `State.Warnings()` lists those that stand, which is how
  a tool tells a run that passed from one that passed with warnings. A step's
  own warnings stand until its `Run` is called again, by a later try or a
  later attempt. When a rollback undoes
  the step, what its `Run` recorded goes with the work, but what its `Undo`
  recorded, warned items included, is about the undoing, and stands.
- `InputsOf[T]` returns what the run was given with `WithInputs`, and
  `InputsOf[T](sc)` returns it as a `T`.
- `Attempt`, `Path` and `Labels` say which attempt this is, and the step's own
  path and labels.
- `Prior(path)` says where a group or step stood when this attempt started,
  for a step that brings the system in line with how far an earlier attempt
  got, such as restoring a setting on the hosts already finished.
- `Custom` sends an event of your own to observers, best-effort like a
  message.

## Secrets

Only the secrets among the inputs are known to the run. One that a step makes or
reads while it runs, such as a generated password or a token in a command's
output, is masked only where the `WithRedactor` function catches it: in
messages, output, errors, custom events and the data of an item. A value given
to `Record`, an item's ID, a label and a path are stored as they are, so none of
them may be secret.

The journal is only ever added to, and a status command, a viewer or `Follow`
reads it all back, so a secret written there stays there, even after a
rollback forgets the value. Redaction masks the inputs' secrets in what a
step writes, but a recorded value is stored as it is, so the run refuses
what it knows to be secret instead. `Store` and `StoreOnce` return an
error matching `ErrSecretRecorded`, and record nothing, if the key or the
value holds the value of an input `Secret` of four bytes or more, however
JSON escapes it, or if the value holds a
`Secret` itself, which encodes as `null` and would come back empty. `Items`
refuses an ID that holds an input secret in the same way. The data
of a custom event, an item and `WithRunData` is masked, string by string,
but an input secret in an object's key or in a number is not a string
masking rewrites: `Custom` and `Items.Record` refuse such data
with `ErrSecretRecorded`, and `Run` refuses it before it starts the attempt.
A shorter secret is neither masked nor refused. Record what names the secret,
such as where it is kept, and not the secret.

A `Secret` never shows its value however it is printed. fmt writes
`[secret]` with every verb, and an address for `%p`. `log/slog` writes
`[secret]` for a `Secret` or a `*Secret` with every handler, the JSON handler
too, through its `LogValue` method, and so does a step's `Logger`. slog does
not look inside a struct given to `slog.Any`: the JSON handler encodes it as
JSON, where a `Secret` is `null`, as it is in the journal, and the text
handler prints it with fmt. A nil `*Secret` is written as `<nil>` by a step's
`Logger`, and as a "LogValue panicked" message by slog's own handlers. Tools
that follow pointers themselves, such as deep pretty-printers and debuggers,
can still reach the value.

Output is masked a line at a time, so each line of a secret that spans
several, such as a private key, is masked as well. A line is masked before a
long one is split into pieces, and one of `MaxRedactLine` bytes or more is
replaced by a notice. A `WithRedactor` function is given text as it is
written, and each string in an event's data decoded, but not the keys of
objects. It is not asked about names, paths, labels, item IDs or recorded
values.

## Conditions that skip a check

`SkipWhen` gives an `Observe` step, or a group, a condition that skips it, as
[Prechecks on a resume](./guide.md#prechecks-on-a-resume) shows.

Only an `Observe` step, or a group of nothing but those, can have a
condition: a step that changes the system would be left undone with nothing
to say so. A failure handler on the group does not count, since a skipped
group cannot fail, so the handler does not run. `NewPlan` refuses one
anywhere else, and in a `DrainOnStop` group. A condition is
code, not part of the plan's shape, so a fixed build can add one and resume a
journal that is stuck on its checks. [Resume rules](#resume-rules) says what a
skip does.

For an `Ensure` or `Effect` step that is wrong to run once a later step has
started, a wrapper can leave its earlier work standing instead: see
[A step left standing](./recipes.md#a-step-left-standing).

## Recorded values and inputs

A `Record[T]` says once, with the value's type, which step records it and
under which key. The deploy in [Passing values between
steps](./guide.md#passing-values-between-steps) declares one for its
backup's archive, and a status command reads it from the journal:

```go
func lastArchive(journal string) (string, error) {
	st, err := pipeline.Inspect(journal)
	if err != nil {
		return "", err
	}

	path, _, err := archive.Load(st)

	return path, err
}
```

- **`Step` is the owner.** Only the step at that path stores the value:
  `Store` and `StoreOnce` from any other step return an error matching
  `ErrNotOwner`, and record nothing. Anything may load it.
- **A `Record` with no `Step` is private** to whichever step uses it: each
  stores and loads its own. It suits a value only its own step reads, such as
  how far its `Run` got, and a step type that runs at several paths.
- **`Load(from)`** returns the latest value, whether there was one, and an
  error. It gives the same answer from a `*StepContext`, a `SkipWhen`
  condition's `*SkipContext` and a `*State`. A `Step` that is not a step of
  the plan, such as a mistyped path or a group's, is an error matching
  `ErrUnknownPath`, never a value not recorded yet. A value that does not
  decode into a `T` is an error too, and comes back as `T`'s zero value.
- **A private `Record` is read from whoever asks.** A condition gets the value
  of the step it is for, as earlier attempts left it, since it is asked
  before the step starts. A group's condition and a `State` have no value of
  their own, so they get an error.
- **`Store(sc, v)`** stores the value before it returns, counts it towards
  `MaxRecordBytes`, and refuses one that holds a secret.
- **`StoreOnce(sc, v)`** stores it only if the step has no value for it yet,
  and reports whether it did. It is for a value that must be the first one
  seen, such as what a setting was before the step changed it.
- **A tool's own step context works too.** A type that embeds a
  `*StepContext` can be given to `Load`, `Store` and `InputsOf` as it is.
- **An empty `Key`** is an error from every method.

Declaring a `Record` checks nothing: it is two strings until a step or a
command uses it.

A private `Record[bool]` makes a latch: a mark a step stores once a part of
its work that must not be done twice is done, so that a later try or
attempt, after a failure further on, goes past that part. A step that
archives a directory before it changes the files in it must archive it only
once: archived again after a failed deploy, the archive would hold the
half-deployed files, not the ones its `Undo` is to restore.

```go
var archived = pipeline.Record[bool]{Key: "archived"}

func (a apply) Run(ctx context.Context, sc *pipeline.StepContext) error {
	done, _, err := archived.Load(sc)
	if err != nil {
		return err
	}

	if !done {
		if err := a.archive(ctx); err != nil {
			return err
		}

		if err := archived.Store(sc, true); err != nil {
			return err
		}
	}

	return a.install(ctx)
}
```

The mark is stored before `Store` returns, and kept through failed tries and
later attempts. It covers what comes after it, not the part itself: a crash
between the archive and `Store` leaves no mark, and the next try archives
again. So store it straight after that part, before anything that would make
doing the part again wrong. Here nothing has changed the files yet, so
archiving them again is harmless. The step's `Undo` can load the mark too, to
tell whether there is an archive to restore. A rollback that undoes the step
forgets the mark with the step's other values, so the step's next `Run` starts
over. A forced attempt keeps it, as it keeps every recorded value.

The inputs are read by type as well:

- **`InputsOf[T](from)`** returns the inputs the run was given, from a
  `*StepContext` or a `*SkipContext`, and whether they are a `T`. Inputs given
  as a `*T`, as `WithInputs(&in)` gives them, come back as the `T` they point
  to, so a step reads them the same way whichever the tool passed. They are
  the inputs themselves, secrets and all. Ask for a `*T` to get the pointer
  itself.
- **`DecodeInputsOf[T](st)`** returns what the latest attempt recorded, with
  every `Secret` empty.

## An order decided during the run

A plan is fixed when it is built, and sometimes the order of part of it is not
known until some of it has run: which host holds a service's master, and so
goes last, can depend on what earlier steps did. `OrderFrom` runs a group's
children in an order that a step records in a `Record[[]string]`:

```go
eu := pipeline.Record[[]string]{Step: "deploy/order", Key: "eu"}

return pipeline.NewPlan("deploy",
	pipeline.Effect("order", pipeline.StepFunc(func(_ context.Context, sc *pipeline.StepContext) error {
		// The host that holds the master goes last.
		return eu.Store(sc, []string{"web2", "web3", "web1"})
	})),
	pipeline.Group("eu", host("web1"), host("web2"), host("web3")).
		OrderFrom(eu),
)
```

- **The children are the plan's.** The step decides only their order: a list
  of their names, each once. The fingerprint covers them as the plan lists
  them, so list them the same way on every attempt.
- **The order is settled when the group first starts,** and recorded with its
  start. A resume carries on in it, whatever the step has recorded since, and
  `State.Order` returns it.
- **A group back at never started reads it again:** after a forced
  attempt, or a rollback that undoes everything in it.
- **With no order it can use, the group fails without starting.** None of its
  children runs, and its own failure handler has nothing to handle.
- **A rollback goes back the way the group ran,** not the way the plan lists
  it, even after a forced attempt has unsettled the order.
- **A settled order is the journal's.** A later build that takes the option
  off the group still carries on in it, until the group is back at never
  started. Meanwhile the group's children may not change, and it may not
  become parallel.

`NewPlan` refuses one that is parallel, or whose step may not have run when
it starts: a step after it, or alongside it in a parallel group.

## A group that finishes before a stop

A stop takes effect between two steps, which can be the wrong place: a host
that has been stopped for a deploy and not yet started again. Mark such a
sequence as one unit:

```go
pipeline.Group("web1", stop, install, start, verify).DrainOnStop()
```

- **A stop that finds the group started lets it finish.** The rest of its
  steps still start, the stop takes effect when the group ends, and nothing
  after it starts. A stop that comes before the group starts keeps it from
  starting, as it does anything else.
- **Only a stop is put off.** A step that fails, panics or passes its timeout
  ends the group there, and the run has failed, not stopped. A cancel cancels
  the running step. A step that fails once a stop is pending is not tried
  again, however many tries it has left, and one already waiting to be tried
  again stops waiting: either way the run has failed. So a stop can still
  leave the group part-way: finishing is what a healthy group does, and no
  protection against the process dying.
- **A group that fails is handled, stop or no stop.** The failure handlers of
  the groups around it still run, so an `OnFailure` step on a group around this
  one can make a failed host safe instead of leaving it as it fell.
  The stop waits for them too: each needs a `Timeout`, and is not tried again
  under a stop. A cancel keeps them from starting. The run has failed, unless
  the stop goes on to keep something else from starting, as in a group that
  carries on past failures: it has then stopped, with the failure in its error.
- **Nothing in the group may hold a stop for ever, or end the group early.**
  It is sequential and stops at its first failure, every step in it has a
  `Timeout`, and it has no gate, failure handler or `DrainOnStop` group inside
  it. `NewPlan` reports one that breaks these. A step in it that returns
  `ErrSkipGroup` or `ErrSkipRun` fails.
- **`State.Next().Draining` lists the groups a stop is waiting for,** so a status
  command can say "stopping after web1" instead of "stopped".
- **On a resume it is a group like any other.** One that was interrupted is
  entered again, and each step's `Check` says what is left.
- **A rollback takes no notice of it:** there a stop takes effect between any
  two `Undo`s.

## Stopping after an element

`WithStopAfter(path)` stops a run once the step or group at `path` has
finished: a tool's `--stop-after prechecks`, or a test that stops a run at
each element in turn and resumes it each time.

- **The path is in full or from below the root:** `deploy/eu/web1` or
  `eu/web1`. `Run` refuses, with an error that matches `ErrBadStopAfter`
  and a nil `Result`, before it writes anything: a path that names no
  element, or names one in full and another from below the root; the root; a
  gate, whose release is leave to carry on, so name the element before it;
  and a group's failure handler. `Rollback` refuses the option.
- **The run makes the stop itself,** as the element finishes and before its
  group goes on, so nothing after it starts, not even a sibling in a parallel
  group with a free slot. An observer that calls `Stopper.Stop` when it sees
  the element finish can't promise that. The element's finished event is
  followed by a `stop.requested` with `by` `stop-after` and `who` the
  element's path, which `DescribeState` shows as "asked to stop after" it.
- **From there it is a graceful stop like any other.** Siblings already
  running finish. A `DrainOnStop` group that has started runs to its end
  first. The outcome is `stopped`, the error matches `ErrStopped`, and the
  next `Run`, without the option, carries on.
- **Finishing means passed or skipped.** An element skipped because an
  earlier attempt finished it counts, and so does one inside a group skipped
  as settled: a run given the same path again stops at the same place, and
  does nothing past it. So does one skipped because a step before it
  returned `ErrSkipGroup`.
- **Otherwise the option changes nothing.** An element that fails fails the
  run as usual. A run that never reaches the element, after a failure or a
  step's `ErrSkipRun`, ends as it would have. With nothing left to do after
  the element, the run passes.

`res.StoppedCleanly()` is true when the outcome is `stopped` and nothing that
ran failed. It is false for a stop whose error also has a
failure in it, such as a parallel sibling that failed while the run stopped;
for a cancel, whose error matches `ErrStopped` too; for a failure; and for a
run that passed. It does not say who made the stop.

`res.StoppedAfter()` is `StoppedCleanly` and the stop was the one
`WithStopAfter` made. A tool uses it to tell "stopped where you asked" from
everything that needs someone to look, which includes a clean stop made
before the run got there: by Ctrl-C through a `Stopper`, by another process
with `RequestStop`, or by a gate's `TimeoutStop`. Whoever made it, the
`Result`'s `Stop` says, as the journal records it: `By` is `stopper`,
`control`, `timeout` or `stop-after`, and `Who` who asked. Only the first
stop counts, so one made after the run stopped after the element changes
nothing; a cancel outranks it, so `StoppedAfter` is false for a run asked to
cancel as it stopped.

## Keeping an incompatible build out

A plan's fingerprint is its shape. A later build can keep every path and
still mean something else by what is recorded under one: a step that records
another value, a `Check` that takes something else for granted. Nothing in
the plan says so, and the tool is the only one that knows.

So the tool says it in its inputs: an identifier for the operation, and one
for each step whose record could be read differently, changed only when the
meaning changes.

```go
type inputs struct {
	Target    string    `json:"target"`
	Contracts contracts `json:"contracts"`
}

type contracts struct {
	Operation string            `json:"operation"`
	Steps     map[string]string `json:"steps,omitempty"` // by path
	Migration string            `json:"migration,omitempty"`
}
```

- **A build with other contracts is refused** before any `Check`, `Run` or
  `Undo` is called and before anything is written, whether it calls `Run`,
  `Run` with `Force`, or `Rollback`. The error is `ErrInputsChanged`, and
  names each contract that differs. If the plan's shape differs as well, the
  shape is asked about first: the error is `ErrPlanChanged` until
  `WithPlanChange` accepts the shape.
- **A transition the tool supports is its own to approve.** Before it calls
  `Run`, it compares the contracts the journal has, from `Journal.State()` and
  `DecodeInputsOf[T]`, with its own, as in [Checking changed
  inputs](./recipes.md#checking-changed-inputs), and gives `WithNewInputs` only
  for a transition it knows. The attempt's `run.started` then records the new
  contracts, the name of the migration and the fields that changed, before any
  step starts. The old ones stay in the attempt before it.
- **A journal with no contracts is refused in the same way**, until the tool
  approves that one: nothing makes a matching identifier up.
- **It works both ways.** A build from before the tool had contracts brings
  none, and is refused a journal that has them. `WithNewInputs` is the way
  round all of this, so a tool that relies on it gives that option only to a
  change it has looked at.
- **The approval does not outrank the journal.** A rollback past an
  irreversible step, a step with no `Undo` and no `NoUndo` and a
  changed kind are refused whatever the tool gives.

The tool can check anything else the same way, on every attempt. One worth
making under `WithPlanChange`: a step added to a group that had finished
makes a resume enter that group again, where its `Ensure` steps run and its
`Check`s are called. `Journal.State()`, read before the attempt, shows that
the group had finished.

## A status command

The `cli` package's `DescribeState(st)` renders a `State` as text for a status
command:

```text
attempt 1  run       failed

failed       release
passed       ├── build
failed       └── publish
failed           ├── upload  (connection refused)
not-reached      └── announce

next: run resumes it, or rollback undoes it
```

- **Every attempt and how it ended.** One with no outcome is running if
  `State.Live` says a process holds the journal, and interrupted if not,
  during the steps it was in the middle of, as in `interrupted during
  release/publish/upload`. One made with `Force` says so, as
  `AttemptState.Forced` does, and so does one that was asked to stop.
- **The plan as `Describe` draws it,** with where each element stands. A
  skipped element says why, and whether its work is done. A failed step gives
  its error, as does a failed group that no failed child explains, and a
  step whose `Undo` failed gives that error. A gate waiting for approval, a
  group a stop is waiting for and the point of no return say so. A group's
  failure handler comes after its children, and an `OrderFrom` group's
  children come in the order it settled.
- **Then the elements a change of plan removed, and the warnings.**
- **The last line says what comes next,** from the latest attempt, as in the
  guide's table. A rollback is refused there for the point of no return, and
  for a step that ran and that a change of plan removed with its `Undo`. It is
  written from `State.Next()`, below, so the two always agree.

It has no times in it, so the same journal always gives the same text, and a
test can compare it. A state with no attempts gives `nothing has run yet`.

Four of the statuses an element can have, as
[Reading the status](./guide.md#reading-the-status) lists them, are easy to
misread:

- **`started` is not the same as running.** When `State.Live` is true, a
  process has the journal open and is working on it. When it is false, the
  process that started the element died part-way, and the next `Run` picks it
  up. The same goes for an attempt whose `Outcome` is empty.
- **`skipped` usually means done.** The reasons `done`, `earlier-attempt` and
  `settled` say the work was already complete, and `condition` that a
  `SkipWhen` condition skipped a check. Any other reason says the run or the
  group ended before the element was reached. `ElementState.Done` gives the
  answer either way.
- **`stopped` is not always clean.** A group is `stopped` when a stop kept
  some of its children from starting and none of those that ran failed, and
  a gate when a stop ended its wait. The plan's root has the run's outcome
  instead, which is `stopped` whenever the stop kept anything from starting,
  even with a failed child beneath it. `StoppedCleanly` tells the two apart.
- **`not-reached` after a rollback means undone.** A step that a rollback
  undoes goes back to `not-reached`, ready to run again. A step whose `Undo`
  failed keeps its status and has an `UndoError`, and a group around work that
  could not be undone reads `started`.

A status or approve command that wants more than the text reads the same
`State`:

- **`AttemptState.InFlight`** lists the steps and gates an attempt started
  and did not finish, in the order it started them, and for a rollback the
  steps whose `Undo` it started and did not finish. It is empty once the
  attempt has an `Outcome`. One that was interrupted keeps what it was in the
  middle of, and later attempts don't change that. It
  is worked out from the `step.started`, `step.finished`, `undo.started` and
  `undo.finished` events, so journals written before it have it too.
- **`State.Next().Gates`** has the gates that a live run is waiting at for
  approval, in plan order. An approve command can approve the only one without
  being told which, and list them when a parallel group has several. It is
  empty once the runner has gone: the gates wait for nothing until a resume
  reaches them again.
- **`State.Next()`** says what comes next as a value, so a status command
  can say which of its own commands to run without repeating the decision.
  Its `Situation` is one of:

  | `Situation`       | The latest attempt                                                            | Next                                      |
  | ----------------- | ----------------------------------------------------------------------------- | ----------------------------------------- |
  | `nothing-run`     | There is none                                                                 | `Run` starts it                           |
  | `draining`        | Is live, and a graceful stop waits for the `DrainOnStop` groups in `Draining` | Wait                                      |
  | `stopping`        | Is live, a run or a rollback, and was asked to stop or cancel                 | Wait                                      |
  | `waiting`         | Is a live run waiting at the gates in `Gates`                                 | Approve one, or wait                      |
  | `rolling-back`    | Is a live rollback                                                            | Wait                                      |
  | `running`         | Is a live run, and none of the above                                          | Wait                                      |
  | `rolled-back`     | Is a rollback that passed                                                     | `Run` does again what it undid            |
  | `finish-rollback` | Is a rollback that didn't                                                     | `Rollback` again; `Run` is refused        |
  | `finished`        | Is a run that passed                                                          | Nothing; `Run` is refused without `Force` |
  | `resume`          | Is a run that didn't                                                          | `Run` resumes it                          |

  Live is as `State.Live` says: an attempt with no outcome whose runner has
  gone was interrupted, and is resumed or rolled back again like one that
  failed. `Rollback` says whether a rollback would start: `undoes` if it
  would, and if not, why: `busy` while an attempt is live, `nothing-to-undo`
  (`ErrNothingToRollBack`), `irreversible`, with the step in
  `PointOfNoReturn` (`ErrIrreversible`), `removed-with-undo`, with the
  steps in `Removed` (`ErrPlanChanged`), or `undeclared`, with the steps that
  have no `Undo` and no `NoUndo` mark in `Undeclared` (`ErrNoUndo`). Neither
  can say what depends on the call: a plan of another shape, or other inputs.
  More
  situations and verdicts may come in a minor release, so a `switch` over
  either needs a `default`.
- **`NodeSpec.Element(path)`** finds the element at a path anywhere in a
  spec, its failure handlers' included, with everything beneath it:
  `st.Plan.Element(path)` looks up an element a user named, or one a `State`
  method returned, in the plan the journal keeps. `p.Spec().Element(path)`
  does the same for a `Plan`.

`cli.Describe(*st.Plan)` draws the plan alone, from the spec the journal
keeps, for a tool that has the journal but not the steps. It is the tree that
`cli.Describe(plan.Spec())` draws for a program that builds the plan.

A run that passed may still have something to say. `State.Warnings()` lists
what its steps recorded as wrong without failing, with `RecordWarning` or as
items with the status `warned`, so a tool can exit differently for a run that
passed with warnings. A step that an earlier attempt finished with a warning
still has it after the attempts that skipped it, what a try that failed
recorded goes once the next try calls `Run`, and what a step's `Undo`
recorded still stands after the rollback that undid it. The plain and terminal
observers list the warnings recorded in the attempt they show, after its
outcome; `State.Warnings()` has those of earlier attempts as well.

`Inspect` gives the state. A tool that wants the events too, for a report or to
show the messages and output that the state does not keep, calls
`ReadEvents(path)`: it returns every event with the state they replay to, from
one reading of the journal, whether or not a run is still writing it.

A rollback that passed has undone each step that ran and has an `Undo`, and
put each `NoUndo` step that ran back at never started. In a journal from before
v0.12.0 it may also have passed over a step with neither. That step keeps its
outcome: `DescribeState`'s "it is undone" is not true of it, and `Run` skips it
if it is an `Effect` that passed and has no `Check`.

## Following a run

`Follow` replays the events already in the journal, then delivers new ones as
they are written. `FollowOptions` chooses what of that history a viewer gets:

- **`After`** skips everything up to a sequence number, for a viewer that
  already has a `State` and follows on from its `LastSeq`.
- **`History: HistoryAll`,** the default, replays every event.
- **`History: HistoryLifecycle`** replays the lifecycle events alone: runs,
  groups, steps, values, items and warnings. A viewer that joins late gets
  the plan and where everything stands without hours of old output, which is
  passed over without being decoded, so it is quick on a long journal.
- **`HistoryInclude`** adds kinds to `HistoryLifecycle`'s history, such as
  `EventCustom` for a viewer that shows custom events, or `EventStepRetry`
  for one that counts retries. The best-effort kinds it does not list are
  still passed over unread. It may list `EventOutput`, and every old output
  line is then decoded and delivered. `HistoryAll` ignores it.
- **Events written after `Follow` is called are always delivered,** whatever
  `History` and `HistoryInclude` say.

```go
opts := pipeline.FollowOptions{
	History:        pipeline.HistoryLifecycle,
	HistoryInclude: []pipeline.EventKind{pipeline.EventCustom, pipeline.EventStepRetry},
}
```

`Follow` returns when the journal's latest attempt has ended and no process
holds the journal, or with `ErrRunnerGone` when its runner died without
ending it. `KeepFollowing` waits for the next attempt instead, until the
context is done. `Next` follows one attempt in place of the latest: the
first to start after `After`, the one whose `run.started` is the first with
a sequence number greater than `After`.

It is for a launcher that starts a run in another process and follows it.
The launcher can't know the attempt's run ID, as the run draws it, so it
notes where the journal ends before it starts the run, and follows the
attempt that starts after that:

```go
// Where the journal ends: zero when there is none yet.
var after int64

st, err := pipeline.Inspect(journal)

switch {
case err == nil:
	after = st.LastSeq
case !errors.Is(err, pipeline.ErrNoJournal):
	return err
}

// Start the run in a process of its own, then follow what it writes.
start()

st, err = pipeline.Follow(ctx, journal, pipeline.FollowOptions{After: after, Next: true}, view)
```

- **Without `Next`,** `Follow` can find the attempt before, which has
  finished, before the new runner has taken the journal, and return with it.
- **The attempt is the first to start after `After`,** a rollback as much as
  a run, whichever process started it. With `After` zero it is the journal's
  first attempt. An attempt that started before `After` is not the next one,
  even if it never finished: `Follow` passes over it.
- **`Follow` waits for the attempt to start,** and for the journal file to
  appear, however long that takes. It can't tell an attempt yet to start from
  one that never will: a run refused before it starts, with
  `ErrJournalBusy` or `ErrPlanChanged` say, writes nothing. Bound the wait
  with the context. Once the run's process has exited, `Inspect` says
  whether the attempt is in the journal: if it shows no more attempts than
  before the run was started, none will start, and if it does, `Follow`
  returns of itself once it has read it.
- **It returns at the attempt's `run.finished`,** and reads no further, even
  while the runner holds the journal or later attempts follow. The attempt
  is the last of the returned state's `Attempts`, and its `LastSeq` is the
  `run.finished`'s.
- **The observers get that attempt's events alone,** as its runner's
  observers did, and nothing of an earlier attempt, even what it wrote after
  `After`. A run gives its observers one attempt, and a view built for one
  would otherwise draw the attempts before it too. `History` and
  `HistoryInclude` apply to the attempt's events as to any, so a viewer that
  attaches late still gets what the attempt wrote before, or its lifecycle.
  `After` leaves none of them out: they all come after it. The returned
  state counts every event read, of every attempt.
- **`ErrRunnerGone`** comes when the attempt has started and not finished,
  and no process holds the journal, or another attempt has started since:
  its runner is gone either way.
- **It can't be combined with `KeepFollowing`:** `Follow` returns an error at
  once.

`Next` attaches a viewer to an attempt that is already running, too. A
viewer that comes along during the eleventh attempt, after ten that failed
say, wants that attempt from its start: its `run.started`, which has the
plan the viewer draws, then where it stands, then what it writes. Following
the latest attempt, `After: 0` replays the ten before it too, and the
journal's `LastSeq` leaves out its `run.started`. Each of `State.Attempts`
has `Seq`, the sequence number of the attempt's `run.started`, and `Next`
with `After` one before it follows that attempt alone:

```go
st, err := pipeline.Inspect(journal)
if err != nil {
	return err
}

attempt := st.Attempts[len(st.Attempts)-1]

st, err = pipeline.Follow(ctx, journal, pipeline.FollowOptions{
	After:   attempt.Seq - 1,
	Next:    true,
	History: pipeline.HistoryLifecycle,
}, view)
```

- **The attempt's `run.started` is the first after `After`,** so `Next`
  follows that attempt, and the observers get it from its start and nothing
  of the attempts before. `HistoryLifecycle` leaves out the output it wrote
  before `Follow` was called; what it writes after is delivered whole.
- **`Follow` returns at the attempt's `run.finished`,** or with
  `ErrRunnerGone` if its runner dies first, as for any `Next`.
- **It works for any attempt, running or not,** a rollback as much as a run:
  a viewer can replay the third of ten in the same way. It returns at once
  for one that has finished.
- **`Seq` is read from every journal,** those written before it was added
  among them: every event has always had its sequence number.

A viewer that is given the events in some other way, such as over a network,
keeps a `State` of its own: `Apply` replays one event onto it, as `Replay` does
a slice, and the zero `State` is ready to use.

## A run in your own process

A server that runs operations in the background has the `*Journal` of each,
and watches and controls it through that. The methods are named after the
functions that do the same for a journal file, and take the same arguments but
for its path:

- **`j.Follow`** delivers the events to observers, on whichever goroutine
  calls it. It does not poll: each write wakes it. A viewer that is slow holds
  up neither the run nor another viewer. An attempt's `run.finished` is
  delivered once the attempt is over, its own observers flushed, so a server
  can start the next one as soon as a viewer has seen it.
- **`j.State`** is where everything stands now.
- **`j.Approve`** releases a waiting gate, and **`j.RequestStop`** stops or
  cancels the run. Each returns once the journal has it, and the journal says
  who asked. Its `By` is `control`, as for a request from another process, but
  there is no `UID`.

They work on a `MemoryJournal` too, and differ from the functions in what they
ask: whether an attempt is in progress on `j`, where the functions ask whether
any process holds the file.

- **`ErrNotRunning`** comes when no attempt is in progress on `j`, even while
  it is open.
- **`j.Follow` returns when the attempt ends,** though `j` stays open, or at
  once when there is none. Give it `Next`, with `After` the state's `LastSeq`,
  to be sure of an attempt that another goroutine is about to start, or
  `KeepFollowing` to stay for every attempt to come. It then returns
  `ErrJournalClosed` if `j` is closed.
- **`ErrRunnerGone`** comes when the latest attempt has not finished and
  nothing is running it: the server was restarted since, say, and the
  operation is waiting to be resumed.
- **Don't call them from the run's own observers.** The run waits for its
  observers, so it could never answer. Call them from another goroutine.

A page that draws only where the steps stand needs no history: it takes
`j.State()`, then follows on from its `LastSeq`, applying each event to that
`State`. [examples/06-web](../examples/06-web) does this. One that draws
progress too follows from the start: see
[Progress on page load](./recipes.md#progress-on-page-load).

## Reading a journal from another process

[Watching and controlling from
elsewhere](./guide.md#watching-and-controlling-from-elsewhere) introduces
`Follow`, `Inspect`, `Approve` and `RequestStop`. This section has what goes
around them.

When there is no journal file at the path, `Inspect`, `ReadEvents` and
`Follow` return an error that matches `ErrNoJournal`, and `fs.ErrNotExist`
too, while a journal that exists and is empty, as `OpenJournal` leaves one,
is an empty `State` with no attempts. `OpenExistingJournal`, for a writer
that has nothing to do without a journal, returns such an error too, and
creates nothing. `Follow` with `KeepFollowing` or `Next` waits for the
journal to appear instead. `Approve` and `RequestStop` return
`ErrNotRunning` either way, matching `ErrNoJournal` too when there is no
journal.

A viewer often needs something the plan does not say before any step has
reported, such as the layout of the fleet it is to draw. `WithRunData` records
such data with the attempt, and each of `State.Attempts` has it as `Data`. It is
the attempt's own: unlike the inputs it binds nothing, and a later attempt may
be given other data, or none.

`Approve` and `RequestStop` leave their requests in a directory that `Run`
makes beside the journal, named after it with `.control` added, and return
once the journal shows the run acted on them. The run removes the directory as
it ends, if nothing is left in it.

The journal and that directory belong to the user who started the run, and
only that user can read or write them. Viewers and approvers run as the same
user. A journal has one writer at a time: a second `OpenJournal` fails with
`ErrJournalBusy`, and the error names the process that last wrote to it.

That lock is the journal's and no more. It is held while the journal is open,
not between attempts, so it reserves nothing for whoever ran the operation
last. It knows nothing of the system being worked on: two journals are two
operations, and nothing here keeps them off the same hosts. And it is a lock
on a file, between processes on one machine: whether it holds between machines
that share the file depends on the filesystem, and is not to be relied on. A
tool that needs any of these takes a lock of its own.

## Observers that deliver later

An observer is called on the goroutine that wrote the event, so one that hands
the event on to be delivered later, such as an `AsyncObserver`, may not have
delivered it when the attempt ends. Such an observer is a `Flusher`: its
`Flush(ctx)` returns once it has delivered all it was given.

- **`Run`, `Rollback` and `Follow` call `Flush`** on every observer that is a
  `Flusher`, after the last event, once the journal is released, so a slow
  view never keeps the journal held.
- **The wait is bounded.** They wait for up to `DefaultFlushTimeout`, 5s, for
  all of them together. `WithFlushTimeout`, or `FollowOptions.FlushTimeout`,
  changes it, and a negative one skips the wait.
- **The wait outlives a cancelled context,** since a cancelled run's last
  events matter most.
- **A `Flush` that fails or panics changes nothing:** the attempt's result
  and error are as they were.
- **`AsyncObserver.Flush`** waits until everything queued has been delivered,
  then flushes the observer it wraps, if that is a `Flusher` too. It keeps
  taking events, so one `AsyncObserver` can serve several runs in turn.
  `Close` is for when it should take no more. Its goroutine runs only while
  events are waiting, so one that is never closed holds nothing once idle.

## Logging a run through slog

The `observers/slogobs` package writes each event as a record to a
`*slog.Logger`, for a program that already ships its logs somewhere:

```go
logger := slog.New(slog.NewTextHandler(os.Stderr, nil))

_, err := pipeline.Run(ctx, plan, j,
	pipeline.WithObservers(slogobs.New(logger, slogobs.Options{})))
```

```text
time=2026-12-17T10:00:00.000Z level=INFO msg=run.started run=3f9c1e0a5b7d2e48 path=deploy attempt=1 pid=4242 host=web1
time=2026-12-17T10:00:00.104Z level=INFO msg="applying 3 migrations" run=3f9c1e0a5b7d2e48 path=deploy/migrate kind=message
time=2026-12-17T10:00:01.317Z level=ERROR msg=step.finished run=3f9c1e0a5b7d2e48 path=deploy/release outcome=failed ms=212 error="registry unreachable" error_kind=error
```

- **The record's time is the event's,** not the time it is logged, so a log
  written from `Follow` or behind an `AsyncObserver` says when things
  happened.
- **The message is the event's kind,** such as `step.finished`. A message, a
  warning and an output line have their own text as the message, and their
  kind in a `kind` attribute.
- **The level** is Error for a run, group, step or undo that failed or was
  cancelled, and for a failed item; Warn for one that was stopped, a retry, a
  warning, a warned item, a warn message and a change of plan; Debug for
  `step.running`, custom events, output and progress;
  Info for the rest, a step's targets named as pending among them. The
  handler's level decides what is written, and nothing is built for a record
  it leaves out.
- **The attributes** are `run`, the attempt, and `path`, then the event's
  fields under their journal names in snake_case, left out when empty as the
  journal leaves them out: `attempt`, `pid`, `host`, `forced` and `rollback` on
  `run.started`, with the attempt it resumes as `resumes_run`,
  `resumes_attempt`, `resumes_rollback`, `resumes_outcome`,
  `resumes_interrupted` and `resumes_in_flight`; `outcome`, `reason`, `skip`
  and `ms` on what finished, and `no_undo`, the reason given, on the
  `undo.finished` of a step marked `NoUndo`; `try` on a retry, on
  `step.running` and on a warning; `key` on a value; `item`, `item_status` and
  `message` on an item; `item_status` and `targets` on `targets`; `key`,
  `message`, `current`, `total` and `started` on progress; `stream` and
  `continued` on output; `type` and `data` on a custom event; `prompt` and
  `deadline` on `gate.waiting`; `by`, `who`, `uid` and `policy` on
  `gate.released`; `mode`, `by`, `who` and `uid` on `stop.requested`; `added`
  and `removed` on `plan.changed`; `order` on `group.started`. An error, a
  failed item's included, is `error`, its message, `error_kind`, `error_stack`
  for a panic, `error_code` from an `ErrorCoder`, `error_permanent` for a
  `Permanent` error, and `error_details`, an `ErrorDetailer`'s details as JSON,
  cut to `ValueLimit` bytes. Details are logged by default: they are recorded
  redacted, and the limit keeps a record small.
- **`slogobs.Options`** turns on `Output` and `Progress`, logged at Debug, and
  `Values`, which adds a recorded value as JSON, cut to `ValueLimit` bytes:
  300 unless it says otherwise, and no limit if it is negative. The same
  limit cuts a custom event's data and an error's details.
- **It never logs what redaction passes over:** the plan, the inputs, labels,
  run data, an item's data, or a recorded value unless `Values` is on.
  Recorded values are not redacted, so turn `Values` on only where every one
  may be logged. Messages, output, errors and custom data arrive redacted.
  Nor does it log `fingerprint`, `inputsDigest` or `inputsChanged` from
  `run.started`: the first two only identify the plan and the inputs, and the
  JSON pointers of `inputsChanged` can hold the inputs' own data, such as a
  map's keys.
- **It writes on the run's goroutine,** as every observer is called. Put it
  behind `NewAsyncObserver` if its handler can block. It keeps nothing
  between events, so one can serve several runs at once.

## Testing what a step reads

`pipelinetest.RunStep` builds a plan around the step under test. `Under`
puts the step in its groups, and the plan has another step only at a path
given to it:

- **`Given(path, key, value)`** puts a step at `path` that records `value`
  under `key`, so loading a `Record` of it finds the value.
- **`Ran(path)`** puts a step at `path` that records nothing, so loading a
  `Record` of it reports no value and no error, as for a step that ran without
  recording the key. Use it to test what a step does when an earlier one
  left nothing behind.
- **Any other path** is not in the plan, so loading a `Record` of it fails
  with `ErrUnknownPath`, as it would in a real plan.

The steps given with `Given` and `Ran` run, and pass, before the step under
test.

## Testing an Undo

`pipelinetest.RunUndo` is `RunStep` for a step's `Undo`. It runs the step, so
its `Run` records what its `Undo` reads, then rolls the run back, and returns
what the rollback did to the step: `Err` is the error `Rollback` returned, and
`Element` says where the step stands. It fails the test if the step's `Check`
found the work done, since its `Run` was never called and there is nothing to
undo.

`pipelinetest.CheckUndoIdempotent` is `CheckIdempotent` for an `Undo`, and
takes the same two functions. For each event the `Undo` writes, it runs the
step on a fresh system, rolls it back, crashes just after that event, and
rolls back again, which has to pass. It also crashes the run just after
`step.running`, before rolling back, so the `Undo` has to cope with a `Run`
that was cut off. As with `CheckIdempotent`, check the system's final state
in a `t.Cleanup` that the first function registers.

## Testing a step against crashes

`pipelinetest.CheckIdempotent` tests the
[first rule of a step](./guide.md#rules-for-a-step). It
crashes the step after every event it writes, resumes it, and fails if the
resumed run does not pass. Give it a function that makes a fresh system, and
one that builds the step on it. The first registers a `t.Cleanup` that checks
the system's final state, once for each crash:

```go
func TestFile_SurvivesACrash(t *testing.T) {
	t.Parallel()

	pipelinetest.CheckIdempotent(t, func(t *testing.T) string {
		t.Helper()

		dir := t.TempDir()

		// Once the resumed run has passed, the file is as it should be.
		t.Cleanup(func() {
			if got, _ := os.ReadFile(filepath.Join(dir, "index.html")); string(got) != "<h1>hello</h1>\n" {
				t.Errorf("index.html holds %q", got)
			}
		})

		return dir
	}, func(dir string) pipeline.StepNode {
		return pipeline.Effect("index.html", file{filepath.Join(dir, "index.html"), "<h1>hello</h1>\n"})
	})
}
```

This tests the `file` step of the guide's tool, in
[examples/internal/readme/tool](../examples/internal/readme/tool/main_test.go).

## What a simulated crash finds

A simulated crash is a journal that refuses every write after a chosen event.
That finds the hazard that matters most, a step that changed the system with
nothing recorded. It is not a process dying:

- **The crash points are the run's writes to the journal.** A step that
  changes the system in several stages, with nothing written between them, is
  crashed before the first and after the last, never between two. Have it
  `Record` what it is about to do, or make the fake system fail at that stage.
- **A resumed run that passes has only passed.** A step that does its work
  twice without an error passes too. That is what the final-state check is
  for: how many times, and what is there.
- **Nothing is killed, and no disk is involved.** The step's code runs on to
  its next write, which fails, and the journal is in memory. A test that kills
  a child process working on a file journal covers what these can't: this
  module's `TestResume_AProcessKilledAroundItsEffect` is one to copy. Even
  that is not a power cut, which leaves only what was synced.

## Golden files of a journal

An observer, a status command or a report is tested by what it makes of a
journal recorded from a real run. Check the journal in under `testdata`,
copied from a run or written by a test, and hold the text to a golden file:

- **`pipelinetest.ReadJournal(t, path)`** returns the journal's events, read
  with `ReadEvents`. It fails the test on what a run would refuse: no file,
  something that is not a regular file, a damaged line, or a journal from a
  newer release. It takes no lock, so it works on every platform.
- **`pipeline.SplitAttempts(events)`** splits the events by their `Run`, one
  slice for each attempt, a rollback included, in the order they appear. A
  run gives its observers one attempt's events, so give each attempt to a
  fresh observer to see what that attempt showed. It is in the core
  package, for a status command that shows what an attempt wrote.
- **`pipelinetest.Play(t, events, observers...)`** gives each event to every
  observer in turn, as a run does, then waits for a `Flusher` such as an
  `AsyncObserver` to catch up. The journal holds the events a run's
  observers were given, so an observer shows what it showed live. A panic in
  an observer fails the test rather than being recovered.

Here a run of the guide's publish tool and its rollback are held to what
the plain view showed and what its `status` command says:

```go
func TestPublish_ShowsARecordedJournal(t *testing.T) {
	t.Parallel()

	events := pipelinetest.ReadJournal(t, "testdata/site.jsonl")

	// What the plain view showed of each attempt: a run, then a rollback.
	var view bytes.Buffer
	for _, attempt := range pipeline.SplitAttempts(events) {
		pipelinetest.Play(t, attempt, plain.New(&view))
	}

	golden(t, "view", view.Bytes())

	// What the status command says of the journal.
	st, err := pipeline.Replay(events)
	if err != nil {
		t.Fatal(err)
	}

	golden(t, "status", []byte(cli.DescribeState(st)))
}
```

The test is in
[examples/internal/readme/tool](../examples/internal/readme/tool/main_test.go).

`golden` is the test's own: it compares the text with
`testdata/<name>.golden`, and writes that file instead when the environment
variable `UPDATE_GOLDEN` is set. A flag would do as well in one package, but
`go test ./...` with a flag fails in the packages that don't define it.

Golden files and journals are compared byte for byte. Keep a checkout on
Windows from changing their line ends with a `.gitattributes` beside them:

```text
*.golden -text
*.jsonl -text
```

`cli.DescribeState` of `Replay(events)` gives the same text for the same journal, and
the plain observer's text has only the durations the journal recorded, so
both make stable goldens. A view that shows the time now, or the time since
an event, needs that time given to it.

## Answering a gate from a terminal

`cli.StdinApprover` asks on standard error and reads standard input.
`cli.LineApprover(r, w)` does the same with any reader and writer, such as a
pseudo-terminal or a socket. A line of `yes` or `y`, in any case, approves.
Any other line asks again.

- **The input is read only while a gate asks**, a byte at a time. Nothing
  past the answer's line is taken, so once `Run` returns the program can read
  the rest itself.
- **A gate released some other way stops the read**, as far as the reader
  allows. A reader with a `SetReadDeadline` method, such as a `net.Conn` or a
  pipe, is given a deadline in the past, which is then cleared. A file with no
  deadlines, as standard input on a terminal usually is, is read on Linux and
  macOS only once it is ready, so the approver stops waiting on it within a
  twentieth of a second. Any other reader keeps one read waiting, which takes
  the next byte.
- **The run waits for its approvers to stop.** Once a gate is released, by
  whatever means, the run goes on only when every approver it asked has
  returned from `Wait`, so in the first two cases above nothing is reading the
  input once `Run` returns. An approver that doesn't return within a second,
  because it ignores its context, is left to finish on its own, and the run
  goes on with a warning: `approver <name> did not stop within 1s`.
- **A line read after its gate has gone is dropped**, and the rest of a line
  begun for a gate that has gone asks again, so an answer typed for one gate
  never approves another.
- **Gates asking at once share the input.** Each line goes to the gate that
  has waited longest. Every `StdinApprover` shares standard input. Give every
  gate that reads one reader the same `LineApprover`.
- **The end of the input withdraws the approver**, at the gate asking and at
  every later one, as a lost terminal does.
