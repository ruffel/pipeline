//go:build !unix

package main

import "os/exec"

// ownProcessGroup leaves cmd as it is: there are no Unix process groups here,
// so a cancel kills only the program, as exec.CommandContext does by default.
// What the program started may go on running.
func ownProcessGroup(*exec.Cmd) {}
