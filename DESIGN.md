# Pipeline Design Decisions

## Why it exists

Go has a gap between a shell script and a workflow engine. Scripts and
`errgroup` keep no record, can't resume after a failure, and can't roll back.
Temporal and its kin are durable, but need a server or a database and a
deterministic-replay programming model. Ansible and Salt can't be embedded in a
Go program or unit tested there.

pipeline fills that gap for tools that operators run against real systems:
plan it, run it, kill it, resume it, roll it back, and watch it from anywhere,
all from one journal file, with no server.

It deliberately does not do:

- **Deterministic replay of code.** Steps are idempotent units, and the journal
  records outcomes, not instructions.
- **Distributed workers.** Remote work is the step's job (ssh, salt, an API).
  The journal lives on one host's disk, so a run is resumed where its journal
  is. To resume it elsewhere, copy the journal there while no runner is live.
- **Databases.** A journal is a file or memory.
- **Changing the plan mid-run, or loops.**
- **Launching processes, serving HTTP, or authentication.** The name on a stop
  or an approval is whatever the requester says it is.
- **A file journal on Windows.** The package builds there, and `OpenJournal`
  returns an error.

## The Plan Is Data

**Decision:** A plan is built once, validated by `NewPlan`, and does not change
during a run. Anything dynamic is worked out before building it.

The whole plan is known and printable (`Describe`) before anything changes, and
viewers in other processes can render it from the journal. A plan whose shape
depends on something only running code can discover is built after a read-only
discovery phase, whose result is an input (`WithInputs`), so a resume builds the
same plan even if the system has changed since.

## Identity Is the Path

**Decision:** An element's identity is the path of names from the root, such as
`upgrade/node1/packages`. Renaming a step changes its identity.

Names are unique among siblings and limited to letters, digits, `.`, `_` and
`-`, because paths are used in file names and command arguments.

## A Changed Plan Is Refused

**Decision:** `Run` refuses a journal whose attempts used a plan of a different
shape (`ErrPlanChanged`). The shape is the plan's fingerprint: its ordered paths
and each element's kind.

`WithPlanChange()` is the way past it for a fixed build resuming what
a broken one left. The path is an element's identity, so its record carries
over by path, and nothing else is guessed: a changed kind is refused, a moved
step is one removed and one added, and a rollback is refused once a removed
step that ran took its `Undo` with it. Replay works the change out from the
plans of consecutive attempts, so the journal needs no new version and a crash
cannot lose it.

Descriptions, labels, parallel limits, timeouts, retries and gate options are
not part of the fingerprint, so a rebuilt tool that changed only those can
resume. Inputs are compared separately (`ErrInputsChanged`).

## The Journal Is the Source of Truth

**Decision:** Every lifecycle record (a run, group or step starting or
finishing, a recorded value, an item, a gate waiting or released, an undo, a
stop request) is written and synced before any observer is told. If a write
fails, the run stops.

Progress, messages, output, custom events and retries go into the same file
without a sync, so a crash can lose the last of them, never a lifecycle record.
One file means one sequence and one thing to follow. Output is bounded where it
is written (`MaxOutputLine`, `MaxStepOutput`), so the journal stays quick to
replay.

Resume, rollback, `Inspect` and every viewer read the journal through the same
replay, so they can't disagree about where a run stands.

There is no rotation or compaction: a consumer starts a new journal for a new
operation.

## Events Are Decoded Records

**Decision:** An event is a decoded journal record, and errors in it are data:
a kind, a message and, for a panic, a stack.

An observer in the runner gets exactly what a viewer replaying the journal with
`Follow` gets, so it behaves the same in both places. Custom events carry their
data as JSON for the same reason. They are best-effort records, so nothing that
resume or rollback needs may live only in one.

## Three Kinds of Step

**Decision:** Each step is an `Effect`, an `Ensure` or an `Observe`, chosen when
the plan is built.

- **Effect** changes the system once. Once it has passed, a resumed run checks
  it with its `Check`, or skips it if it has none.
- **Ensure** sets something that can drift between attempts (a service disabled,
  a maintenance mode), so its own passed outcome is never trusted: it is applied
  again whenever its group is entered.
- **Observe** only reads the system, so its result goes stale. It runs whenever
  its group is entered, fails a resumed run exactly as it fails a first run, and
  may not have a `Check` or an `Undo`.

A check that is true only before the work starts, such as that every node of a
cluster is healthy, is the exception to running again: once an attempt has
taken a node down and failed, the check fails every resume, before the resume
reaches the work that would bring the node back. `SkipWhen` gives an `Observe`
step, or a group of nothing but those, a condition that skips it, asked on each
attempt from what earlier attempts recorded. It is for those kinds alone: a
condition on a step that changes the system would leave the change undone with
nothing to say so, where a skipped check only leaves a question unasked. The
skip is not a pass, so the element is not done, and the condition is code, not
part of the plan's shape: a fixed build can add one to a journal that its checks
have stuck.

A group is entered unless it is settled (below). The kinds differ in what a
passed outcome is worth. With a `Check`, an `Effect` and an `Ensure` step resume
alike: `Check`, then `Run` if the work isn't done.

## Check Always Runs Before Run

**Decision:** A step's `Check`, when it has one, runs before every `Run`: on a
first attempt, on a resume, and on every retry.

One rule covers every case. A `Run` that failed after doing its work passes on
the next try, and a step interrupted by a crash passes as recovered when its
`Check` finds the work done.

It does not run after a `Run` that returned nil: that step has passed. A step
that must be verified once its work is done does so itself.

## Run and Undo Must Be Idempotent

**Decision:** `Run` may be called again on a system it has already partly
changed, and `Undo` must cope with a `Run` that stopped part-way.

A process can die after `Run` changed the system and before the journal said so.
`pipelinetest.CheckIdempotent` checks a step against this by crashing it after
every event it writes.

## Record Is Durable When It Returns

**Decision:** `Record.Store` syncs its value before it returns.

That gives steps the idiom that removes most crash hazards: record the intent or
the previous state before a change, and the result after it. `Undo` of an
interrupted step depends on reading what its `Run` recorded.

## A Settled Group Is Skipped Whole

**Decision:** On resume, a group that finished and passed in an earlier attempt
is settled, and is skipped as a unit: none of its steps run, nor their `Check`s.
That includes its `Ensure` and `Observe` steps.

Deciding step by step would re-run steps that a later step in the same group
reversed. A group with only `Observe` steps beneath it, failure handlers
aside, or with nothing at all, never settles. Steps can read where an earlier
attempt got to with `StepContext.Prior`, but the plan's shape cannot depend
on it: reconciling with a finished group is a step at the level still in
progress, not a reason to re-enter the group.

## Failures Let Running Siblings Finish

**Decision:** When a child fails, its group starts nothing new and lets running
children finish. Cancelling them is opt-in (`CancelOnError`).

This is the same rule as a graceful stop, applied to one group. A step cancelled
part-way leaves the system in a state its `Check` has to untangle, so the
default avoids it.

A parallel limit applies to a group's direct children: a child that is itself a
group takes one slot.

## A Failure Handler Leaves the Record Alone

**Decision:** An `OnFailure` step runs when its group fails, and the group's
record stays as it is. A handler that fails is not run again on resume.

The journal must not forget work a handler left in place. Up to v0.11 there
was a second kind of handler, `RecoverOnFailure`, which put a group back to
never started as it began. No tool used it, and it was one more set of rules
to learn, so v0.12 removed it. A journal that holds such a reset still
replays.

## Rollback Is Derived From the Journal

**Decision:** `Rollback` calls `Undo` on every `Effect` and `Ensure` step whose
`Run` was called, including steps that failed or were interrupted, in reverse
plan order.

Nobody writes the reverse plan by hand. A step whose `Run` was never called (its
`Check` found the work done) is not undone, because it changed nothing. Plan
order is a valid dependency order by construction, and it stays well-defined
across attempts and in parallel groups, where "when it started" is not. A
rollback is an attempt of its own, and running it again after a failure carries
on without undoing anything twice.

A rollback that would reach no step is refused, before anything is recorded,
with `ErrNothingToRollBack`. Recorded, it would pass having done nothing, and a
passed rollback is what lets `Run` start over: on a journal whose run found
everything already done, it would turn "already complete" into "run again"
without a word. An unfinished rollback is never refused this way, or the
journal could be left with `Run` waiting on a rollback that refuses to finish.

The readers tell a journal file that is not there (`ErrNoJournal`, which also
matches `fs.ErrNotExist`) from one with no attempts, because a status command
must not report a mistyped path as an operation that has not started.

A step marked `Irreversible` is a point of no return: once its `Run` has been
called, `Rollback` refuses. A rollback that undid the steps around it and then
passed would tell the operator the system was back where it started when it was
not. The refusal is made before the attempt is recorded, so the journal never
holds a rollback that could not finish, and `Run` still resumes it. The marker is a setting, not part of the plan's
shape: marking a step in a later build does not change the fingerprint.

So the latest plan can't be what says whether a step was irreversible: a later
build of the same shape could drop the marker, give the step an `Undo`, and
nothing would notice. Replay settles it when it reads a `step.running`, from
the plan in that attempt's `run.started`, and nothing forgets it afterwards.
Every `run.started` already carried its plan, so this needed no new field and
no new schema version, and journals written before it are read the same way.
A step the latest plan marks, that ran before it was marked, still counts.

A rollback that would leave a step's work in place without the plan saying so
is refused (`ErrNoUndo`). Up to v0.11 it passed the step by, and that was an
option's to change; but a rollback that returned no error, with a step still
recorded as done, told the operator and the next run different things. Some
steps have no work of their own to take back: an edit inside a directory that
an earlier step archived, and whose `Undo` restores whole. An `Undo` that does
nothing would get them past the check, but the journal would then record them
as undone, and forget them, before the archive's `Undo` had run, so a rollback
that failed in between would leave a journal that says the edits are gone when
they are not. `NoUndo(reason)` says it instead: the step is skipped and
reported, with the reason, and the rollback goes on. Unlike the irreversible
marker, it is read from the latest plan, as the `Undo` it stands in for is; for
a step that plan no longer has, from the last plan that had it. Older programs
ignore the field, and the worst they do with it is refuse a strict rollback, so
it needed no new schema version. The reason is a setting, so it is not part of
the fingerprint.

At first a marked step kept its outcome after the rollback, as any step with
no `Undo` did. That was wrong for the very case the marker is for: the
archive's `Undo` had put the files back, the journal still said the edit was
done, and the next run skipped it. Since v0.10.0 the step goes back to never
started, as an undone step does, but only once the rollback passes: that is
when every `Undo` in it has passed, the archive's included, and it is the
moment gates already wait again. Clearing the step at its own `undo.finished`
would bring back the problem the marker exists to avoid, as the step is
reached before the step whose `Undo` covers it.

Replay must know that the step was marked, and it reads that from the event,
which carries the reason as `noUndo`, not from the plan. Reading the plan
would change what journals written before v0.10.0 mean: a status tool on the
older release and a runner on the newer would disagree about the same lines,
and the newer would redo work the journal says is done. Such a journal reads
as it was written, and rolling it back once more brings the marked steps back.
A program that doesn't know the field would leave the step done, so a
rollback with a marked step to reach is written as schema version 4, which
those programs refuse; no other attempt needs it.

## Gates Wait Through the Journal

**Decision:** A gate records that it is waiting, with its deadline, and what
released it. Its timeout restarts after a crash or a stop.

A run never goes on by itself sooner than its timeout after it starts waiting.
`Approve` releases a gate from any process, so nothing has to wait on a
terminal.

A gate that nothing could release is refused before the run starts, not left
to wait until someone stops it: on a memory journal, which `Approve` can't
reach, a gate needs an approver or a timeout (`ErrGateUnreleasable`).

For the same reason, a gate fails at the moment its last approver withdraws,
if it is on a memory journal and has no timeout: it would otherwise wait,
unreleasable, for a stop that an unattended run may never get. It is
recorded failed and not released, so a later attempt waits at it again, as it
does at a declined gate. On a file journal it keeps waiting, because `Approve` from another
process can still release it, and an operator who has lost the terminal may
mean to. With a timeout it keeps waiting too: the wait already has an end, and
its policy, not the approvers' absence, says what happens then.

## A Stop Can Be Made to Wait for a Group

**Decision:** A graceful stop takes effect between two steps, except inside a
group marked `DrainOnStop` that has already started: that group runs to its end
first, and if it ends in failure, that failure is handled first too. Nothing
else about the group changes.

A stop is for leaving the system somewhere safe, and between two steps is not
always that: a node stopped for its upgrade and not yet started again. Making
every group finish would be wrong the other way, since a group can be long,
parallel, or waiting at a gate. So it is asked for, group by group, and
`NewPlan` refuses one that could hold a stop for ever (a step with no timeout,
a gate) or whose end would not mean what it says (a parallel or
continue-on-error group, a failure handler, a step that skips the rest).

Only the stop is put off. A failure, a timeout, a cancel and a journal that
can't be written all end the group where they find it, and the run is then
failed or cancelled, never reported as stopped at a safe place. A step that
fails under a pending stop is not tried again: a retry would be doing more work
to finish, not finishing. It is the failure that ends the group then, whether
or not the step had tries left, so the run has failed. A stop that arrives
while a step is already waiting to be tried again ends that wait, and the run
has failed in the same way. Elsewhere such a run is stopped, because the stop
kept a try from happening. Here no try was owed once the stop was pending, and
an outcome that depended on the moment the stop arrived would tell whoever
reads it nothing they could act on. The group is entered at the same check
that keeps any element from starting after a stop, so a stop and a group's
start are ordered there, and nowhere else.

A group that fails under a pending stop is still handled: the failure handlers
of the groups around it run, as they would have with no stop. Everywhere else
a stop keeps a handler from starting, and here that rule would undo the
option's purpose. The stop was put off so that the unit would not be left half
done, and a unit that failed and was then denied its handler is left exactly
that way, by the stop. So the handling of the failure is part of what the stop
waits for. That is why those handlers need a timeout, and why one is tried
once, like a step of the group. A failure outside the group has no such claim
on the stop, and a cancel waits for nothing.

Nothing new is recorded. The journal already has the stop request and each
group's start and finish, so `State.Draining` reads "a stop is pending and
this group has started" from them, and a resume treats the group like any
other. The one new thing is for older programs: a build that predates the
option has a plan without it, and would resume the journal and stop
half-way through a node. An attempt whose plan has such a group is therefore
written as schema version 2, which those builds refuse. Other attempts stay
at version 1, so journals that don't use the option stay readable by them.

## A Group's Order Can Be Decided During the Run

**Decision:** A group made with `OrderFrom` runs its children in an order that
a step recorded. The children are the plan's. The order is settled when the
group first starts, on the event that records the start, and stands until the
group goes back to never started.

The plan is data, fixed before anything runs, and everything that reads a
journal relies on that: the fingerprint, a rollback, a changed plan, a viewer
drawing the tree. Some work has an order that is only known part-way through,
because earlier steps decide it. Letting a step build elements would have given
all of that up for the sake of an order. So the set stays in the plan, where it
is validated, fingerprinted and drawn like any other, and only the order waits.

It is settled once so that an operation does not change course between
attempts: what a resume does next follows from the journal, not from what the
step would say today. It is recorded on the group's start, not in an event of
its own, so that no group has started without an order, and a crash on either
side of that write leaves the order settled or not yet read. It is forgotten
exactly when the group has nothing left of what it did, after a reset, a forced
attempt, or a rollback that undoes all of it: the order belonged to that run of
the group, and the next may find a different system. Nothing has to track the
step the order came from.

A settled order belongs to the journal, not to the option that asked for it. A
later build that drops the option has a plan of the same shape, and nothing
refuses it. If the group then finished in the plan's order, what a resume did
would depend on the build and not on the record, so the order stands until the
group is back at never started, and the group's children may not change under
it. How the group ran is kept apart from the order it has settled: a forced
attempt forgets the second, because it does everything again, and not the
first, because the steps that ran are still there to undo, the way they ran.

`NewPlan` checks that the step will have run, which coming earlier in the plan
does not settle. It looks at the group where the step and the ordered group
part ways: that group has to run the step's side first every time, so it may
not be parallel, and may not take its own order from a step.

A group with no order it can use fails before it starts, and its own failure
handler does not run: a handler puts back what the group did, and it did
nothing. A program built before the option would resume such a journal in the
plan's own order, so an attempt whose plan has such a group is written as
schema version 3.

## A Warning Is a Record, Not an Outcome

**Decision:** A step records a warning durably with `RecordWarning`, or as an
item with the status `warned`, and `State.Warnings` lists those that stand. A
run's outcome takes no notice of them, and `Warn` stays a best-effort message.

Whether an operation that passed with warnings is a success is the tool's to
say: it may map it to an exit code, a colour, or nothing. A third outcome would
have had to be honoured by resume, rollback and every viewer in order to say
what a list says already. So the run stays passed, and the warnings are there
to be read.

`Warn` could not simply be made durable. Messages are most of what a step
writes after its output, replay passes over them without decoding them, and a
durable write is a sync to disk. A warning that something acts on is rarer, and
worth that cost, so the step says which it means.

A step's own warnings stand until its `Run` is called again, by a later try or
a later attempt, not until the next attempt. The attempts that resume an
operation skip the steps already done, and a warning about work that was done
still applies when the operation finally passes. A try that calls `Run` again
does the work afresh, so what the try before it said is about work that is
being done again, and goes; it is the next try's `step.running`, which is
durable, that says so, not the best-effort `step.retry`. A rollback that undoes the step takes its `Run`'s warnings
with the work, but what its `Undo` recorded is about the undoing, and stands.

## Control Requests Are Acknowledged Through the Journal

**Decision:** `RequestStop` and `Approve` write a request into a directory beside
the journal that only the run's user can write to, and return once the journal
shows the run acted on it.

Requests are scoped to the run in progress. The journal is how the requester
knows it worked, with no socket or server between them. The journal and the
directory are readable and writable only by the run's user, so that is who can
watch, approve and stop.

## Secrets Never Reach the Journal

**Decision:** An input of type `Secret` is never stored, not even as a hash, and
is supplied again on every attempt. Its value is masked wherever a step writes
it.

`WithRedactor` masks anything else before it reaches the journal or an observer.
Names, paths, labels, item IDs and recorded values are not redacted: they must
simply never be secret.

The journal is only ever added to, and every status command and viewer reads it
back, so a secret recorded there stays there. Redaction masks the inputs'
secrets in what a step writes, but a recorded value is stored as it is, and a
redacted one would come back wrong. So the run refuses what it knows: storing
a `Record` fails with `ErrSecretRecorded` on a key or value that holds an
input `Secret`'s value, or a `Secret` itself, and so does an item whose ID holds
one. Event data is masked string by string, so `Custom`, `Items.Record` and
`WithRunData` refuse data with one in an object's key or a number, where
masking does not reach. A secret a step makes for itself is not caught.

## Panics Are Recovered Everywhere

**Decision:** A panic in a step's `Check`, `Run` or `Undo`, an approver, or an
observer is recovered.

A panic in a step fails that step, with its stack in the journal, so one bad step
can't take down a run that may have been going for hours. A panicking observer
is dropped and a warning recorded: the journal is the record, so losing a view
loses nothing the run depends on, and an observer can never fail the run.
