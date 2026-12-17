// Package invokerecipe is the README's "Running a command with invoke": a
// step that runs a command with github.com/ruffel/invoke, on the local
// machine, a host over SSH or a test's fake, and a plan that runs it on many
// hosts, a group to each.
package invokerecipe

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/ruffel/invoke"
	"github.com/ruffel/invoke/ssh"
	"github.com/ruffel/pipeline"
)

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
