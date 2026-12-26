//go:build !windows

package main

import (
	"os"
	"os/exec"
	"syscall"
)

// startTied starts cmd at a lower priority, so that the machine stays usable.
func startTied(cmd *exec.Cmd) error {
	err := cmd.Start()
	if err == nil {
		_ = syscall.Setpriority(syscall.PRIO_PROCESS, cmd.Process.Pid, 10)
	}
	return err
}

func untie() {}

// exitCode is 128 and the signal for a command that a signal ended, as in a shell.
func exitCode(state *os.ProcessState) int {
	if status, ok := state.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		return 128 + int(status.Signal())
	}
	return state.ExitCode()
}
