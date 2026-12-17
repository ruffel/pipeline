//go:build unix

package command

import (
	"os/exec"
	"syscall"
)

// ownProcessGroup runs cmd in a process group of its own, and has a cancel
// kill the whole group, not only the program.
func ownProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
}
