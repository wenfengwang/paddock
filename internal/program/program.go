// SPDX-License-Identifier: AGPL-3.0-only

// Package program runs what a sandbox runs: commands, terminals, functions and npm.
package program

import (
	"context"
	"os"
	"os/exec"
	"syscall"
	"time"

	"github.com/wenfengwang/paddock/internal/proctree"
)

// Command is exec.CommandContext for a program that dies with all that it started when ctx ends. When it ends by itself,
// what it left in the background goes on, and is heard for a second at most.
func Command(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		proctree.KillTree(cmd.Process.Pid)
		return nil
	}
	cmd.WaitDelay = time.Second
	return cmd
}

// Ended is the exit code of a program, or the signal that ended it.
func Ended(state *os.ProcessState) (code int, signal syscall.Signal) {
	if status := state.Sys().(syscall.WaitStatus); status.Signaled() {
		return -1, status.Signal()
	}
	return state.ExitCode(), 0
}
