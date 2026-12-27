# The Journal Format

A journal is a text file of events, one JSON object per line, in the order they
happened. It is the whole record of an operation: `Run` and `Rollback` append
to it, and resume, rollback, `Inspect` and `Follow` read it.

This page is for anything that reads events itself: an `Observer` of your own,
or a viewer in another language reading the file. A Go program that only wants
to know where a run stands doesn't need it: `Inspect` returns a typed `State`.

In Go an event is a `pipeline.Event`, whose fields have the names below with a
capital letter, except `ms`, which is `DurationMs`. An observer receives
exactly what the journal stores. An `Event` holds only the fields its release
knows, though: one decoded from a newer release's line leaves the rest out, so
an observer that writes events out again, such as a `JSONObserver` under
`Follow`, writes them without those fields.

## A line

```json
{"v":1,"seq":14,"ts":"2026-11-15T13:14:01.551714Z","kind":"value","run":"59fa0f1c1fc9f348","path":"migrate/backup","key":"archive","value":"/var/backups/backup-20261115.json"}
```

Every event has these fields:

| Field  | Meaning                                                                       |
| ------ | ----------------------------------------------------------------------------- |
| `v`    | The schema version it was written as: 1 to 4, see [Reading one](#reading-one) |
| `seq`  | Its place in the file: 1 for the first line, and one more for each line after |
| `ts`   | When it was written, in UTC                                                   |
| `kind` | What it records, from the table below                                         |
| `run`  | The attempt that wrote it: every call to `Run` or `Rollback` has its own      |
| `path` | The element it is about, such as `migrate/schema/001-create-users`            |

A field with nothing to say is left out of the line.

The file is UTF-8, and each line ends with `\n`, the last one too: a last line
without one is still being written, or was cut off by a crash. `ts`, and the
other times in an event (`deadline`, `started`), are RFC 3339 in UTC, to the
nanosecond with trailing zeros left out, as `2026-11-15T13:14:01.551714Z`. They
come from the clock, which can step back: order events by `seq`, not by `ts`.
This package numbers lines with no gaps, but a reader should rely only on
each `seq` being greater than the one before, which is all `Replay` checks.

There is no limit on a line's length. Most lines are short, as output is cut
into pieces of at most 16 KiB (`MaxOutputLine`), but a `run.started` carries
the whole plan, inputs of up to 4 MiB (`MaxInputsBytes`) and data of up to 64
KiB (`MaxRunDataBytes`), and a `targets` event names every target of its step.
Read lines with no fixed limit: Go's `bufio.Scanner`, for one, stops at 64 KiB
unless given a larger buffer. This package's own readers have no limit.

## Events

Durable events are synced to disk before the run moves on, and a run stops if
one can't be written. The rest are best-effort: a crash can lose the last few.

| `kind`           | Durable | About        | Its fields                                                                                                                          |
| ---------------- | ------- | ------------ | ----------------------------------------------------------------------------------------------------------------------------------- |
| `run.started`    | yes     | the root     | `attempt`, `plan`, `fingerprint`, `inputs`, `inputsDigest`, `inputsChanged`, `forced`, `rollback`, `resumes`, `pid`, `host`, `data` |
| `run.finished`   | yes     | the root     | `outcome`, `error`, `ms`                                                                                                            |
| `group.started`  | yes     | a group      | `order`                                                                                                                             |
| `group.finished` | yes     | a group      | `outcome`, `reason`, `error`, `ms`                                                                                                  |
| `group.reset`    | yes     | a group      |                                                                                                                                     |
| `step.started`   | yes     | a step, gate |                                                                                                                                     |
| `step.running`   | yes     | a step       | `try`                                                                                                                               |
| `step.finished`  | yes     | a step, gate | `outcome`, `reason`, `skip`, `error`, `ms`                                                                                          |
| `step.retry`     | no      | a step       | `try`, `error`                                                                                                                      |
| `gate.waiting`   | yes     | a gate       | `prompt`, `deadline`                                                                                                                |
| `gate.released`  | yes     | a gate       | `by`, `who`, `uid`, `policy`                                                                                                        |
| `value`          | yes     | a step       | `key`, `value`                                                                                                                      |
| `item`           | yes     | a step       | `item`, `itemStatus`, `message`, `data`, `error`                                                                                    |
| `targets`        | yes     | a step       | `itemStatus`, `targets`                                                                                                             |
| `warning`        | yes     | a step       | `message`, `try`                                                                                                                    |
| `message`        | no      | a step       | `level`, `message`                                                                                                                  |
| `progress`       | no      | a step       | `key`, `message`, `current`, `total`, `started`                                                                                     |
| `output`         | no      | a step       | `stream`, `line`, `continued`                                                                                                       |
| `custom`         | no      | a step       | `type`, `data`                                                                                                                      |
| `stop.requested` | yes     | the root     | `mode`, `by`, `who`, `uid`                                                                                                          |
| `plan.changed`   | yes     | the root     | `added`, `removed`                                                                                                                  |
| `undo.started`   | yes     | a step       |                                                                                                                                     |
| `undo.finished`  | yes     | a step       | `outcome`, `reason`, `noUndo`, `error`, `ms`                                                                                        |

What each one means:

- **`run.started`** opens an attempt. `plan` is the whole tree, so a viewer can
  draw every element before any of them starts. `rollback` marks an attempt
  made by `Rollback`, and `forced` one made with `Force`. `inputs` is what
  `WithInputs` was given, without its secrets. `inputsChanged` lists the
  fields of `inputs` that differ from the attempt before, as JSON pointers,
  when a resume accepted a change. `data` is what `WithRunData` was given:
  JSON of the tool's own about this attempt, for a viewer to use before any
  step has reported. It is each attempt's own, and a later one need not
  repeat it. `resumes` is the attempt before, when that one did not pass: see
  [Resuming](#resuming). A `run.started` may also have `labels`, the run's
  labels: written by releases before v0.10.0, which had `WithRunLabels`;
  ignored.
- **`run.finished`** closes it. An attempt with no `run.finished` is still
  running, or its process died.
- **`group.started`** has an `order` for a group whose node has `orderFrom`:
  the names of its children, in the order they run in. The group settles it
  the first time it starts, and every later start of the group repeats it,
  until the group goes back to never started: by a reset, a forced attempt, or
  a rollback that undoes everything in it. It then settles one afresh. The
  order is the journal's: a start repeats it even if the attempt's `plan` no
  longer has `orderFrom` on the group. A start with no `order` runs the
  children as the plan lists them, as a group with no children always does.
- **`group.reset`** puts everything in a group back to never started, as its
  failure handler starts: written by releases before v0.12.0, for a group
  built with `RecoverOnFailure`, whose node in the plan has `recovers`. A
  reader still applies it.
- **`step.running`** means `Check` found the work not done and `Run` is about to
  be called. A step with a `step.running` may have changed the system, which is
  what a rollback goes by. Each try that calls `Run` writes one, and `try` is
  its number, counting from 1. Releases before v0.11.0 wrote one only for the
  first such try of an attempt, without `try`. A reader that expects one gets
  every element's state right from several: the first says that the step's
  `Run` was called, and the rest say it again. So the change raises no `v`.
- **`step.retry`** is a try that failed and will be tried again. `try` counts
  from 1.
- **`gate.waiting`** and **`gate.released`** bracket a gate's wait. A gate that
  a stop interrupts is never released.
- **`value`** is a `Record`, and **`item`** a result for one target of a step.
  An item's `data` is JSON of the step's own about that result, if it gave
  any. A `failed` item recorded with `Items.Add` has the `error` it failed
  with. The latest `item` for a target replaces the one before, `data`,
  `error` and all.
- **`targets`** names targets of a step that have no result yet: `targets`
  is their IDs, and `itemStatus` is `pending`. A step names the targets it is
  about to act on with `NewItems`, all in one event, so a viewer can draw
  every one before any result comes in. Each target's next `item` replaces what this says of
  it, as the latest `item` replaces the one before, and a `targets` event
  replaces an earlier `item` for a target in turn: a target named again on a
  later attempt is pending again. A target that never gets an `item` stays
  `pending`, in an attempt that has ended too: no result was recorded for it,
  and nothing says its work was done. v0.11 and earlier could also mark a
  target `answered`: it had replied, and its result was still to be recorded.
  It reads as `pending`.
- **`progress`** reports on the task its `key` names. `started` is when the
  step first reported on that task in this attempt, and every report of the
  task repeats it: a viewer that joins late shows how long the task has run
  from the one report it sees.
- **`warning`** is a `RecordWarning`: something a step found wrong that did
  not fail it, kept for whatever decides what a run that passed with warnings
  is worth. An `item` with the status `warned` says the same of one target.
  `try` is the try whose `Check` or `Run` recorded it. One that an `Undo`
  recorded has none, nor has one written before v0.11.0.
- **`message`** is an `Info` or a `Warn`. A warning from the run itself, such as
  an observer being dropped, has no `path`. One at a group's `path` is the run
  saying that the group, a `drainOnStop` one, is finishing before a stop. A
  `warn` just before an event with an `error` says why that error's `code` or
  `details` were left out.
- **`output`** is one line a step wrote. A line too long for one event is split,
  and every piece but the first has `continued`.
- **`custom`** carries a step's own event: `type` names it, and `data` is JSON.
- **`stop.requested`** records who asked a run to stop, and how. One with
  `by` `stop-after` is the run stopping itself after the element at `who`,
  as `WithStopAfter` asked: it follows that element's `step.finished` or
  `group.finished`.
- **`plan.changed`** follows the `run.started` of an attempt made with
  `WithPlanChange` and a plan of a different shape. `added` and `removed` are
  the paths the new plan has and the old one had, in plan order. It is there to
  be shown: the two plans in the `run.started` events say the same.
- **`undo.finished`** is a rollback's result for one step. A step without
  `undo` is `skipped` with `no-undo`. One whose plan node has `noUndo` has a
  `message` with the reason before it, and the reason in its own `noUndo`:
  another step's `undo` takes its work back, so once the rollback passes, it
  goes back to never started, as a step `undone` does. Until then it keeps
  its outcome, as a step with neither always does.

A step that is skipped without being started has a `step.finished` and no
`step.started`: one an earlier attempt finished, one that a step's
`ErrSkipGroup` or `ErrSkipRun` skipped (`group-skipped`, `run-skipped`), or
one its condition skipped. An element that a failure, a stop or a cancel kept
from starting has no event at all, and stays as the attempt before left it.

An element with `skipWhen` in the plan, an `observe` step or a group with
nothing beneath it but `observe` steps, failure handlers aside, asks its
condition each time an attempt reaches it, before it starts. One that the
condition skips has a `step.finished` or `group.finished` that is
`skipped` with `condition`, and no `step.started` or `group.started`. A
`message` at its `path` before the finish says why, if the condition said. A
skipped group has nothing else: what is beneath it keeps what earlier attempts
recorded, as for a group skipped as `settled`. A skip on a condition is not the
element passing, and does not make it done. A condition that panics fails the
element, with a `step.finished` or `group.finished` that is `failed` with an
error of kind `panic`, and again no start. A reader that doesn't know
`condition` reads such a skip as one that leaves the element as it was, which is
what it is, so it raises no `v`.

## Values

| Field        | On                             | Values                                                                                                    |
| ------------ | ------------------------------ | --------------------------------------------------------------------------------------------------------- |
| `outcome`    | `run.finished`                 | `passed`, `failed`, `stopped`, `cancelled`                                                                |
| `outcome`    | `group.finished`               | `passed`, `skipped`, `failed`, `stopped`                                                                  |
| `outcome`    | `step.finished`                | `passed`, `skipped`, `failed`, and `stopped` for a gate a stop interrupted                                |
| `outcome`    | `undo.finished`                | `undone`, `skipped`, `failed`                                                                             |
| `reason`     | a skipped or recovered outcome | `done`, `earlier-attempt`, `recovered`, `settled`, `group-skipped`, `run-skipped`, `no-undo`, `condition` |
| `skip`       | `step.finished`                | `skip-group`, `skip-run`: what the step's `Run` asked for                                                 |
| `itemStatus` | `item`                         | `passed`, `failed`, `skipped`, `warned`                                                                   |
| `itemStatus` | `targets`                      | `pending`, and `answered` from v0.11 and earlier                                                          |
| `level`      | `message`                      | `info`, `warn`                                                                                            |
| `stream`     | `output`                       | `stdout`, `stderr`                                                                                        |
| `mode`       | `stop.requested`               | `graceful`, `cancel`                                                                                      |
| `by`         | `stop.requested`               | `stopper`, `control` for `RequestStop`, `timeout` for a gate's timeout, `stop-after` for `WithStopAfter`  |
| `by`         | `gate.released`                | The approver's name, `control` for `Approve`, `timeout` for a gate's timeout                              |
| `policy`     | `gate.released`                | `continue`, `decline`: the timeout policy applied, when a timeout released it                             |

`who` is whoever asked or approved, as they named themselves, or the full
path of the element for `stop-after`, and `uid` the user that owned a request
made from another process. One made in the run's own process, through its
`Journal`, has no `uid`.

On a `gate.released`, `control` and `timeout` are the run's own words, but
nothing stops an `Approver` from giving one of them as its name. Tell the
releases apart by what else they carry: one by the gate's timeout has a
`policy`, which no other has, and one by `Approve` from another process has a
`uid`. One by `Journal.Approve` has neither, so give no approver of your own
the name `control`. An approver whose name is empty leaves `by` out.

An `error` is an object, never a string:

```json
{"kind":"timeout","message":"context deadline exceeded"}
```

Its `kind` is `error`, `cancelled`, `timeout`, `panic` or `declined`, and a
panic also has its `stack`. A step cut short by a cancel finishes as `failed`
with an error of kind `cancelled`.

An error can also carry what the step's own error said of itself:

```json
{"kind":"error","message":"ssh: handshake failed","code":"SSH_AUTH_FAILED","details":{"checked":["publickey"]},"permanent":true}
```

| Field       | Meaning                                                                                       |
| ----------- | --------------------------------------------------------------------------------------------- |
| `code`      | A stable code for the failure, up to 64 of the characters `A-Z`, `a-z`, `0-9` and `_-.:/`     |
| `details`   | JSON of the error's own about the failure, at most 4 KiB, its strings redacted as a message's |
| `permanent` | The error was marked `Permanent`, so the step was not tried again                             |

Each is left out when the error has none. A `run.finished` and a
`group.finished` have them only from an error of their own, never from a
failed step's: that step's `step.finished` has its own.

## Resuming

The `run.started` of an attempt that follows one that did not pass has
`resumes`: that attempt, and how it ended. A viewer that sees only the new
attempt, such as an observer, or `Follow` from the new attempt on, can say
what it carries on from:

```json
{"run":"5a1ea7f06e2ffe00","attempt":1,"interrupted":true,"inFlight":["deploy/migrate"]}
```

In Go it is a `pipeline.ResumeInfo`.

| Field            | Meaning                                                                                                |
| ---------------- | ------------------------------------------------------------------------------------------------------ |
| `run`, `attempt` | The attempt before                                                                                     |
| `rollback`       | It was a rollback                                                                                      |
| `outcome`        | How it ended: `failed`, `stopped` or `cancelled`. Left out if it was interrupted                       |
| `interrupted`    | It has no `run.finished`: its process died, or could no longer write the journal                       |
| `inFlight`       | If it was interrupted, what it was in the middle of: the paths it started and did not finish, in order |

The paths in `inFlight` are those of steps and gates with a `step.started` and
no `step.finished`, and for a rollback those of steps with an `undo.started`
and no `undo.finished`. An attempt that ended has none.

There is no `resumes` after an attempt that passed, nor on a `forced` attempt,
which starts over. A rollback has it after a run that did not pass, whose work
it undoes, and after a rollback that did not pass, which it finishes.

It says what the events before it say already, so a reader that has them can
pass over it, and an attempt written before it existed reads the same without
it. It raises no `v`.

## Targets with no result

A `targets` event raises no `v` either. A reader that doesn't know the kind
passes over it, and has for each target the latest `item` recorded for it, as
if the step had never named its targets: what it lacks is that a target is
waiting for a result, which nothing about resuming or rolling back depends on.
The run itself does not act on items, so a program built before the kind
existed carries on from such a journal as from one without it. A reader that
knows the kind should still pass over an `itemStatus` it doesn't know.

## The plan

`plan` in `run.started` is a tree of nodes. In Go it is a `pipeline.NodeSpec`.

| Field                   | On           | Meaning                                                            |
| ----------------------- | ------------ | ------------------------------------------------------------------ |
| `name`, `path`          | all          | The element's name, and its path from the root                     |
| `kind`                  | all          | `group`, `effect`, `ensure`, `observe` or `gate`                   |
| `description`, `labels` | all          | As given in the plan                                               |
| `children`              | groups       | The group's elements, in order                                     |
| `parallel`, `limit`     | groups       | Whether children run at once, and how many (0 is no limit)         |
| `failure`               | groups       | `stop`, `cancel` or `continue`: what a failing child does          |
| `onFailure`, `recovers` | groups       | The failure handler's node, and whether it resets the group first  |
| `drainOnStop`           | groups       | Whether a graceful stop lets the group finish once it has started  |
| `orderFrom`             | groups       | Where the group's order comes from: a step's `path` and its `key`  |
| `check`, `undo`         | steps        | Whether the step has a `Check` and an `Undo`                       |
| `irreversible`          | steps        | Whether the step is marked `Irreversible`: no rollback once it ran |
| `noUndo`                | steps        | Why a step marked `NoUndo` has nothing of its own to undo          |
| `skipWhen`              | all          | Whether a `SkipWhen` condition can skip the step or group          |
| `tries`, `backoff`      | steps        | How many tries, and the wait between them, in nanoseconds          |
| `timeout`               | steps, gates | The limit on each try, or on a gate's wait, in nanoseconds         |
| `prompt`, `onTimeout`   | gates        | What the gate asks, and its timeout policy                         |

## Reading one

- **Read it without locking.** A run appends whole lines. A last line with no
  line break is still being written, or was cut off by a crash: leave it.
- **Follow it** by reading on from the last `seq` you saw.
- **Ignore what you don't know.** A newer release may add kinds, fields and
  values without raising `v`, as long as a reader that treats them as below
  still gets every element's state right. A change that such a reader would
  get wrong raises `v`, and a reader should refuse a `v` newer than it knows.
  Pass over an event of a kind you don't know, and a field you don't know. A
  value you don't know is read this way:
  - an `outcome` on a `run.finished`, `group.finished` or `step.finished`:
    the element keeps the status it had, and whether it was done, and a
    rollback that ends so did not pass;
  - a `reason` on a `skipped` outcome: the element is skipped, and keeps
    whether it was done, as for `condition`;
  - an `outcome` on an `undo.finished`: the step keeps what it had;
  - a `policy` on a `gate.released`: the gate is released, and its work done,
    as for `continue`;
  - an `itemStatus` on a `targets` event: pass over the event. On an `item`,
    it is still the target's latest result;
  - a `skip`: the step asked for nothing to be skipped;
  - any other, such as a `level`, `stream`, `mode` or `by`, an error's `kind`,
    or a `kind` or `failure` in `plan`: show it as it is.
- **`v` is 4 on everything v0.12.0 and later write.** Earlier releases wrote
  each attempt as the oldest version that said everything about it, so one
  journal can hold several. They all read by the rules here:
  - version 1 has none of what follows;
  - version 2 marks an attempt whose `plan` has a `drainOnStop` group;
  - version 3 marks one whose `plan` has a group with `orderFrom`, or that
    carries on in an `order` settled earlier, and adds `order` to that
    group's `group.started`;
  - version 4 marked a rollback that reached a step whose node has `noUndo`,
    and adds `noUndo` to that step's `undo.finished`. A rollback written
    before it has no `noUndo` on its events, and leaves such a step done.

  A new version is for what a program that doesn't know it would get wrong,
  such as resuming a group in the plan's own order; that program refuses the
  journal instead.
- **An attempt is the events sharing a `run`,** from its `run.started` to its
  `run.finished`. Later attempts append to the same file.
- **The latest event about a path wins,** with five exceptions:
  - a `group.reset` forgets everything beneath the group, except that an
    `irreversible` step with a `step.running` has run. It forgets the `order`
    of the group and of the groups beneath it too;
  - an `undo.finished` with outcome `undone` takes its step back to never
    started;
  - a rollback that passes makes every gate wait again, and takes each step
    for which it wrote an `undo.finished` with `noUndo` back to never
    started, as an `undone` does. A rollback with no `run.finished`, or one
    that did not pass, leaves them as they were;
  - a `run.started` with `forced` means nothing done before it counts as done,
    and no `order` before it counts as settled;
  - a `run.started` whose `plan` has paths the one before it lacked means the
    groups around each new path are no longer finished. Paths it no longer
    has keep what they had.
- **A step's `warning` events add up,** where the latest `item` or `targets`
  naming a target wins. They stand until a later `step.running` for the
  step. That forgets the step's `warning` events from the attempts before
  its own, and those from its own attempt with a lower `try`: what the tries
  that failed before it recorded. What its own try's `Check` recorded, just
  before it, stands. A `warning` or `step.running` without `try` reads as
  try 0. A journal written before v0.11.0 has one `step.running` an
  attempt, so there all of an attempt's warnings stand, every try's, and a
  reader from before v0.11.0 keeps every try's in a journal written since.
  `item` events are not by try: a target's latest result stands, whichever
  try recorded it. The step's warnings go with its
  values and items: at a `group.reset` around it, an `undo.finished` that
  undoes it, a rollback that passes after its `undo.finished` with `noUndo`,
  or a `run.started` with `forced`. An `undo.finished` that undoes the step
  keeps what its `Undo` recorded, which is about the undoing: the `warning`
  events of its own `run`, and that `run`'s `item` events for the step whose
  target's latest status is `warned`. Those items stand from then as
  warnings of the step's own, after its `warning` events, by target, and not
  as items: a step undone has none. A rollback calls a step's `Undo` once, so
  the events of its `run` at the step's `path` are the `Undo`'s. They stand
  through what the rollback does after: a group it leaves with nothing done
  beneath going back to never started, and the gates and `noUndo` steps it
  takes back once it passes. The step's next `step.running`, a `group.reset`
  around it or a `forced` `run.started` forgets them. A reader
  from before v0.11.0 forgets these with the rest.
- **What a step was when it ran is in the attempt that ran it.** A
  `step.running` for a step that its own attempt's `plan` marks `irreversible`
  is a point of no return, and nothing after it takes that back: not an
  `undo.finished`, a `forced` attempt, or a later `plan` that drops the marker
  or the path. Read the marker from the `run.started` before the
  `step.running`, not from the latest one.

## Requests from other processes

`RequestStop` and `Approve` reach a run through files in a directory beside
its journal, named after it with `.control` added. The run makes the
directory as an attempt starts, open to its own user only, and removes it as
the attempt ends, if it is empty.

A request is one file, named for what it asks and for the attempt it asks it
of: `<run>` is that attempt's `run`.

| Name                  | Asks                                                                                                                        |
| --------------------- | --------------------------------------------------------------------------------------------------------------------------- |
| `stop.<run>`          | For a graceful stop                                                                                                         |
| `cancel.<run>`        | For a cancel                                                                                                                |
| `approve.<run>.<key>` | To release the gate whose path is in the file. `<key>` is the first 16 bytes of the SHA-256 of that path, in lower-case hex |

The file holds a JSON object of at most 4 KiB: `who`, who is asking, and for
an approval `gate`, the gate's path. A requester writes it under a name that
starts with `.`, and renames it into place, so the run never reads half of
one.

The run looks in the directory every 250 ms, or as `WithControlPoll` says,
and takes every file whose name doesn't start with `.`, deleting it. It acts
on those for its own attempt, a cancel first, and drops the rest: those for
another attempt, of a kind it doesn't know, that it can't read, or that
approve a gate that is not waiting. Its answer is in the journal: a
`stop.requested` or `gate.released` with `by` `control`, the file's `who`,
and as `uid` the user that owned the file. A requester learns it was heard
by reading the journal for that event.

The names and what the files hold are the same in every release since
v0.3.0, so `RequestStop` and `Approve` work with a run of another release.
They read the journal to find the attempt in progress, and their answer, so
they must know its schema version: one that meets an attempt of a newer `v`
returns `ErrJournalTooNew`.
