# Recipes

Steps and wrappers that a tool builds from what the
[README](../README.md) teaches, with nothing new in the core. Each is
compiled and tested in a package of
[examples/internal/readme](../examples/internal/readme): copy it and change it
to suit.

- [Running a command](#running-a-command)
- [Wrapping Check and Undo too](#wrapping-check-and-undo-too)
- [Running a command with invoke](#running-a-command-with-invoke)
- [A long, silent call](#a-long-silent-call)
- [Classifying errors](#classifying-errors)
- [A step left standing](#a-step-left-standing)
- [A plan inside a step](#a-plan-inside-a-step)

## Running a command

Most steps in an installer or an upgrade run a program. Give it the step's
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
checks. [Running a command with invoke](#running-a-command-with-invoke), next, does
the same with a library that also reaches hosts over SSH.

The code is compiled and tested in
[examples/internal/readme/command](../examples/internal/readme/command).

## Wrapping Check and Undo too

`Wrap`, in [Steps from functions](../README.md#steps-from-functions), puts
something around another step's `Run`, and the step it returns keeps the
other step's `Check` and `Undo`. `WrapWith` does the same around `Check` and
`Undo` too, with a hook for each in `StepHooks`. A hook is called only if the inner step has that method, and
adds none it hasn't got, so one wrapper can go around any step. A nil hook
leaves the inner step's method as it is:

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

Wrappers go one around another, so the README's `timed` and `writeConfig`
combine with it:

```go
		pipeline.Effect("config", explained(timed(writeConfig(path, "port = 8080\n")))),
```

[What a step can do](./reference.md#what-a-step-can-do) has the rules of
`Wrap` and `WrapWith`.

The code is compiled and tested in
[examples/internal/readme/funcs](../examples/internal/readme/funcs).

## Running a command with invoke

[invoke](https://github.com/ruffel/invoke) runs commands on the local machine,
on hosts over SSH and in containers, through one interface, and has a fake to
test with. A step that runs a command with it needs none of the code of
[Running a command](#running-a-command), and works the same on
each:

```go
// commandStep runs Cmd on Env: the local machine, a host over SSH, or a
// test's fake. If Check is set, the step runs it first: exit status 0 means
// the work is done, and 1 that it is not.
type commandStep struct {
	Env   invoke.Environment
	Cmd   invoke.Command
	Check invoke.Command
}

// Step returns the step, with a Check only if c.Check is set.
func (c commandStep) Step() pipeline.Step {
	f := pipeline.StepFuncs{
		Run: func(ctx context.Context, sc *pipeline.StepContext) error {
			return c.run(ctx, sc, c.Cmd)
		},
	}

	if c.Check.Path != "" {
		f.Check = func(ctx context.Context, sc *pipeline.StepContext) (bool, error) {
			err := c.run(ctx, sc, c.Check)

			var exit *invoke.ExitError
			if errors.As(err, &exit) && exit.Code == 1 {
				return false, nil // Not done, so Run is the answer.
			}

			return err == nil, err // Done, or it can't tell.
		}
	}

	return f.Step()
}

// run runs cmd once, with its output in the step's.
func (c commandStep) run(ctx context.Context, sc *pipeline.StepContext, cmd invoke.Command) error {
	// invoke.Run tries once: the step's Tries are its retries.
	_, err := invoke.Run(ctx, c.Env, cmd, invoke.IO{Stdout: sc.Stdout(), Stderr: sc.Stderr()})

	if cmd.Validate() != nil || errors.Is(err, invoke.ErrNotFound) ||
		errors.Is(err, invoke.ErrInvalidWorkdir) || errors.Is(err, invoke.ErrNotSupported) {
		// The command can't be run here, and another try won't change that.
		return pipeline.Permanent(err)
	}

	// Nil, an exit status, a failed connection, or the step's own context.
	return err
}
```

- **`sc.Stdout()` and `sc.Stderr()`** record each line the command prints in
  the journal, with secrets masked, as in
  [Running a command](#running-a-command). The Check's output is
  recorded too.
- **The Check** runs a command that only looks, such as `cmp -s`, `test -f` or
  a tool's own status command. Exit status 0 means the work is done, and 1
  that it isn't. Anything else, such as `cmp`'s 2 for a file it couldn't read,
  means it can't tell, and the step fails with nothing run.
- **What goes wrong** is in invoke's errors. A command that ran and failed is
  an `*invoke.ExitError`, and one a failed connection kept from starting is an
  `*invoke.TransportError`: both are ordinary failures, which the step's
  `Tries` try again. One that can't be run at all, because it isn't there, its
  directory isn't, the target can't do what it asks or the `Command` is
  invalid, is `pipeline.Permanent`: another try would fail the same way. A
  timeout or a cancel comes back as the context's own error, which the run
  handles as it does for any step. An `ExitError` names only the program, as
  in `systemctl: process exited with code 1`; what it printed is in the lines
  before.
- **One kind of retry.** `invoke.Run` tries a command once. Don't use an
  `invoke.Executor` made `WithRetry` here: it would try again inside each of
  the step's tries, with no `Check` in between. Give the step `Tries`.
- **A cancel stops everything the command started.** invoke's local target
  runs a command in a process group of its own, kills the whole group when
  the context is done, and stops waiting for output left open after a grace
  period: what [Running a command](#running-a-command) builds by
  hand. Over SSH, the command itself is killed, but what it started may not
  be. invoke builds for Windows, but `local.New` refuses to run there.

To run the work on many hosts, give each a group, and a connection, of its
own:

```go
// inputs are what a rollout is given. Run masks the password in what steps
// write.
type inputs struct {
	Hosts    []string        `json:"hosts"`
	Password pipeline.Secret `json:"password"`
}

// rollout migrates and restarts the app on each host, two hosts at a time,
// over an SSH connection to each that stays open for the whole run.
func rollout(ctx context.Context, j *pipeline.Journal, in inputs, opts ...ssh.Option) error {
	groups := make([]pipeline.Element, 0, len(in.Hosts))

	for _, host := range in.Hosts {
		env, err := ssh.New(ctx, host, opts...)
		if err != nil {
			return fmt.Errorf("%s: %w", host, err)
		}

		defer func() { _ = env.Close() }()

		groups = append(groups, onHost(host, env, in.Password))
	}

	plan, err := pipeline.NewPlan("rollout", pipeline.Group("hosts", groups...).Parallel(2))
	if err != nil {
		return err
	}

	_, err = pipeline.Run(ctx, plan, j, pipeline.WithInputs(in))

	return err
}

// onHost is the work on one host, done on env.
func onHost(host string, env invoke.Environment, password pipeline.Secret) pipeline.GroupNode {
	// The password goes in the command's environment, never in its Args.
	migrate := func(arg string) invoke.Command {
		return invoke.Command{
			Path: "/opt/app/bin/migrate",
			Args: []string{arg},
			Env:  []string{"DB_PASSWORD=" + password.Reveal()},
		}
	}

	return pipeline.Group(host,
		pipeline.Effect("migrate", commandStep{Env: env, Cmd: migrate("up"), Check: migrate("status")}.Step()),
		pipeline.Effect("restart", commandStep{Env: env, Cmd: invoke.New("systemctl", "restart", "app")}.Step()).
			Tries(3, 5*time.Second).
			Timeout(2*time.Minute),
	)
}
```

- **A group per host** gives each its own path, failure, tries and rollback,
  as `node` does in [Bigger plans](../README.md#bigger-plans). `Parallel(2)` works on two
  hosts at a time. A host with a port in it is not a valid name: see
  [Inputs](../README.md#inputs).
- **The connections** are made before the run, so no host is changed unless
  every one can be reached, and are closed when it's over. invoke never
  reconnects a lost SSH connection: the host's later steps, and their tries,
  fail, and a resume connects again.
- **Secrets go in `Command.Env` or on standard input, never in `Args`.** Every
  account on a host can read a program's arguments with `ps`, but not its
  environment, and invoke sends that apart from the command line over SSH. A
  reader given as `IO.Stdin` is used up by one try, so make a new one in each
  `Run`. Pipeline records neither: the journal has the command's output and
  error, and an `ExitError` names the program alone. As an input `Secret`, the
  password is masked in what the command prints, too.

The code is compiled and tested in
[examples/internal/readme/invokerecipe](../examples/internal/readme/invokerecipe).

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
  would otherwise call the step's own timeout an unreachable node. A call's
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
until a later step has started, and wrong after: a highstate whose states
name the previous version is right before `finalise` archives that version,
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
  // archived is the version that finalise archived.
  var archived = pipeline.Record[string]{Step: "upgrade/finalise", Key: "archived"}

  // archivedBefore leaves a step standing once finalise has recorded the
  // version it archived, in any attempt, a forced one included.
  func archivedBefore(sc *pipeline.StepContext) (string, bool, error) {
  	version, ok, err := archived.Load(sc)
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

## A plan inside a step

A plan's shape is fixed when the run starts. When a step has to run steps that
are only known part-way, first see whether a list will do: a step that names
its targets with `NewItems` reports on each, and `OrderFrom` orders a group's
children by what the run finds. This recipe is for the case that is left, such
as a plan that belongs to another tool: a step that builds a plan and runs it
on a journal of its own.

```go
// nodes are the nodes that the discover step found. The child's plan is built
// from what the journal has, so that a resume builds the same one, though the
// cluster has changed since.
var nodes = pipeline.Record[[]string]{Step: "upgrade/discover", Key: "nodes"}

// childPlan is a step that runs a plan of its own, on a journal of its own.
type childPlan struct {
	// journal is the child's journal, at the same path on every attempt.
	journal string
	build   func(nodes []string) (*pipeline.Plan, error)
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
	found, _, err := nodes.Load(sc)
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

The step before it finds the nodes and stores them, once:

```go
pipeline.Observe("discover", pipeline.StepFunc(func(_ context.Context, sc *pipeline.StepContext) error {
	_, err := nodes.StoreOnce(sc, c.list())

	return err
})),
pipeline.Effect("nodes", childPlan{journal: journal, build: c.nodePlan}),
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
