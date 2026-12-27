# Recipes

Steps and wrappers that a tool builds from what the
[guide](./guide.md) teaches, with nothing new in the core. Each is
compiled and tested in a package of
[examples/internal/readme](../examples/internal/readme): copy it and change it
to suit.

- [Running a command](#running-a-command)
- [Wrapping Check and Undo too](#wrapping-check-and-undo-too)
- [A long, silent call](#a-long-silent-call)
- [Classifying errors](#classifying-errors)
- [A step left standing](#a-step-left-standing)
- [A plan inside a step](#a-plan-inside-a-step)
- [Progress on page load](#progress-on-page-load)
- [Secrets on resume](#secrets-on-resume)
- [Checking changed inputs](#checking-changed-inputs)

## Running a command

Most steps in an installer or a deploy run a program. Give it the step's
context and output:

```go
// command is a step that runs a program, and records what it prints.
type command struct {
	name string
	args []string
}

func (c command) Run(ctx context.Context, sc *pipeline.StepContext) error {
	cmd := exec.CommandContext(ctx, c.name, c.args...)
	cmd.Stdout, cmd.Stderr = sc.Stdout(), sc.Stderr()

	// Run the program in a process group of its own, and kill the whole group
	// when the step is cancelled: killing only the program would leave what it
	// started still changing things after the run has moved on.
	ownProcessGroup(cmd)

	// Something the program leaves running, such as a process it started in
	// the background, can hold its output open. Stop waiting for it after this.
	cmd.WaitDelay = 10 * time.Second

	return cmd.Run()
}
```

Process groups are Unix, so `ownProcessGroup` goes in a file built only there,
with `//go:build unix`:

```go
// ownProcessGroup runs cmd in a process group of its own, and has a cancel
// kill the whole group, not only the program.
func ownProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
}
```

```go
pipeline.Effect("restart", command{"systemctl", []string{"restart", "app"}}).
	Timeout(2 * time.Minute)
```

- **`exec.CommandContext`** kills the program when the step's context is
  cancelled: by its `Timeout`, a cancel or a second Ctrl-C.
- **`Setpgid` and `Cancel`**, set by `ownProcessGroup`, make that kill reach
  everything the program started as well, so nothing it started keeps running
  after a timeout, a cancel or a second Ctrl-C. `CommandContext` alone kills
  only the program, and a process it started goes on changing the system while
  the run retries the step, rolls back or exits. In a group of its own, the
  program also no longer gets the terminal's first Ctrl-C, so a stop lets the
  step finish, as it says. On Windows, a file with `//go:build !unix` gives
  `ownProcessGroup` an empty body: the step builds, but a cancel kills only the
  program, and what it started may keep running.
- **`sc.Stdout()` and `sc.Stderr()`** record each line in the journal, where
  observers and `Follow` show it and secrets are masked. A program that fails
  fails the step with `exit status 1`, and what it printed is in the lines
  before.
- **`WaitDelay`** keeps the step from hanging once the program has gone.
  Without it, `Run` waits for whatever still holds the program's output, such
  as a process it left running when it exited, however long, and so the step
  never returns, whatever its context says.

The program has to be safe to run again too. `systemctl restart` is; a command
that isn't needs a `Check` that asks first.
[examples/02-demo](../examples/02-demo) runs one, `go version`, among its
checks.

To run commands on other hosts too, use a library that reaches them, such as
[invoke](https://github.com/ruffel/invoke), which runs commands locally, over
SSH and in containers. Give each host a group of its own, open the
connections before the run, and pass a secret in the command's environment or
on its standard input, never in its arguments, which every account on the
host can read. An
[earlier release's recipe](https://github.com/ruffel/pipeline/blob/v0.11.0/docs/recipes.md#running-a-command-with-invoke)
has such a step in full.

The code is compiled and tested in
[examples/internal/readme/command](../examples/internal/readme/command).

## Wrapping Check and Undo too

`Wrap`, in [Steps from functions](./guide.md#steps-from-functions), puts
something around another step's `Run`, and the step it returns keeps the other
step's `Check` and `Undo`. `WrapWith` does the same around `Check` and `Undo`
too, with a hook for each in `StepHooks`. A hook is called only if the inner
step has that method, and adds none it hasn't got, so one wrapper can go around
any step. A nil hook leaves the inner step's method as it is:

```go
// explained says what an error from a step's Check means, and notes each
// Undo.
func explained(inner pipeline.Step) pipeline.Step {
	return pipeline.WrapWith(inner, pipeline.StepHooks{
		Check: func(ctx context.Context, sc *pipeline.StepContext,
			next func(context.Context, *pipeline.StepContext) (bool, error),
		) (bool, error) {
			done, err := next(ctx, sc)
			if err != nil {
				return false, fmt.Errorf("couldn't tell whether it was done, so changed nothing: %w", err)
			}

			return done, nil
		},
		Undo: func(ctx context.Context, sc *pipeline.StepContext, next pipeline.StepFunc) error {
			sc.Info("undoing")

			return next(ctx, sc)
		},
	})
}
```

Wrappers go one around another, so the guide's `timed` and `writeConfig`
combine with it:

```go
		pipeline.Effect("config", explained(timed(writeConfig(path, "port = 8080\n")))),
```

[What a step can do](./reference.md#what-a-step-can-do) has the rules of
`Wrap` and `WrapWith`.

The code is compiled and tested in
[examples/internal/readme/funcs](../examples/internal/readme/funcs).

## A long, silent call

Applying a configuration, or a large schema change, can say nothing for
minutes, and whoever is watching can't tell it from one that has hung. Report
that it is still running:

```go
// heartbeat calls fn and, until it returns, reports every interval that it is
// still running, so that a call which says nothing for minutes can be told
// from one that has hung.
func heartbeat(
	ctx context.Context, sc *pipeline.StepContext, key string, interval time.Duration, fn func() error,
) error {
	ctx, stop := context.WithCancel(ctx)

	var beating sync.WaitGroup
	defer beating.Wait()
	defer stop()

	start := sc.Now()

	beating.Go(func() {
		for sc.Sleep(ctx, interval) == nil {
			sc.Progress(key, fmt.Sprintf("still running (%s)", sc.Now().Sub(start).Round(time.Second)), 0, 0)
		}
	})

	return fn()
}
```

Each report is a `Progress` with no total, such as "still running (2m0s)". The
wait is `sc.Sleep`, so it is timed on the run's clock, and a test's clock
drives it. `heartbeat` returns what `fn` returns, once it has stopped
reporting.

## Classifying errors

A tool often knows what an error means better than the code that returned
it: that a refused connection, a dial that timed out or a broken SSH session
means the host can't be reached. One wrapper, put around every step, can say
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
// not something the host did.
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
// call that ran out of time of its own, as a host that can't be reached.
func unreachable(err error) (Class, bool) {
	hint := "check that the host is up and that its port is open to this host"

	var op *net.OpError
	if errors.As(err, &op) && op.Op == "dial" {
		d := hostDetails{Hint: hint}
		if op.Addr != nil {
			d.Addr = op.Addr.String()
		}

		return Class{Code: "HOST_UNREACHABLE", Details: d}, true
	}

	if errors.Is(err, context.DeadlineExceeded) {
		return Class{Code: "HOST_UNREACHABLE", Details: hostDetails{Hint: hint}}, true
	}

	return Class{}, false
}
```

`transport`, not shown, gives the code `TRANSPORT_FAILED` to the error an SSH
library returns for a session that broke before its command started.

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
		classifiers.Effect("restart", restartAll(classifiers, f.hosts, f.restart)).NoUndo("a restart changes nothing"),
	)
}
```

- **The class is recorded as the error's own.** A step's failure, an
  `Undo`'s, a `Check`'s and a failed item's are recorded with the code and
  details in `ErrorInfo.Code` and `ErrorInfo.Details`, with the limits,
  redaction and dropped-code warnings of any `ErrorCoder` and
  `ErrorDetailer`: see [What a step can do](./reference.md#what-a-step-can-do).
  `DescribeState` shows the code, and the slog observer logs it as
  `error_code`. Nothing on a resume or in a viewer needs to know the
  classifiers.
- **An error with a code of its own keeps it.** The step knew more than a
  classifier can. A class is the outermost layer of the error, so were it
  given to such an error, its code would win.
- **A step's own `Timeout`, and a cancel, are left as they are.** The step
  returns `context.DeadlineExceeded` or `context.Canceled` once its context
  has ended, and the journal records that as a timeout or a cancel. A
  classifier that matches `context.DeadlineExceeded`, as `unreachable` does,
  would otherwise call the step's own timeout an unreachable host. A call's
  own deadline, inside a context that has not ended, is classified.
- **Every step has to be built with the wrapper.** A plan's elements can't be
  changed once built, so wrap each step where it is made: with the wrapper's
  `Effect`, `Ensure` and `Observe`, or `Step` around a step given to
  `OnFailure`. `WrapWith` adds no method a step hasn't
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
until a later step has started, and wrong after: a configuration whose
settings name the previous version is right before `finalise` archives that version,
and fails, or does harm, once it has. A resume after a failure past
`finalise` would run it again. `SkipWhen` is for this, but only on `Observe`
steps. A wrapper can do it for an `Ensure` or `Effect` step:

```go
// standingSince is the attempt a step was first left standing in. It has no
// Step, so each step that stands has its own.
var standingSince = pipeline.Record[int]{Key: "standing-since"}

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

		_, err := standingSince.StoreOnce(sc, sc.Attempt())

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
	if sc.Prior("deploy/finalise").Status == pipeline.StatusNotReached {
		return "", false, nil
	}

	return "finalise has begun, and the settings name the version it archives", true, nil
}

// newPlan applies the host's settings, finalises the deploy and verifies it.
// The config step runs on every attempt until finalise has begun.
func newPlan(h *host) (*pipeline.Plan, error) {
	return pipeline.NewPlan("deploy",
		pipeline.Ensure("config", standing(h.config(), finaliseBegun)),
		pipeline.Effect("finalise", pipeline.StepFunc(h.finalise)),
		pipeline.Observe("verify", pipeline.StepFunc(h.verify)),
	)
}
```

The first attempt applies the settings, finalises and fails to verify. The
resume finds `finalise` reached, writes `left standing: finalise has begun,
…` at `deploy/config`, records `standing-since` as 2, and records the
step as `skipped`, with reason `done`, without calling the config step's
`Check` or its `Run`.

- **`Prior` reads nothing in a forced attempt**, so under `Force` the
  condition above lets the step run. Key it on a value the later step
  records instead, which a forced attempt keeps, and which a rollback that
  undoes the later step forgets with it:

  ```go
  // archived is the version that finalise archived.
  var archived = pipeline.Record[string]{Step: "deploy/finalise", Key: "archived"}

  // archivedBefore leaves a step standing once finalise has recorded the
  // version it archived, in any attempt, a forced one included.
  func archivedBefore(sc *pipeline.StepContext) (string, bool, error) {
  	version, ok, err := archived.Load(sc)
  	if err != nil || !ok {
  		return "", false, err
  	}

  	return "finalise has archived " + version + ", which the settings name", true, nil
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
- **A step without a `Check` stands in its `Run`.** `WrapWith` adds no method
  the inner step hasn't got, so the `Check` hook is never called for it, and
  the `Run` hook leaves it standing instead: the step is `passed`, and its
  `Run` counts as called. A rollback reaches it and calls its `Undo`, and an
  `Irreversible` step passes its point of no return. That is right when an
  earlier attempt ran it, which is the only way an earlier attempt can have
  finished a step with no `Check`. Where the step might first be reached after
  the later one has started, such as one a change of plan added, give it a
  `Check`. On an `Ensure` step, which is run on every attempt anyway, one that
  always returns false changes nothing but what `Describe` shows; on an
  `Effect` step it must find the work done, as an `Effect` step with a `Check`
  is checked again, not trusted, once an earlier attempt finished it. Or have
  the condition also ask `sc.Prior(sc.Path()).RunCalled`.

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

## A plan inside a step

A plan's shape is fixed when the run starts. When a step has to run steps that
are only known part-way, first see whether a list will do: a step that names
its targets with `NewItems` reports on each, and `OrderFrom` orders a group's
children by what the run finds. This recipe is for the case that is left, such
as a plan that belongs to another tool: a step that builds a plan and runs it
on a journal of its own.

```go
// hosts are the hosts that the discover step found. The child's plan is built
// from what the journal has, so that a resume builds the same one, though the
// fleet has changed since.
var hosts = pipeline.Record[[]string]{Step: "deploy/discover", Key: "hosts"}

// childPlan is a step that runs a plan of its own, on a journal of its own.
type childPlan struct {
	// journal is the child's journal, at the same path on every attempt.
	journal string
	build   func(hosts []string) (*pipeline.Plan, error)
}

func (c childPlan) Run(ctx context.Context, sc *pipeline.StepContext) error {
	return c.attempt(ctx, sc, pipeline.Run, pipeline.ErrAlreadyComplete)
}

// Undo rolls the child back: the parent's rollback knows nothing of its steps.
func (c childPlan) Undo(ctx context.Context, sc *pipeline.StepContext) error {
	return c.attempt(ctx, sc, pipeline.Rollback, pipeline.ErrNothingToRollBack)
}

// attempt makes one attempt at the child, with Run or Rollback. An error that
// matches done says that an earlier attempt finished the work, and that this
// process, or the one before it, ended before the parent recorded that.
func (c childPlan) attempt(
	ctx context.Context, sc *pipeline.StepContext,
	start func(context.Context, *pipeline.Plan, *pipeline.Journal, ...pipeline.Option) (*pipeline.Result, error),
	done error,
) error {
	found, _, err := hosts.Load(sc)
	if err != nil {
		return err
	}

	plan, err := c.build(found)
	if err != nil {
		return err
	}

	j, err := pipeline.OpenJournal(c.journal)
	if err != nil {
		return err
	}
	defer func() { _ = j.Close() }()

	sc.Info("its journal is " + c.journal)

	if _, err := start(ctx, plan, j); err != nil && !errors.Is(err, done) {
		return fmt.Errorf("%s: %w", plan.Name(), err)
	}

	return nil
}
```

The step before it finds the hosts and stores them, once:

```go
pipeline.Observe("discover", pipeline.StepFunc(func(_ context.Context, sc *pipeline.StepContext) error {
	_, err := hosts.StoreOnce(sc, f.list())

	return err
})),
pipeline.Effect("hosts", childPlan{journal: journal, build: f.hostPlan}),
```

When the step fails, or the process dies, the parent's next attempt calls its
`Run` again, and that resumes the child: the child's finished steps are not run
again. It has limits:

- **A viewer of the parent sees one step.** What the child does is in the
  child's journal, which has to be opened by its own path. The step says where
  it is, in a message.
- **A stop doesn't reach the child.** A graceful stop lets a running step
  finish, and here that is the whole child plan. A cancel does reach it, through
  `ctx`.
- **The parent's rollback undoes one step.** Its `Undo` has to roll the child
  back, as above, so every step of the child needs what `Rollback` asks for.
- **`Force` doesn't reach the child.** The child finds its work finished. Give
  it a new journal to have it done again.

The code is compiled and tested in
[examples/internal/readme/childplan](../examples/internal/readme/childplan).

## Progress on page load

`State` leaves out progress, so that replaying a long journal stays quick. A
page that is opened in the middle of a run, or loaded again, wants the bars as
they are now, not at each task's next report. Follow the journal from its
start, with progress added to the history:

```go
// stream sends every event a page draws, from the journal's first to those yet
// to come: where the steps stand, and the progress they report. It passes over
// old output and messages without decoding them.
func stream(ctx context.Context, j *pipeline.Journal, send func(pipeline.Event)) error {
	_, err := j.Follow(ctx, pipeline.FollowOptions{
		History:        pipeline.HistoryLifecycle,
		HistoryInclude: []pipeline.EventKind{pipeline.EventProgress},
		KeepFollowing:  true,
	}, pipeline.ObserverFunc(func(_ context.Context, e pipeline.Event) { send(e) }))

	return err
}
```

The page keeps the latest report on each task, and forgets a step's when it
finishes. This is that in Go; a page does the same in its own language:

```go
// bars are the progress a page draws under its steps: the latest report on
// each task of each running step, by the step's path and the task's key.
type bars map[string]map[string]pipeline.Event

func (b bars) apply(e pipeline.Event) {
	switch e.Kind {
	case pipeline.EventProgress:
		if b[e.Path] == nil {
			b[e.Path] = map[string]pipeline.Event{}
		}

		b[e.Path][e.Key] = e
	case pipeline.EventStepFinished:
		delete(b, e.Path)
	case pipeline.EventRunStarted:
		clear(b) // The attempt before was killed, if any are left.
	}
}
```

- **`e.Current` of `e.Total`** is how far the task is, with a `Total` of zero
  when nobody knows. **`e.Started`** is when it began, so a late viewer can
  still say how long it has run.
- **One stream is enough.** Apply the same events to a `State`, with
  `State.Apply`, and nothing can fall between where the steps stand and what
  follows.
- **For the last lines a step printed,** add `EventOutput` to
  `HistoryInclude`, and keep as many as the page shows. All of the journal's
  old output is then decoded and sent, so do this only where it is short.

`Follow`, for a journal file that another process writes, takes the same
options.

The code is compiled and tested in
[examples/internal/readme/progress](../examples/internal/readme/progress).

## Secrets on resume

A `Secret` is never written to the journal, so a server that is asked to resume
has every input but those. It fills in its form from the journal, and asks for
the secrets alone:

```go
// form returns the inputs a page shows before a resume: those the journal
// has, with every Secret empty.
func form(j *pipeline.Journal) (inputs, error) {
	st, err := j.State()
	if err != nil {
		return inputs{}, err
	}

	in, found, err := pipeline.DecodeInputsOf[inputs](st)
	if err == nil && !found {
		err = errors.New("nothing has been started here")
	}

	return in, err
}

// resume carries on with those inputs and the password the page sent.
func resume(ctx context.Context, j *pipeline.Journal, password string) error {
	in, err := form(j)
	if err != nil {
		return err
	}

	if password == "" {
		return errors.New("the password is needed again")
	}

	in.Password = pipeline.NewSecret(password)

	plan, err := newPlan(in)
	if err != nil {
		return err
	}

	_, err = pipeline.Run(ctx, plan, j, pipeline.WithInputs(in))

	return err
}
```

- **An empty `Secret` is not an error to `Run`,** which does not compare
  secrets. Check for one, as here, or a step finds out half way.
- **To resume without asking,** keep the inputs of a run in memory for as long
  as the server runs, and use those while it has them. After a restart it has
  to ask.
- **Don't put a secret anywhere else** to save asking: not in the page, a
  recorded value, a label or `WithRunData`.

The code is compiled and tested in
[examples/internal/readme/inputs](../examples/internal/readme/inputs).

## Checking changed inputs

The usual fix after a failed run is to correct one input and run again. A
resume given other inputs is refused with an error that matches
`ErrInputsChanged` and names the fields that differ, as JSON pointers into
the encoded inputs: `/hosts/1` is the second of `Hosts`, by its `json` tag.

`WithNewInputs` accepts the change, whatever it is, and the attempt records
which fields changed. Work already done under the old inputs is not done
again for the new ones, so the change is safe only if nothing has used the
input yet. The tool knows what uses what, so the tool decides, from the
journal it holds open:

```go
// resumeOptions returns the options for an attempt with in, or an error if
// the journal's steps have already used an input that in changes.
func resumeOptions(j *pipeline.Journal, in inputs) ([]pipeline.Option, error) {
	st, err := j.State()
	if err != nil {
		return nil, err
	}

	unchanged := []pipeline.Option{pipeline.WithInputs(in)}

	was, found, err := pipeline.DecodeInputsOf[inputs](st)
	if err != nil || !found {
		return unchanged, err
	}

	if in.Edition == was.Edition || !slices.Equal(in.Hosts, was.Hosts) {
		return unchanged, nil // Run refuses a change of hosts, and names them.
	}

	if st.Element("install/activate").RunCalled {
		return nil, fmt.Errorf("%s has been activated already: roll back to change it", was.Edition)
	}

	return []pipeline.Option{pipeline.WithInputs(in), pipeline.WithNewInputs()}, nil
}
```

Nothing can be written between the check and the attempt: `OpenJournal`'s
lock keeps every other writer out until the journal is closed.

A `Secret` is not compared, so a resume can be given a new password.

A later build of a tool can keep every path and still read what an earlier
one recorded differently.
[Keeping an incompatible build out](./reference.md#keeping-an-incompatible-build-out)
shows how a tool refuses such a journal.

The code is compiled and tested in
[examples/internal/readme/inputs](../examples/internal/readme/inputs).
