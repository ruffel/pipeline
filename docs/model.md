# The run model

What `Run`, a resumed `Run`, a stop and `Rollback` do to any element of a
plan, in one place. The [reference](./reference.md) has each rule in full,
with its reasons.

An **element** is a group, a step (`Effect`, `Ensure` or `Observe`) or a gate.
Each call to `Run` or `Rollback` is an **attempt**, and decides everything
from what the journal says earlier attempts did.

## One element in one attempt

```mermaid
stateDiagram-v2
    direction LR
    state "not reached" as NR
    state "running (Run called)" as RU
    state "waiting (gate)" as WA
    [*] --> NR
    NR --> skipped: decided without starting
    NR --> failed: could not start
    NR --> started: reached
    started --> skipped: step, Check says done
    started --> RU: step, Check absent or says not done
    started --> WA: gate
    started --> passed: group, no child failed
    started --> failed: group, a child failed
    started --> stopped: group, a stop held a child back, none failed (the root: any failed)
    RU --> passed: Run returns nil, ErrSkipGroup or ErrSkipRun
    RU --> started: a try failed (error, panic or timeout), tries left
    RU --> failed: last try failed, a Permanent error, or a cancel
    WA --> passed: an approver, Approve or TimeoutContinue
    WA --> failed: TimeoutDecline, cancel, no approver left
    WA --> stopped: stop, or TimeoutStop
    passed --> NR: Rollback, Undo passed, or NoUndo and the rollback passed
    failed --> NR: Rollback, Undo passed, or NoUndo and the rollback passed
```

- **Every arrow into `started`, `running`, `waiting` or a final state is a
  durable journal event**, written before the run goes on, except a retry's:
  the return to `started` for another try is recorded only by `step.retry`,
  which is best-effort and can be lost in a crash. `running` is written by
  each try that calls `Run`, with the try's number. A crash leaves the element where it stood: `started` with no
  finish is *interrupted*.
- **Skipped without starting**, by reason: `settled` and `earlier-attempt`
  (the resume table), `condition` (`SkipWhen`), `group-skipped` and
  `run-skipped` (an earlier step returned `ErrSkipGroup` or `ErrSkipRun`).
- **Failed without starting:** a `SkipWhen` condition that panicked, an
  `OrderFrom` group whose step recorded no usable order, and a step with a
  skip on record in a group that a later build made `DrainOnStop`.
- **An element that a failure, a stop or a cancel kept from starting gets no
  event.** It stays as the attempt before left it.
- **A try** is `Check`, then `Run` if the work isn't done. `Check` finding done
  the work of a `Run` that failed or was interrupted is `passed`, as `recovered`.
  A step's warnings stand until its `Run` is called again: what a try that
  failed recorded goes once the next try calls `Run`, and what the try whose
  `Check` found the work done recorded stands.
- **Done** is what a resume goes by: the element passed, was skipped as `done`,
  `earlier-attempt` or `settled`, or is a gate that was released. A later
  failure clears it. Any other skip leaves it as it was.
- **Only a group or a gate ends `stopped`.** A stop lets a running step finish.

## What a new attempt does

`Run` refuses a journal whose latest attempt is a run that passed
(`ErrAlreadyComplete`, unless `Force` is given) or a rollback that didn't
(`ErrRollbackUnfinished`), a plan of another shape (`ErrPlanChanged`) and
other inputs (`ErrInputsChanged`). Otherwise it goes through the plan, and the
first row that matches an element decides it:

| Element                              | The journal says                        | The attempt                                                     |
| ------------------------------------ | --------------------------------------- | --------------------------------------------------------------- |
| `Observe` step or group with `SkipWhen` | anything                             | Asks the condition. True: `skipped`, `condition`, Done unchanged |
| Group                                | Done, with more than `Observe` beneath (handlers aside) | `skipped`, `settled`: nothing beneath it runs, not even `Check` |
| Group                                | anything else                           | Starts, and decides each child                                  |
| `Effect`                             | Done, and has no `Check`, or `ResumeTrust` is given | `skipped`, `earlier-attempt`                                    |
| `Effect`                             | anything else                           | `Check` if it has one, then `Run` if not done                   |
| `Ensure`, `Observe`                  | anything                                | `Check` if it has one, then `Run`: on every attempt             |
| Gate                                 | released, and not declined              | `skipped`, `earlier-attempt`                                    |
| Gate                                 | anything else                           | Waits again, its timeout started afresh                         |
| Failure handler                      | anything                                | Runs only if its group fails in this attempt, then as never run |

The exceptions:

1. **A group with nothing but `Observe` steps beneath it never settles**, so it
   runs on every attempt. So does an empty group. Failure handlers do not
   count, and the same rule says which groups may have `SkipWhen`.
2. **A skip is replayed.** A step skipped as done gives its `ErrSkipGroup` or
   `ErrSkipRun` again, and a settled group gives again an `ErrSkipRun` from
   inside it.
3. **A group stops being settled** when something in it fails, a rollback
   undoes something in it, a recovery handler resets a group around it, or
   `WithPlanChange(MatchByPath)` adds an element to it.
4. **`Force`** decides everything as never started. Recorded values stay
   readable, and what ran stays for a rollback to undo.
5. **An `OrderFrom` group** keeps the order it first started in, until it goes
   back to never started.
6. **Tries are per attempt.** `Permanent` ends this attempt's tries only.

An attempt after one that did not pass says which on its `run.started`, in
`Event.Resumes`. That is for viewers: nothing is decided from it.

## What a rollback does

`Rollback` is an attempt too. It takes every `Effect` and `Ensure` step,
failure handlers included, whose `Run` an attempt called and nothing has taken
back since, in reverse plan order (for an `OrderFrom` group, the reverse of the
order they ran in), one at a time. `Timeout` bounds an `Undo`; `Tries` do not
apply. It refuses before it writes anything: with `ErrIrreversible`, with
`ErrNoUndo` under `WithStrictUndo`, with `ErrPlanChanged` if a step that ran
was removed with its `Undo`, and with `ErrNothingToRollBack`.

| The step                              | The rollback                                            | Once the rollback has passed                         |
| ------------------------------------- | ------------------------------------------------------- | ---------------------------------------------------- |
| Has an `Undo`                         | Calls it: `undone`                                      | Never started; its values, items and warnings forgotten, but for the warnings and warned items its `Undo` recorded |
| `NoUndo(reason)`                      | Records `skipped`, `no-undo`, with the reason; `WithStrictUndo` allows it | The same: never started                  |
| Has no `Undo`, and no `NoUndo`        | Records `skipped`, `no-undo`; `WithStrictUndo` refuses  | As it was: done if it had passed, and reached by every later rollback |
| `Irreversible()`, and its `Run` called | The whole rollback is refused                          | —                                                    |
| `Run` never called (`Check` found it done) | Left alone                                         | As it was                                            |
| `Observe`                             | Left alone                                              | As it was, or never started with its group           |
| Gate                                  | Left alone                                              | Every gate waits again                               |
| Was in a group that a recovery handler reset | Left alone: the handler is undone in its place; an irreversible one still refuses | Never started, as the reset left it |

- **A step left done is skipped by the next `Run`** if it is an `Effect` with
  no `Check`. A step whose work another step's `Undo` takes back is marked
  `NoUndo(reason)`, so that it is not left done.
- **A `NoUndo` step is left as it was until the rollback passes**, since the
  `Undo` that takes its work back may be still to run, and may fail. One that
  a change of plan removed is not reached, and keeps its record.
- **A group around an undone step is no longer settled.** It is `started`
  while work beneath it still stands, and never started once none does.
- **An `Undo` that fails ends the rollback as failed.** The step keeps its
  status, with an `UndoError`; `Run` is refused until a `Rollback` passes, and
  the next one carries on without undoing anything twice.

## What a group does when a child fails, or a stop comes

| The group                | A child fails                                               | A stop comes                                              | On resume                           |
| ------------------------ | ----------------------------------------------------------- | --------------------------------------------------------- | ----------------------------------- |
| As built                 | Starts no more children, and fails                          | Starts no more children; `stopped` if none failed         | Settled if it passed, else entered  |
| `Parallel(n)`            | Running children finish; the rest don't start               | The same                                                  | The same                            |
| `Parallel(n).CancelOnError()` | Running children are cancelled too, and fail           | —                                                         | —                                   |
| `ContinueOnError()`      | Every child still runs; the group fails at the end          | Starts no more children                                   | —                                   |
| `OnFailure(step)`        | The step runs once the children have ended; the group still fails | The step does not run, even if a child failed      | Carries on from where it failed     |
| `RecoverOnFailure(step)` | Everything in it is reset to never started, then the step runs | The same as `OnFailure`                                   | Runs from its first step            |
| `DrainOnStop()`          | Fails at once                                               | Once started, runs to its end; then the stop takes effect | As any group                        |

- **`CancelOnError` only changes a `Parallel` group**, so `NewPlan` refuses it
  on a sequential one, where nothing else is running when a child fails. The
  cancel is the group's failure, not the run's. `NewPlan` refuses it with
  `ContinueOnError` too: a group has one failure policy.
- **A reset forgets** what the group's steps recorded and that they ran, so a
  rollback leaves them to the handler. The reset is recorded as the handler
  starts, whatever becomes of it.
- **`DrainOnStop` is for work that a graceful stop must not leave half
  done**, such as one node of a rolling upgrade: take the node out of
  rotation, stop its services, upgrade it, start it, and put it back. A stop
  asked for in the middle finishes that node, so none is left drained with its
  services down. Its rules below follow from that promise: every step needs a
  `Timeout`, so the stop can't wait forever, and nothing in it may wait at a
  gate, skip, or be handled by a handler of its own.
- **Under a stop a `DrainOnStop` group is finished, not worked at:** a step
  that fails is not tried again. If the group fails then, the handlers of the
  groups around it run all the same, since the stop waited for the group to
  end and a failure there is handled as it would have been. The run has then
  failed, not stopped, unless the stop goes on to keep something else from
  starting.
- **`ErrSkipGroup` and `ErrSkipRun`** pass the step, and record what has not
  started in its group, or in the run, as `skipped`. In a `DrainOnStop` group
  they fail the step.

## Stops and cancels

There are two requests, however they are made:

|                              | Stop                                                                 | Cancel                                                   |
| ---------------------------- | -------------------------------------------------------------------- | -------------------------------------------------------- |
| Made by                      | `Stopper.Stop`, `RequestStop`, `WithStopAfter`, a gate's `TimeoutStop`, a first signal | The context, `Stopper.Cancel`, `RequestStop`, a second signal |
| A running step               | Finishes                                                             | Has its context cancelled, and has failed                |
| A step waiting to be tried   | Fails with its last error                                            | Fails                                                    |
| A gate waiting               | `stopped`, not released                                              | Fails                                                    |
| Anything not started         | Does not start, but for the rest of a `DrainOnStop` group            | Does not start                                           |
| A failure handler            | Does not run, but for a failed `DrainOnStop` group                   | Does not run                                             |
| In a rollback                | The next `Undo` does not start                                       | The running `Undo` is cancelled                          |
| The outcome, if it held anything back | `stopped`                                                   | `cancelled`                                              |

A cancel outranks a stop. One that comes after the work has ended changes
nothing: the run passed or failed. Both errors match `ErrStopped`, joined with
any failures, and the next `Run` resumes. The sources differ in what they
record and where they work: all but the context write a `stop.requested` with
who asked; `RequestStop` needs a file journal; `WithStopAfter` is made by the
run itself as its element finishes passed or skipped, and is refused for the
root, a gate, a failure handler and a rollback. A third signal ends the
process, which is a crash.

Only the first stop counts, and a cancel outranks it. The one that counts is
the attempt's `Stop` in the journal, and the `Result`'s `Stop` when `Run` or
`Rollback` returns: its `By` is `stopper`, `control`, `timeout` or
`stop-after`. It is nil when nothing asked, as for a cancel of the context,
and it is set for a request that came too late to change anything too, so it
is the outcome that says whether the request held anything back.

## Gates

A gate is a step with no code: it starts, waits, and ends as the diagram
shows. Released, it is Done, and later attempts skip it; declined, stopped,
cancelled or interrupted, it waits again. `Force` and a rollback that passed
make every gate wait again. Because a gate can settle its group, it may not be
under a `SkipWhen` group. Because it can wait for ever, it may not be in a
`DrainOnStop` group, and where nothing but its approvers could release it, on
a `MemoryJournal` with no `Timeout`, `Run` refuses one that has none and the
gate fails when the last of them withdraws (`ErrGateUnreleasable`).

## What may combine

`NewPlan` refuses ✗, needs ●, and ! works with the special case below. The
rest combine freely.

|                    | `OrderFrom` | `CancelOnError` | `ContinueOnError` | `OnFailure` | `RecoverOnFailure` | `DrainOnStop` | `SkipWhen` |
| ------------------ | :---------: | :-------------: | :---------------: | :---------: | :----------------: | :-----------: | :--------: |
| `Parallel`         | ✗           | ●               |                   |             |                    | ✗             |            |
| `OrderFrom`        |             |                 |                   | !           | !                  |               |            |
| `CancelOnError`    |             |                 | ✗                 |             |                    | ✗             |            |
| `ContinueOnError`  |             |                 |                   |             |                    | ✗             |            |
| `OnFailure`        |             |                 |                   |             | ✗                  | ✗ !           |            |
| `RecoverOnFailure` |             |                 |                   |             |                    | ✗ !           |            |
| `DrainOnStop`      |             |                 |                   |             |                    |               | ✗          |

- **`CancelOnError` needs `Parallel`**, before or after it in the chain of
  calls, and excludes `ContinueOnError`: a group has one failure policy.
- **`OrderFrom` with a handler:** a group with no usable order fails without
  starting, and its own handler does not run. A reset forgets the order.
- **A handler and `DrainOnStop`:** refused on the group and inside it. On a
  group around it, the handler needs a `Timeout`, and runs under a stop.
- **A `DrainOnStop` group, and every group in it,** is sequential and stops at
  its first failure. Every step in it needs a `Timeout`. It holds no gate, no
  handler, no `SkipWhen` and no other `DrainOnStop` group.
- **`SkipWhen`** is for an `Observe` step, or a group with nothing beneath it
  but those: one that never settles. A failure handler, on the group or
  beneath it, does not count; a skipped group cannot fail, so it does not run.
- **The root** may not have `OrderFrom`, `DrainOnStop` or `SkipWhen`.
- **A step:** `Observe` may have no `Check`, `Undo`, `Irreversible` or
  `NoUndo`. `Irreversible`, `NoUndo` and an `Undo` exclude each other, and
  `NoUndo` needs a reason. A handler is an `Effect` step.
