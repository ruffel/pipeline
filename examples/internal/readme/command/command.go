// Package command is the README's "Running a command": a step that runs a
// program, and a plan's element that uses it. examples/02-demo runs the same
// step as one of its checks.
package command

import (
	"context"
	"os/exec"
	"syscall"
	"time"

	"github.com/ruffel/pipeline"
)

// command is a step that runs a program, and records what it prints.
type command struct {
	name string
	args []string
}

func (c command) Run(ctx context.Context, sc *pipeline.StepContext) error {
	cmd := exec.CommandContext(ctx, c.name, c.args...) //nolint:gosec // The plan names the program.
	cmd.Stdout, cmd.Stderr = sc.Stdout(), sc.Stderr()

	// Run the program in a process group of its own, and kill the whole group
	// when the step is cancelled: killing only the program would leave what it
	// started still changing things after the run has moved on.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }

	// Something the program leaves running, such as a process it started in
	// the background, can hold its output open. Stop waiting for it after this.
	cmd.WaitDelay = 10 * time.Second

	return cmd.Run()
}

// Restart is the README's use of the step.
func Restart() pipeline.StepNode {
	return pipeline.Effect("restart", command{"systemctl", []string{"restart", "app"}}).
		Timeout(2 * time.Minute)
}
