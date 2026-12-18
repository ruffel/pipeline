# Reference

The rules in full, for what the [README](../README.md) introduces. The
examples build on the plan in [Bigger plans](../README.md#bigger-plans).
[The run model](./model.md) has them in one place: states, tables and what may combine.

- [Resume rules](#resume-rules)
- [Rollback rules](#rollback-rules)
- [What a step can do](#what-a-step-can-do)
- [Classifying errors](#classifying-errors)
- [A step left standing](#a-step-left-standing)
- [Typed recorded values and inputs](#typed-recorded-values-and-inputs)
- [An order decided during the run](#an-order-decided-during-the-run)
- [A group that finishes before a stop](#a-group-that-finishes-before-a-stop)
- [Stopping after an element](#stopping-after-an-element)
- [Keeping an incompatible build out](#keeping-an-incompatible-build-out)
- [A status command](#a-status-command)
- [Following a run](#following-a-run)
- [Observers that deliver later](#observers-that-deliver-later)
- [Logging a run through slog](#logging-a-run-through-slog)
- [Testing what a step reads](#testing-what-a-step-reads)
- [Testing an Undo](#testing-an-undo)
- [Golden files of a journal](#golden-files-of-a-journal)
- [Answering a gate from a terminal](#answering-a-gate-from-a-terminal)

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
`WithResume(ResumeTrust)` skips passed `Effect` steps without calling `Check`.

"Runs again" has one exception of its own: an `Observe` step, or a group of
nothing but `Observe` steps, with a `SkipWhen` condition. The condition is
asked each time an attempt reaches the element, before it starts, and a skip
is recorded as `skipped` with reason `condition`, after an info message with
the reason the condition gave. It is for checks that are only true before the
work starts, such as that every node is healthy: after an attempt that took a
node down and failed, they would fail every resume. Keyed on `Prior` or on a
value an earlier attempt recorded, the condition lets the resume reach the
work.

- **The condition reads, and writes nothing.** Its `SkipContext` has `Prior`,
  `Recorded` (as `StepContext.Recorded`, `ErrUnknownPath` and all), `Inputs`,
  `Attempt`, `Labels` and `Path`, and it reads a `Record[T]` with
  `FromSkipContext(c)`. A condition that panics fails the element,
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
maintenance for an upgrade passes on the first attempt, and a resume after
something turns maintenance back on does not turn it off again. Put a setting
that must hold for the whole run at the root of the plan, which is unfinished
until the run passes, or in the group whose work needs it. `Describe` marks
each `Ensure` step inside a group with the group it holds until:

```text
upgrade
├── maintenance-off (ensure)
└── node1
    └── drained (ensure, until node1 passes)
```

The journal belongs to one operation and one plan:

- **A changed plan is refused** with `ErrPlanChanged`, if its paths or kinds
  differ. Descriptions, labels, limits, timeouts and retries can change, so a
  rebuilt tool can resume.
- **`WithPlanChange(MatchByPath)` accepts one**, for a fixed build that adds or
  removes steps. Elements are matched by path. One in both plans keeps its
  record, and a changed kind is still refused. A new one has never started, and
  a group that had settled is entered again for it. A removed one keeps its
  record and is listed in `State.Removed`; if it ran and had an `Undo`,
  `Rollback` refuses, because the code to undo it has gone. The journal then
  belongs to the new plan, so later attempts need no option.
- **A finished journal is refused** with `ErrAlreadyComplete`, once its latest
  attempt has passed. Start a new journal for a new operation, or give `Force`
  to run the whole plan again.
- **`Force` runs every step again**, and `Check` decides each one. An `Effect`
  step with no `Check` has nothing to stop it, so its `Run` is called again.
  To re-apply the settings and repeat the checks of a finished operation
  without redoing its work, don't force it: build a plan of only those
  `Ensure` and `Observe` steps and run it on a new journal.
- **A gate that nothing can release is refused** with `ErrGateUnreleasable`,
  before anything runs: on a `MemoryJournal`, which `Approve` can't reach, a
  gate with no `Approvers` and no `Timeout` could only wait until the run is
  stopped. The error names every such gate.
- **A gate whose approvers all withdraw fails**, with `ErrGateUnreleasable`
  and the gate's path, if it is on a `MemoryJournal` and has no `Timeout`:
  nothing else could release it. The journal records it failed and not
  released, and the run fails; a later attempt waits at it again. On a file
  journal, or with a `Timeout`, it waits on for `Approve` or the timeout.
- **If the journal can't be written, the run stops.**

An attempt that follows one that did not pass says so on its `run.started`,
in `Event.Resumes`: that attempt's number and run, how it ended, and, if it
was interrupted, what it was in the middle of, as `AttemptState.InFlight`
lists it. An observer sees only the attempt it watches, and this is how it
can tell that the attempt carries on from a crash during `upgrade/apply`,
before any step finishes `recovered`. `PlainObserver` writes it under the
run's first line, and `NewSlogObserver` adds it to the `run.started` record:

```text
▶ upgrade
  ↻ resuming after attempt 1, interrupted during upgrade/apply
```

An attempt that follows one that passed has none, and nor does a forced one,
which starts over. A rollback has one after a run that did not pass, whose
work it undoes, and after a rollback that did not pass, which it finishes.
`State` takes no notice of it: it has the attempts themselves.

## Rollback rules

`Rollback` undoes what the journal says was done. It takes every `Effect` and
`Ensure` step whose `Run` was called, whether that `Run` passed, failed or was
interrupted, and calls each one's `Undo`, one at a time, in reverse plan order.

- A step whose `Run` no attempt called isn't undone: one that `Check` found
  already done when it was first reached, for example. A step that an earlier
  attempt ran is undone, even if a later attempt skipped it as done.
- The steps of an `OrderFrom` group are undone in the reverse of the order
  they ran in, which is not the order the plan lists them in.
- A step with no `Undo` is skipped and reported, and the rollback still passes.
  Unless it is marked `NoUndo(reason)`, below, the step keeps its outcome: a
  later `Run` skips it if it is an `Effect` that passed and has no `Check`,
  and every later rollback reaches it again. `Describe` shows which steps
  have an `Undo`, before anything runs.
- **A rollback with nothing to reach is refused** with
  `ErrNothingToRollBack`, and nothing is written to the journal: one with no
  attempts, or whose attempts called the `Run` of no step that a rollback
  hasn't undone since, because `Check` found everything done, or a rollback
  has passed and undone it all. A rollback that undid nothing would let `Run`
  start over a journal whose latest attempt passed. A step that ran with no
  `Undo`, and is not marked `NoUndo`, is still reached, so a journal with one
  is rolled back, and the step reported, each time. A rollback that hasn't
  finished is never refused this way: calling `Rollback` again finishes it.
- **Open the journal for a rollback with `OpenExistingJournal`.** It opens
  the journal as `OpenJournal` does, with the same lock and the same checks,
  but creates nothing: with no file at the path, or no directory for it, its
  error matches `ErrNoJournal` and `fs.ErrNotExist`. `OpenJournal` would
  create an empty journal at a mistyped path, and the rollback would then
  report nothing to roll back. Any command that has nothing to do without a
  journal opens it the same way; `run`, which starts one, uses `OpenJournal`.
- With `WithStrictUndo()`, `Rollback` refuses instead, before it undoes
  anything, if a step it would reach has no `Undo`. The error matches
  `ErrNoUndo` and names every such step.
- **Mark a step with nothing of its own to undo** with `NoUndo(reason)`, such
  as an edit to files that an earlier step archived, whose `Undo` restores
  them whole. `WithStrictUndo()` lets it through, and it is skipped and
  reported like any step with no `Undo`, after a message that gives the
  reason. `Describe` shows the reason. Don't give such a step an `Undo` that
  does nothing instead: the journal would record the step as undone, and
  forget it, before the `Undo` that really takes its work back has run.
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
  plan removed is not reached, so it keeps its record. A rollback that
  reaches a marked step is written as journal schema version 4, which
  releases before v0.10.0 refuse. One written by such a release left its
  marked steps done, and reads that way still; to have them done again,
  roll back once more: the rollback reaches only those steps, undoes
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
  then a rollback goes ahead as usual. `State.PointOfNoReturn()` returns the
  step's path, so a status command can say that rolling back is no longer
  possible, as `DescribeState` does. `Run` still resumes the journal.
- The journal keeps what a step was when it ran. A later build that takes the
  marker off, gives the step an `Undo`, or takes the step out of the plan is
  refused all the same, and so is one that marks a step that had already run.
  Nothing clears a point of no return.
- A group's failure handler is undone like any other step, if it ran. A
  recovery handler's reset of its group doesn't take back an irreversible step
  that ran in it.
- What an undone step recorded is forgotten.
- `Rollback` needs the same plan and the same inputs as the run.
- It is an attempt of its own. If an `Undo` fails, `Run` is refused with
  `ErrRollbackUnfinished` until `Rollback` is called again and passes; it
  carries on where it stopped, calling again an `Undo` that was interrupted.
- After a rollback passes, `Run` runs what was undone again.

An `Undo` often needs something its `Run` knew, such as where it put a backup.
Record it before acting, and `Undo` can read it even if `Run` was killed
part-way: see [Passing values between steps](../README.md#passing-values-between-steps).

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

A failure is recorded with its error's message, and with a code and details
if the error has them, for an operator or a tool to act on without parsing
the message. An error with an `ErrorCode() string` method, an `ErrorCoder`,
gives a stable code such as `SSH_AUTH_FAILED`, and one with an
`ErrorDetails() any` method, an `ErrorDetailer`, gives structured details,
such as what was checked and what to try next. They are in the journal's
`error`, and in `ErrorInfo.Code` and `ErrorInfo.Details` on the step's
`ElementState.Error` and `UndoError`, and `DescribeState` shows the code
after the message. `Details` is a `DetailsJSON`, the JSON as a string:
`Decode(&v)` decodes it, and `Raw()` returns it as a `json.RawMessage`.
Each is found as `errors.As` finds an error, through
`fmt.Errorf("…: %w", err)` and `errors.Join`, and looked for on its own, so
a wrapper can add a code to an error that has details. The one closest to
the outside wins. A code is up to 64 ASCII letters, digits and `_-.:/`,
and is left out if it isn't one, or if redaction would change it. The
details are encoded as JSON, up to 4 KiB, and their strings redacted as a
message is; details that can't be encoded, are too large, or hold an input
secret in a key or a number are left out. A method that panics leaves the
failure without what it would have given; the failure itself is always
recorded. Whatever is left out, a `warn` message at the same path, just
before the event that records the failure, says why, such as
`error code dropped: not a valid code (…)`,
`error details dropped: 5120 bytes encoded, over the 4096 limit`,
`error details dropped: would show an input secret` or
`error details dropped: could not be encoded: …`. It never holds the code or
the details, and one about a failed item names the item. A group's and a run's error don't repeat their steps' codes: each
step's own event has them.

`StepFunc` turns a plain function into a step with neither `Check` nor `Undo`,
and `EffectFunc`, `EnsureFunc` and `ObserveFunc` make a plan's step of one:
`EffectFunc(name, run)` is `Effect(name, StepFunc(run))`.
`StepFuncs{Run, Check, Undo}.Step()` builds a step from functions: `Run` is
required, and the step has a `Check` or an `Undo` only if that field is set. A
nil field is the same as a type without the method. `NewPlan` refuses a step
whose `Run` is nil.

`Check` and `Undo` are found on the value you give the plan, so a wrapper
around a step must forward them. `Wrap(inner, run)` builds one that does:
its `Run` is `run`, called with `inner`'s `Run` as `next`, and it has
`inner`'s own `Check` and `Undo`, unwrapped, and no others.
`WrapWith(inner, StepHooks{Run, Check, Undo})` wraps all three: each hook is
called in place of `inner`'s method, with that method as `next`, and decides
whether to call it and what to return. The step has a `Check` if and only if
`inner` has one, and an `Undo` if and only if `inner` has one, whatever hooks
are set: a hook for a method `inner` hasn't got is never called, and adds
nothing, so one `StepHooks` can wrap every step of a plan. A nil hook leaves
`inner`'s method as it is. `Wrap(inner, run)` is `WrapWith(inner,
StepHooks{Run: run})`, except that `NewPlan` refuses a nil `run`. `NewPlan`
refuses a nil `inner`, and a wrapper of either kind around a step it would
refuse. `Describe` shows what each step has.

The `StepContext` is the step's way into the run:

- `Info`, `Warn`, `Progress`, `Stdout` and `Stderr` report what it is doing.
  They are best-effort: a crash can lose the last of them, and output past a
  step's allowance is dropped. Nothing a later attempt or an `Undo` needs
  goes here. Each `Progress` report says when its task was first reported, so
  a viewer that joins late can show how long it has run.
- `Heartbeat(key, interval, fn)` calls `fn`, a call that may be silent for
  minutes, such as applying a configuration or a large schema change, and
  until it returns reports every interval that it is "still running (2m0s)",
  as `Progress` on `key` with no total, so it can be told from a hung one. The
  interval is timed on the run's clock, and zero or less is a minute. It
  returns `fn`'s error unchanged, and reports nothing once it has returned. A
  panic in `fn` goes on up to the step.
- `Now` and `Sleep(ctx, d)` tell the time and wait on the run's clock, for a
  step that polls or waits between tries of its own. `Sleep` returns nil once
  `d` has passed, or the cause of `ctx`'s end if `ctx` ends first, such as
  the step's timeout; a `ctx` that is done by the time `d` has passed wins,
  so a wait as long as the timeout times out. A `d` of zero or less does not
  wait. Waiting with `time.Sleep` or `time.After` instead is on the real
  clock, which a test's clock does not move. There is no `Poll`: a loop
  around `Sleep` says how often to look, for how long, and what to report.
- `Logger` returns a `*slog.Logger` to give a library that logs. Its records
  are the step's messages, written as `Info` and `Warn` write theirs, and as
  best-effort: Debug is dropped, Info is an `info` message, and Warn and
  Error are `warn` messages. An Error does not fail the step, and is not a
  `RecordWarning`. Attributes follow the text as `key=value` pairs, quoted
  as `slog.TextHandler` quotes them, with a group's name and a dot before
  its keys. Each key and value is redacted before it is quoted, so quoting
  cannot hide a secret from the redactor. The record's time is not used:
  the run's clock stamps the message.
- `Record` stores a small value durably, and `Recorded` reads it from a later
  step, a later attempt or an `Undo`, by the path of the step that stored it.
  `Load` reads the step's own: it is `Recorded(sc.Path(), …)`. Both decode the
  value as JSON, and report whether there was one. A path that is not a step
  of the plan, such as a mistyped one or a group's, is an error matching
  `ErrUnknownPath`, never a value not recorded yet. `RecordOnce` stores one
  only if the step has none under that key yet, for a value that must be the
  first one seen, such as what a setting was before the step changed it.
  A `Record[T]` declares a key, its owner and its type once; see
  [Typed recorded values and inputs](#typed-recorded-values-and-inputs).
- `Item` records a result for one target of a step that fans out, such as one
  host, and `PreviousItems` reads them back on a later attempt. It is a record
  and no more: the run doesn't know which targets a step has, a failed item
  doesn't fail the step, and what to do about each target next time is the
  step's to decide. `ItemWith` adds small data of the step's own to a result,
  such as the host it is about, so that a viewer need not parse it out of the
  ID or the message.
- `NewItems` returns a new collector for a step that goes through all its
  targets and fails at the end if any of them did, safe to share between
  goroutines. Each call returns a new one that keeps no errors from any
  other, so call it once and share it.
  `Add(id, err, msg)` records the target as passed with `msg` if `err` is nil,
  and otherwise as failed with the error's text, keeping the error prefixed
  with the ID, so that `errors.Is` and `errors.As` still find it. `Warn` and
  `Skip` record `ItemWarned` and `ItemSkipped`, and don't fail the step; each
  has a `…With` form that adds data, as `ItemWith` does. `Err` joins, in the
  order they were kept, the failures and any error recording a result
  returned, such as one matching `ErrSecretRecorded` or a journal that can't
  be written, for the step to return. The items are records like any other:
  what fails the step is that it returns `Err`. A failed item keeps its
  error, with its code and details, in `ItemState.Error`.
- `NewItems(ids...)` also names the targets the step is about to act on, for
  a step that has nothing to show until they reply, such as one call that
  runs on every node at once. They are recorded at once, in one event, as
  `ItemPending`, so `State.Items`, `Follow` and observers have every target
  before any result: a view can draw "3 of 12 nodes back". `Answered(id)`
  marks a target `ItemAnswered`: it has replied, and its result is still to
  be recorded. It records nothing for a target that already has its result,
  so a reply and its result may race. A result from `Add`, `Warn` or `Skip`
  replaces either. A target that never gets one stays pending or answered in
  the journal, and `Err` returns an error matching `ErrNoResult` that names
  it, so a step that returns `Err` fails if a target never replied; one that
  returns nil passes, as the run does not act on items. A target named again
  goes back to pending, whatever an earlier attempt recorded for it, so a
  retry that reads `PreviousItems` names only the targets it acts on again.
  There, a pending or answered target is one an earlier attempt gave no
  result: it was interrupted, or its step ended without one. `Item` refuses
  `ItemPending` and `ItemAnswered`, which are not results.
- `RecordWarning` records, durably, that something is wrong which does not
  fail the step, and an item can have the status `ItemWarned`. The run takes
  no notice of either. `State.Warnings()` lists those that stand, which is how
  a tool tells a run that passed from one that passed with warnings. A step's
  own warnings stand until its `Run` is called again, by a later try or a
  later attempt. When a rollback undoes
  the step, what its `Run` recorded goes with the work, but what its `Undo`
  recorded, warned items included, is about the undoing, and stands.
- `Inputs` returns what the run was given with `WithInputs`, and
  `InputsOf[T](sc)` returns it as a `T`.
- `Attempt`, `Path` and `Labels` say which attempt this is, and the step's own
  path and labels.
- `Prior(path)` says where a group or step stood when this attempt started,
  for a step that brings the system in line with how far an earlier attempt
  got, such as restoring a setting on the nodes already finished.
- `Custom` sends an event of your own to observers, best-effort like a
  message.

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
what it knows to be secret instead. `Record` and `RecordOnce` return an
error matching `ErrSecretRecorded`, and record nothing, if the key or the
value holds the value of an input `Secret` of four bytes or more, however
JSON escapes it, or if the value holds a
`Secret` itself, which encodes as `null` and would come back empty. `Item` and
`ItemWith` refuse an ID that holds an input secret in the same way. The data
of a custom event, an item and `WithRunData` is masked, string by string,
but an input secret in an object's key or in a number is not a string
masking rewrites: `Custom`, `ItemWith` and `Items.AddWith` refuse such data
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
`Logger`, and as a "LogValue panicked" message by slog's own handlers.

## Classifying errors

A tool often knows what an error means better than the code that returned
it: that a refused connection, a dial that timed out or a broken SSH session
means the node can't be reached. One wrapper, put around every step, can say
so in the journal, as the error's code and details, with no event of the
tool's own and nothing to rebuild from one on a resume. It leaves alone an
error that already has a code, and keeps `errors.Is` and `errors.As` working:

```go
// A Class is what a classifier makes of an error: a stable code, and details
// for an operator.
type Class struct {
	Code    string
	Details any
}

// A Classifier returns the class of an error it recognises, anywhere in the
// error's chain.
type Classifier func(err error) (Class, bool)

// Classifiers are a tool's classifiers, asked in order: the first that
// recognises an error gives its class.
type Classifiers []Classifier

// Classify returns err with the class the first classifier that recognises
// it gives, or err as it is: nil, an error with a code of its own, one that
// no classifier recognises, and one that came once ctx had ended. That last
// is the step's own Timeout, or a cancel, which the journal records as such:
// not something the node did.
func (cs Classifiers) Classify(ctx context.Context, err error) error {
	if err == nil || ctx.Err() != nil || hasCode(err) {
		return err
	}

	for _, c := range cs {
		if class, ok := c(err); ok {
			return &classifiedError{err: err, class: class}
		}
	}

	return err
}

// Step wraps inner so that an error from its Run, Check or Undo is
// classified.
func (cs Classifiers) Step(inner pipeline.Step) pipeline.Step {
	run := func(ctx context.Context, sc *pipeline.StepContext, next pipeline.StepFunc) error {
		return cs.Classify(ctx, next(ctx, sc))
	}

	return pipeline.WrapWith(inner, pipeline.StepHooks{
		Run: run,
		Check: func(ctx context.Context, sc *pipeline.StepContext,
			next func(context.Context, *pipeline.StepContext) (bool, error),
		) (bool, error) {
			done, err := next(ctx, sc)

			return done, cs.Classify(ctx, err)
		},
		Undo: run,
	})
}

// Effect is pipeline.Effect, with the step wrapped. Build every step of a
// plan, failure handlers included, with Effect, Ensure and Observe.
func (cs Classifiers) Effect(name string, step pipeline.Step) pipeline.StepNode {
	return pipeline.Effect(name, cs.Step(step))
}

// Ensure is pipeline.Ensure, with the step wrapped.
func (cs Classifiers) Ensure(name string, step pipeline.Step) pipeline.StepNode {
	return pipeline.Ensure(name, cs.Step(step))
}

// Observe is pipeline.Observe, with the step wrapped.
func (cs Classifiers) Observe(name string, step pipeline.Step) pipeline.StepNode {
	return pipeline.Observe(name, cs.Step(step))
}

// classifiedError is an error with the code and details of its class. It
// unwraps, so errors.Is and errors.As find what it wraps.
type classifiedError struct {
	err   error
	class Class
}

func (e *classifiedError) Error() string     { return e.err.Error() }
func (e *classifiedError) Unwrap() error     { return e.err }
func (e *classifiedError) ErrorCode() string { return e.class.Code }
func (e *classifiedError) ErrorDetails() any { return e.class.Details }

// hasCode reports whether err already has a code: a step's own code is more
// precise than a class.
func hasCode(err error) bool {
	var c pipeline.ErrorCoder

	return errors.As(err, &c) && c.ErrorCode() != ""
}
```

A classifier is a function of the tool's own, and a plan is built with the
wrapper's `Effect`, `Ensure` and `Observe`. A step that fans out classifies
each target's error in its own call to `Items.Add`:

```go
// unreachable classifies a connection that was refused or timed out, and a
// call that ran out of time of its own, as a node that can't be reached.
func unreachable(err error) (Class, bool) {
	hint := "check that the node is up and that its port is open to this host"

	var op *net.OpError
	if errors.As(err, &op) && op.Op == "dial" {
		d := nodeDetails{Hint: hint}
		if op.Addr != nil {
			d.Addr = op.Addr.String()
		}

		return Class{Code: "NODE_UNREACHABLE", Details: d}, true
	}

	if errors.Is(err, context.DeadlineExceeded) {
		return Class{Code: "NODE_UNREACHABLE", Details: nodeDetails{Hint: hint}}, true
	}

	return Class{}, false
}
```

`transport`, not shown, gives invoke's `*invoke.TransportError`, a session
that broke before its command started, the code `TRANSPORT_FAILED`.

```go
// classifiers are the tool's, most precise first.
var classifiers = Classifiers{unreachable, transport}

// restartAll restarts the app on every host, and gives each host that
// failed the class of its error.
func restartAll(cs Classifiers, hosts []string, restart func(context.Context, string) error) pipeline.StepFunc {
	return func(ctx context.Context, sc *pipeline.StepContext) error {
		items := sc.NewItems(hosts...)

		for _, host := range hosts {
			items.Add(host, cs.Classify(ctx, restart(ctx, host)), "restarted")
		}

		return items.Err()
	}
}

// newPlan migrates the database and restarts the app on every host, with
// every step's errors classified.
func newPlan(f *fleet) (*pipeline.Plan, error) {
	return pipeline.NewPlan("deploy",
		classifiers.Effect("migrate", f.migrate()),
		classifiers.Effect("restart", restartAll(classifiers, f.hosts, f.restart)),
	)
}
```

- **The class is recorded as the error's own.** A step's failure, an
  `Undo`'s, a `Check`'s and a failed item's are recorded with the code and
  details in `ErrorInfo.Code` and `ErrorInfo.Details`, with the limits,
  redaction and dropped-code warnings of any `ErrorCoder` and
  `ErrorDetailer`: see [What a step can do](#what-a-step-can-do).
  `DescribeState` shows the code, and `NewSlogObserver` logs it as
  `error_code`. Nothing on a resume or in a viewer needs to know the
  classifiers.
- **An error with a code of its own keeps it.** The step knew more than a
  classifier can. A class is the outermost layer of the error, so were it
  given to such an error, its code would win.
- **A step's own `Timeout`, and a cancel, are left as they are.** The step
  returns `context.DeadlineExceeded` or `context.Canceled` once its context
  has ended, and the journal records that as a timeout or a cancel. A
  classifier that matches `context.DeadlineExceeded`, as `unreachable` does,
  would otherwise call the step's own timeout an unreachable node. A call's
  own deadline, inside a context that has not ended, is classified.
- **Every step has to be built with the wrapper.** A plan's elements can't be
  changed once built, so wrap each step where it is made: with the wrapper's
  `Effect`, `Ensure` and `Observe`, or `Step` around a step given to
  `OnFailure` or `RecoverOnFailure`. `WrapWith` adds no method a step hasn't
  got, so wrapping changes nothing `Describe`, the plan's fingerprint or a
  rollback sees. Gates are not steps, and are not classified.
- **A failed item is classified by the step,** in its call to `Items.Add`:
  only the step has the target's own error. `Items.Err` joins the items'
  errors, each wrapped with its target's ID, so the step's own failure has
  the code of the first failed item that has one, and the wrapper leaves it
  alone.
- **`errors.Is` and `errors.As` still find what the class wraps**, through
  the step's error and the run's, as they do through `Permanent`. A skip
  that a classifier matches is still a skip: the class wraps the one error.

The code is compiled and tested in
[examples/internal/readme/classify](../examples/internal/readme/classify).

## A step left standing

An `Ensure` step runs on every attempt until its group passes, and an
`Effect` step is run until it passes. Some are right to run on every attempt only
until a later step has started, and wrong after: a highstate whose states
name the previous version is right before `finalise` archives that version,
and fails, or does harm, once it has. A resume after a failure past
`finalise` would run it again. `SkipWhen` is for this, but only on `Observe`
steps. A wrapper can do it for an `Ensure` or `Effect` step:

```go
// standing wraps inner so that, once stands says so, it does not run. Its
// Check says why, records the attempt it first stood in, and finds the work
// done, so the step is recorded as done with its earlier work left as it
// is: its Run is not called, and whether an earlier attempt called it stays
// as that attempt left it. Until then, inner runs as it is. An error from
// stands fails the step, which then does nothing.
//
// WrapWith adds no Check, so a step without one is left standing by its Run
// instead, which does the same and returns nil: the step passes, and its
// Run counts as called.
func standing(inner pipeline.Step, stands func(sc *pipeline.StepContext) (why string, ok bool, err error)) pipeline.Step {
	stand := func(sc *pipeline.StepContext, why string) error {
		sc.Info("left standing: " + why)

		_, err := sc.RecordOnce("standing-since", sc.Attempt())

		return err
	}

	return pipeline.WrapWith(inner, pipeline.StepHooks{
		Check: func(ctx context.Context, sc *pipeline.StepContext,
			next func(context.Context, *pipeline.StepContext) (bool, error),
		) (bool, error) {
			why, ok, err := stands(sc)
			if err != nil {
				return false, err
			}

			if !ok {
				return next(ctx, sc)
			}

			return true, stand(sc, why) // Done, so Run is not called.
		},
		Run: func(ctx context.Context, sc *pipeline.StepContext, next pipeline.StepFunc) error {
			why, ok, err := stands(sc)
			if err != nil {
				return err
			}

			if !ok {
				return next(ctx, sc)
			}

			return stand(sc, why)
		},
	})
}

// finaliseBegun leaves a step standing once an earlier attempt has reached
// finalise, which archives the previous version.
func finaliseBegun(sc *pipeline.StepContext) (string, bool, error) {
	if sc.Prior("upgrade/finalise").Status == pipeline.StatusNotReached {
		return "", false, nil
	}

	return "finalise has begun, and the states name the version it archives", true, nil
}

// newPlan applies the node's states, finalises the upgrade and verifies it.
// The highstate runs on every attempt until finalise has begun.
func newPlan(n *node) (*pipeline.Plan, error) {
	return pipeline.NewPlan("upgrade",
		pipeline.Ensure("highstate", standing(n.highstate(), finaliseBegun)),
		pipeline.Effect("finalise", pipeline.StepFunc(n.finalise)),
		pipeline.Observe("verify", pipeline.StepFunc(n.verify)),
	)
}
```

The first attempt applies the states, finalises and fails to verify. The
resume finds `finalise` reached, writes `left standing: finalise has begun,
…` at `upgrade/highstate`, records `standing-since` as 2, and records the
step as `skipped`, with reason `done`, without calling the highstate's
`Check` or its `Run`.

- **`Prior` reads nothing in a forced attempt**, so under `Force` the
  condition above lets the step run. Key it on a value the later step
  records instead, which a forced attempt keeps, and which a rollback that
  undoes the later step forgets with it:

  ```go
  // archivedBefore leaves a step standing once finalise has recorded the
  // version it archived, in any attempt, a forced one included.
  func archivedBefore(sc *pipeline.StepContext) (string, bool, error) {
  	var version string

  	ok, err := sc.Recorded("upgrade/finalise", "archived", &version)
  	if err != nil || !ok {
  		return "", false, err
  	}

  	return "finalise has archived " + version + ", which the states name", true, nil
  }
  ```

  A value is recorded when the step records it, not when it starts, so
  record it before the work it stands for.
- **The step is done, not run.** The wrapper's `Check` finds it done, as a
  `Check` that finds the work already in place does: the step is
  `skipped`, with reason `done`, or `passed`, with reason `recovered`, when
  an earlier attempt called its `Run` and did not finish it. `Done` is set,
  and `Run` is not called, so the attempt writes no `step.running` and
  `RunCalled` stays as the earlier attempts left it. A rollback calls the
  step's `Undo` only if one of them called its `Run`, and an `Irreversible`
  step passes its point of no return only then: a step whose `Check` found
  its work in place, and that later stood, is left alone. The message is
  best-effort, as every message is; `standing-since` is durable, for a
  status command to read with `State.Value`.
- **A step without a `Check` stands in its `Run`.** `WrapWith` adds no
  method the inner step hasn't got, so the `Check` hook is never called for
  it, and the `Run` hook leaves it standing instead: the step is `passed`,
  and its `Run` counts as called. A rollback reaches it and calls its
  `Undo`, and an `Irreversible` step passes its point of no return. That is
  right when an earlier attempt ran it, which is the only way an earlier
  attempt can have finished a step with no `Check`. Where the step might first be reached after the
  later one has started, such as one a change of plan added, give it a
  `Check`. On an `Ensure` step, which is run on every attempt anyway, one
  that always returns false changes nothing but what `Describe` shows; on
  an `Effect` step it must find the work done, as an `Effect` step with a
  `Check` is checked again, not trusted, once an earlier attempt finished
  it. Or have the condition also ask `sc.Prior(sc.Path()).RunCalled`.

What it does not give, against `SkipWhen`:

- **No reason of its own.** The journal records the step as done, with
  reason `done`, not `condition`, as if its `Check` had found the work in
  place, and `DescribeState` shows it so. Only the message and the recorded
  value say it stood.
- **No mark in `Describe`**, which shows no `conditional` against the step,
  and none in the journal's plan, which has no `skipWhen` for it. Nothing
  before the run says the step can stand.
- **The step starts.** It has a `step.started`, and its `Timeout` and
  `Tries` apply to the `Check` that asks the condition, which `SkipWhen`
  asks before the step starts.

Prefer `SkipWhen` wherever it is allowed: on an `Observe` step, and on a
group of nothing but those. There, the journal, `Describe` and
`DescribeState` all say what happened, and the next attempt asks again with
`Done` left as it was. The wrapper is for an `Ensure` or `Effect` step, which
`SkipWhen` refuses because a skipped change would be left undone with
nothing to say so: the wrapper says so, in a message and a recorded value,
and the step is done on the tool's word that its earlier work stands.

The code is compiled and tested in
[examples/internal/readme/standing](../examples/internal/readme/standing).

## Typed recorded values and inputs

A recorded value is read and written by its key, and a value of another step
by that step's path too, in every `Check`, `Run` and `Undo` that uses it, and
in status commands and tests. A `Record[T]` says them once, with the value's
type:

```go
var archive = pipeline.Record[string]{Step: "upgrade/backup", Key: "archive"}
```

- **`Step` is the owner.** Only the step at that path stores the value:
  `Store` and `StoreOnce` from any other step return an error matching
  `ErrNotOwner`, and record nothing. Every step may load it.
- **A `Record` with no `Step` is private** to whichever step uses it: each
  stores and loads its own, at `sc.Path()`. It suits a value only its own step
  reads, such as how far its `Run` got, and a step type that runs at several
  paths.
- **`Load(sc)`** returns the value, whether there was one, and an error. It
  is `Recorded` at `Step`, or `Load` for a private `Record`, so a `Step` the
  plan does not have is an error matching `ErrUnknownPath`. A value that does
  not decode into a `T` is an error too, and comes back as `T`'s zero value.
- **`Store(sc, v)` and `StoreOnce(sc, v)`** are `Record` and `RecordOnce`,
  with the same rules: the value is stored before they return, counts towards
  `MaxRecordBytes`, and is refused if it holds a secret.
- **`FromSkipContext(c)`** reads the value for a `SkipWhen` condition, as
  `Load` does for a step: it is `SkipContext.Recorded` at `Step`, with the
  same errors. A private `Record` is the value of the step the condition is
  for, as earlier attempts left it, since the condition is asked before the
  step starts; read by a group's condition it is an error matching
  `ErrUnknownPath`, as a group records nothing.
- **`FromState(st)`** reads the value from a `State`, such as the one
  `Inspect` returns, for a status command or a test. It needs a `Step`. A
  `Step` that the latest attempt's plan does not have, and where nothing was
  recorded, is an error matching `ErrUnknownPath`; a journal that has not run
  yet has no plan, and reports no value.
- **An empty `Key`** is an error from every method.

Declaring a `Record` checks nothing: it is two strings until a step or a
command uses it.

A private `Record[bool]` makes a latch: a mark a step stores once a part of
its work that must not be done twice is done, so that a later try or
attempt, after a failure further on, goes past that part. A step that
archives a directory before it changes the files in it must archive it only
once: archived again after a failed upgrade, the archive would hold the
half-upgraded files, not the ones its `Undo` is to restore.

```go
var archived = pipeline.Record[bool]{Key: "archived"}

func (u upgrade) Run(ctx context.Context, sc *pipeline.StepContext) error {
	done, _, err := archived.Load(sc)
	if err != nil {
		return err
	}

	if !done {
		if err := u.archive(ctx); err != nil {
			return err
		}

		if err := archived.Store(sc, true); err != nil {
			return err
		}
	}

	return u.install(ctx)
}
```

The mark is stored before `Store` returns, and kept through failed tries and
later attempts. It covers what comes after it, not the part itself: a crash
between the archive and `Store` leaves no mark, and the next try archives
again. So store it straight after that part, before anything that would make
doing the part again wrong. Here nothing has changed the files yet, so
archiving them again is harmless. The step's `Undo` can load the mark too, to
tell whether there is an archive to restore. A rollback that undoes the step
forgets the mark with the step's other values, and so does a recovery step
that resets a group around it, so the step's next `Run` starts over. A forced
attempt keeps it, as it keeps every recorded value.

The inputs have two helpers of the same kind:

- **`InputsOf[T](sc)`** is `sc.Inputs().(T)`, but it also accepts inputs
  given as a `*T`, as `WithInputs(&in)` gives them, and returns the `T` they
  point to. So a step reads them the same way whichever the tool passed. Like
  `Inputs`, it returns the inputs themselves, secrets and all. Ask for a `*T`
  to get the pointer itself.
- **`DecodeInputsOf[T](st)`** is `State.DecodeInputs` into a new `T`: what
  the latest attempt recorded, with every `Secret` empty.

## An order decided during the run

A plan is fixed when it is built, and sometimes the order of part of it is not
known until some of it has run: which node holds a service's master, and so
goes last, can depend on what earlier steps did. `OrderFrom` runs a group's
children in an order that a step records:

```go
pipeline.Effect("order", pipeline.StepFunc(func(_ context.Context, sc *pipeline.StepContext) error {
	// The node that holds the master goes last.
	return sc.Record("dc1", []string{"node2", "node3", "node1"})
})),
pipeline.Group("dc1", node(c, "node1"), node(c, "node2"), node(c, "node3")).
	OrderFrom("upgrade/order", "dc1"),
```

- **The children are the plan's.** The step decides only their order: a list
  of their names, each once. The fingerprint covers them as the plan lists
  them, so list them the same way on every attempt.
- **The order is settled when the group first starts,** and recorded with its
  start. A resume carries on in it, whatever the step has recorded since, and
  `State.Order` returns it.
- **A group back at never started reads it again:** after a recovery step
  resets it, a forced attempt, or a rollback that undoes everything in it.
- **With no order it can use, the group fails without starting.** None of its
  children runs, and its own failure handler has nothing to handle.
- **A rollback goes back the way the group ran,** not the way the plan lists
  it.
- **A settled order is the journal's.** A later build that takes the option
  off the group still carries on in it, until the group is back at never
  started. Meanwhile the group's children may not change, and it may not
  become parallel.
- **The journal is schema version 3** for an attempt whose plan has such a
  group, which v0.5 and earlier refuse to read. Before a tool starts using
  `OrderFrom`, upgrade everything else that reads its journal.

`NewPlan` refuses one that is parallel, or whose step may not have run when
it starts: a step after it, or alongside it in a parallel group.

## A group that finishes before a stop

A stop takes effect between two steps, which can be the wrong place: a node
that has been stopped for its upgrade and not yet started again. Mark such a
sequence as one unit:

```go
pipeline.Group("node1", stop, install, start, verify).DrainOnStop()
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
  the groups around it still run, so a `RecoverOnFailure` step on a group
  around this one puts a failed node back instead of leaving it as it fell.
  The stop waits for them too: each needs a `Timeout`, and is not tried again
  under a stop. A cancel keeps them from starting. The run has failed, and a
  later attempt starts the node again from its first step.
- **Nothing in the group may hold a stop for ever, or end the group early.**
  It is sequential and stops at its first failure, every step in it has a
  `Timeout`, and it has no gate, failure handler or `DrainOnStop` group inside
  it. `NewPlan` reports one that breaks these. A step in it that returns
  `ErrSkipGroup` or `ErrSkipRun` fails.
- **`State.Draining()` lists the groups a stop is waiting for,** so a status
  command can say "stopping after node1" instead of "stopped".
- **A rollback takes no notice of it:** there a stop takes effect between any
  two `Undo`s.

An attempt whose plan has such a group is written as schema version 2. A
program built with a release before the option refuses that journal, where
it would otherwise resume it with a plan that stops in the middle of a node.

## Stopping after an element

`WithStopAfter(path)` stops a run once the step or group at `path` has
finished: a tool's `--stop-after prechecks`, or a test that stops a run at
each element in turn and resumes it each time.

- **The path is in full or from below the root:** `upgrade/dc1/node1` or
  `dc1/node1`. `Run` refuses, with an error that matches `ErrBadStopAfter`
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

`StoppedCleanly(res, err)` is true when the outcome is `stopped` and the
error is `ErrStopped` alone. It is false for a stop whose error also has a
failure in it, such as a parallel sibling that failed while the run stopped;
for a cancel, whose error matches `ErrStopped` too; for a failure; and for a
run that passed. It does not say who made the stop.

`StoppedAfter(res, err)` is `StoppedCleanly` and the stop was the one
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
  `Run` with `Force`, or `Rollback`. The error is `ErrInputsChanged`. If the
  plan's shape differs as well, the shape is asked about first: the error is
  `ErrPlanChanged`, and the function below is not called, until
  `WithPlanChange` accepts the shape.
- **A transition the tool supports is its own to approve**, in a
  `WithInputChange` function. It is given the old and new inputs, the fields
  that differ and the journal's state, and its error comes back from `Run`.
  The attempt's `run.started` then records the new contracts, the name of the
  migration and the fields that changed, before any step starts. The old ones
  stay in the attempt before it.
- **A journal with no contracts is refused in the same way**, until the tool
  approves that one: nothing makes a matching identifier up.
- **It works both ways.** A build from before the tool had contracts brings
  none, and is refused a journal that has them. `WithNewInputs` is the way
  round all of this, so a tool that relies on it never gives that option to a
  resume.
- **The approval does not outrank the journal.** A rollback past an
  irreversible step, a step with no `Undo` and no `NoUndo` under
  `WithStrictUndo` and a changed kind are refused whatever the function says.

The function is asked only when the inputs differ. A check to make on every
attempt is made by the tool, before it calls `Run`, from the journal it holds
open: `Journal.State()` is the journal as it stands, and `OpenJournal`'s lock
keeps every other writer out until the journal is closed. One worth making
under `WithPlanChange`: a step added to a group that had finished makes a
resume enter that group again, where its `Ensure` steps run and its `Check`s
are called. By the time `WithInputChange` is asked, the state it is given
already has the group as unfinished, so only the tool's own look at
`Journal.State()` shows that it had finished.

## A status command

`DescribeState(st)` renders a `State` as text for a status command:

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
  README's table. A rollback is refused there for the point of no return, and
  for a step that ran and that a change of plan removed with its `Undo`. It is
  written from `State.Next()`, below, so the two always agree.

It has no times in it, so the same journal always gives the same text, and a
test can compare it. A state with no attempts gives `nothing has run yet`.

A status or approve command that wants more than the text reads the same
`State`:

- **`AttemptState.InFlight`** lists the steps and gates an attempt started
  and did not finish, in the order it started them, and for a rollback the
  steps whose `Undo` it started and did not finish. It is empty once the
  attempt has an `Outcome`. One that was interrupted keeps what it was in the
  middle of, and later attempts don't change that. It
  is worked out from the `step.started`, `step.finished`, `undo.started` and
  `undo.finished` events, so journals written before it have it too.
- **`State.WaitingGates()`** returns the gates that the latest attempt is
  waiting at for approval, in plan order. An approve command can approve the
  only one without being told which, and list them when a parallel group has
  several. Check `State.Live`: if the runner has gone, they wait for nothing
  until a resume reaches them again.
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
  `PointOfNoReturn` (`ErrIrreversible`), or `removed-with-undo`, with the
  steps in `Removed` (`ErrPlanChanged`). Neither can say what depends on the
  call: a plan of another shape, other inputs, or `WithStrictUndo`. More
  situations and verdicts may come in a minor release, so a `switch` over
  either needs a `default`.
- **`NodeSpec.Element(path)`** finds the element at a path anywhere in a
  spec, its failure handlers' included, with everything beneath it:
  `st.Plan.Element(path)` looks up an element a user named, or one a `State`
  method returned, in the plan the journal keeps. `p.Spec().Element(path)`
  does the same for a `Plan`.

`DescribeSpec(*st.Plan)` draws the plan alone, from the spec the journal
keeps, for a tool that has the journal but not the steps.
`DescribeSpec(p.Spec())` is `Describe(p)`.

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

// Start the run in its own process, then follow what it writes.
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

`NewSlogObserver` writes each event as a record to a `*slog.Logger`, for a
program that already ships its logs somewhere:

```go
logger := slog.New(slog.NewTextHandler(os.Stderr, nil))

_, err := pipeline.Run(ctx, plan, journal,
	pipeline.WithObservers(pipeline.NewSlogObserver(logger, pipeline.SlogOptions{})))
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
  `step.running`, custom events, targets that answered, output and progress;
  Info for the rest, a step's targets named as pending among them. The
  handler's level decides what is written, and nothing is built for a record
  it leaves out.
- **The attributes** are `run`, the attempt, and `path`, then the event's
  fields under their journal names in snake_case, left out when empty as the
  journal leaves them out: `attempt`, `pid`, `host`, `forced` and `rollback`
  on `run.started`, with the attempt it resumes as `resumes_run`,
  `resumes_attempt`, `resumes_rollback`, `resumes_outcome`,
  `resumes_interrupted` and `resumes_in_flight`; `outcome`, `reason`, `skip`
  and `ms` on what finished, and `no_undo`, the reason given, on the
  `undo.finished` of a step marked `NoUndo`; `try` on a retry, on
  `step.running` and on a warning; `key` on a value; `item`, `item_status` and `message` on an item; `item_status` and
  `targets` on `targets`; `key`, `message`, `current`, `total` and `started`
  on progress; `stream` and `continued` on output; `type` and `data` on a
  custom event; `prompt` and `deadline` on `gate.waiting`; `by`, `who`, `uid`
  and `policy` on `gate.released`; `mode`, `by`, `who` and `uid` on
  `stop.requested`; `added` and `removed` on `plan.changed`; `order` on
  `group.started`. An error, a failed item's included, is `error`, its
  message, `error_kind`, `error_stack` for a panic, `error_code` from an
  `ErrorCoder`, `error_permanent` for a `Permanent` error, and
  `error_details`, an `ErrorDetailer`'s details as JSON, cut to `ValueLimit`
  bytes. Details are logged by default: they are recorded redacted, and the
  limit keeps a record small.
- **`SlogOptions`** turns on `Output` and `Progress`, logged at Debug, and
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
  under `key`, so `Recorded` on it finds the value.
- **`Ran(path)`** puts a step at `path` that records nothing, so `Recorded`
  on it reports no value and no error, as for a step that ran without
  recording the key. Use it to test what a step does when an earlier one
  left nothing behind.
- **Any other path** is not in the plan, so `Recorded` on it fails with
  `ErrUnknownPath`, as it would in a real plan.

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
- **`pipelinetest.Golden(t, name, got)`** compares `got` with
  `testdata/<name>.golden`, byte for byte, and fails the test with a line
  diff, `-want +got`, if they differ or the file is missing. The name may
  have slashes, but may not leave `testdata`.

With `PIPELINETEST_UPDATE` set to a true value, `Golden` writes what the test
got instead, making the directories it needs, and leaves a file that already
holds it untouched:

```sh
PIPELINETEST_UPDATE=1 go test ./...
```

It is an environment variable rather than a flag. A flag registered by a
library is defined in every test binary that imports it, and fails one that
defines its own `-update`; `go test ./...` with a flag fails in the packages
that don't define it, and an environment variable reaches them all. `go test`
caches results by the variables a test reads, so a cached pass is not reused
when it changes. A value that is not a boolean fails the test rather than
being taken as no.

Golden files and journals are compared byte for byte. Keep a checkout on
Windows from changing their line ends with a `.gitattributes` beside them:

```text
*.golden -text
*.jsonl -text
```

`DescribeState(Replay(events))` gives the same text for the same journal, and
the plain observer's text has only the durations the journal recorded, so
both make stable goldens. A view that shows the time now, or the time since
an event, needs that time given to it.

## Answering a gate from a terminal

`StdinApprover` asks on standard error and reads standard input.
`LineApprover(r, w)` does the same with any reader and writer, such as a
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
