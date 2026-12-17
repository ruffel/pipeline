# Upgrading

What each release changes for a tool built on the one before, newest first.
[Stability](./README.md#stability) says what is kept between releases.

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
  work, and will be removed in a later release. `WithRunData` records any
  JSON with each attempt, and each attempt reads it back as
  `AttemptState.Data`.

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
