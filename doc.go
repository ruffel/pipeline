// Package pipeline runs durable, resumable plans: trees of groups and steps
// whose outcomes are recorded in a journal, so a run can be stopped, resumed
// after a crash, rolled back, and watched from another process.
//
// This overview says which parts go together. The README has two programs to
// start from, docs/guide.md builds a tool a step at a time, docs/reference.md
// has the rules in full, and docs/model.md has them as tables. JOURNAL.md
// documents the journal's format, and UPGRADING.md what changed between
// releases. All are at https://github.com/ruffel/pipeline.
//
// # Building a plan
//
// A plan is data. It is built once, validated by [NewPlan] (or
// [NewPlanFromGroup]), and does not change during a run.
// [github.com/ruffel/pipeline/cli.Describe] renders it before anything happens:
//
//	plan, err := pipeline.NewPlan("deploy",
//	    pipeline.Group("prechecks",
//	        pipeline.Observe("health", health{}),
//	        pipeline.Observe("disk", disk{}),
//	    ).Parallel(8).ContinueOnError(),
//	    pipeline.Effect("backup", backup{}),
//	    pipeline.Gate("approve", pipeline.GateOptions{
//	        Approvers: []pipeline.Approver{cli.StdinApprover()},
//	    }),
//	    pipeline.Group("web1",
//	        pipeline.Effect("stop", stop{host}),
//	        pipeline.Effect("packages", packages{host}).Tries(3, 10*time.Second),
//	        pipeline.Observe("verify", verify{host}),
//	    ).Labels(pipeline.Labels{"host": "web1"}),
//	)
//
// Every element has a path built from its name and its parents' names, such
// as "deploy/web1/packages". The path is the element's identity.
//
// The kind of each step decides what a resumed run does with it: [Effect]
// for work that changes the system once, [Ensure] for a setting that can
// drift, [Observe] for a step that only reads the system. [StepFunc]
// makes a [Step] of a function, and [StepFuncs] builds one with a Check and
// an Undo from functions.
//
// A [StepNode] carries the step's settings: [StepNode.Tries] retries it
// (an error wrapped with [Permanent] is not retried), [StepNode.Timeout]
// bounds it, [StepNode.SkipWhen] skips it on a condition, [StepNode.NoUndo]
// says why it has nothing to undo, and [StepNode.Irreversible] marks the
// point after which [Rollback] is refused.
//
// A [Group] runs its children in order, or [GroupNode.Parallel] several at a
// time. It decides what a failing child means ([GroupNode.ContinueOnError],
// [GroupNode.CancelOnError]), what runs when one does
// ([GroupNode.OnFailure]), and whether a stop waits for it to finish
// ([GroupNode.DrainOnStop]). A [Gate] waits for an approval, from an
// [Approver] such as [github.com/ruffel/pipeline/cli.StdinApprover], or from
// [Approve] or [Journal.Approve].
//
// # Writing steps
//
// A [Step] is a value with a Run method; [StepFunc] adapts a function. A step
// may also be a [Checker], which says whether its work is already done, and
// an [Undoer], which reverses it. Run must be idempotent: after a crash it
// may be called again on a system it has already partly changed. [WrapWith]
// adds something around another step, such as a lock or a metric.
//
// A step reports and records through its [StepContext]:
//
//   - Values for later steps and attempts: a [Record] names a value and its
//     type once, for the step that stores it and for every step, condition
//     and tool that loads it.
//   - The run's inputs: [InputsOf].
//   - Per-target results: [StepContext.NewItems], for a step that fails at
//     the end if any target did.
//   - Messages and progress: [StepContext.Info], [StepContext.Warn],
//     [StepContext.RecordWarning], [StepContext.Progress], and
//     [StepContext.Logger] for a step that logs through slog.
//   - Time: [StepContext.Sleep] and [StepContext.Now], which a test's clock
//     controls.
//
// An error that is an [ErrorCoder] or an [ErrorDetailer] has its code or its
// details recorded with the failure, for an operator or a tool to act on.
//
// # Running
//
// [Run] runs a plan against a [Journal], which is the record of one
// operation: [OpenJournal] for a file that outlives the process,
// [OpenExistingJournal] for one that must already exist, [MemoryJournal] for
// tests and tools that don't need one. Every outcome is written to the
// journal before the run moves on.
//
// Each call to Run on a journal is an attempt. The first starts the
// operation; a later one resumes it, doing only what the journal says is
// left. [Rollback] is an attempt that undoes what earlier ones did, by
// calling each step's Undo in reverse plan order.
//
// Options change an attempt: [WithInputs] records what the plan was built
// from, so a resume can build the same plan again (a [Secret] among them is
// never stored); [WithRunData] records something about this attempt alone;
// [WithStopAfter] stops after an element; [Force] starts the plan over;
// [WithObservers] adds observers.
//
// Run returns a [Result]: how the attempt ended, and in its Stop field what
// asked it to stop. Its StoppedCleanly and StoppedAfter methods tell a stop
// that went as asked from a failure.
//
// A [Stopper] stops a run gracefully, and
// [github.com/ruffel/pipeline/cli.HandleSignals] wires one to Ctrl-C.
// From another process, [RequestStop] stops a run and [Approve] releases a
// gate, through a directory beside the journal file. The program running the
// attempt does the same with [Journal.RequestStop] and [Journal.Approve].
//
// # Watching and status
//
// An [Observer] is told each event after the journal has stored it.
// [NewJSONObserver] writes them as JSON, and [ObserverFunc] adapts a
// function. [NewAsyncObserver] keeps a slow observer from stalling the run,
// and Run, Rollback and Follow wait for a [Flusher] such as it to catch up
// before they return.
//
// The ones that make text are in packages of their own:
// [github.com/ruffel/pipeline/observers/plain] writes indented lines,
// [github.com/ruffel/pipeline/observers/slogobs] logs to a
// [log/slog.Logger], and the observers/terminal module has a styled view.
//
// [Follow] delivers a journal's events to observers in another process, and
// [Journal.Follow] to more observers in this one.
// [FollowOptions] chooses how much history to replay. With its Next field
// set, Follow follows one attempt to its end: a launcher passes the
// journal's LastSeq from before it started the run, and a viewer attaching
// to a running attempt passes the Seq of its [AttemptState] less one.
//
// [Inspect] replays a journal file into a [State]: where every element
// stands. [State.Next] says what comes next for the journal, such as whether
// a rollback would start, and what a run is waiting for.
// [github.com/ruffel/pipeline/cli.DescribeState] renders a State for a status command.
// [ReadEvents] reads the events themselves, [Replay] turns events into a
// State, and [SplitAttempts] splits them by attempt.
//
// # Testing
//
// The pipelinetest package runs one step, or its Undo, on its own; checks
// that a step survives a crash at any point; simulates a crash anywhere in a
// run; controls the run's clock; and plays a recorded journal to an observer,
// for a test of what it shows.
package pipeline
