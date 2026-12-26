package main

import (
	"os"
	"os/exec"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var job windows.Handle

func endWithJob(on bool) error {
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	if on {
		info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	}
	_, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)))
	return err
}

// startTied starts cmd below normal priority, so that the machine stays usable,
// and makes it end with this process: an app that gives up on a command may kill
// only what it started itself. Without the job the command still runs.
func startTied(cmd *exec.Cmd) error {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.BELOW_NORMAL_PRIORITY_CLASS}
	if h, err := windows.CreateJobObject(nil, nil); err == nil {
		job = h
		if endWithJob(true) == nil {
			_ = windows.AssignProcessToJobObject(job, windows.CurrentProcess())
		}
	}
	return cmd.Start()
}

// untie spares what the command left running on purpose, such as a build daemon.
func untie() {
	if job != 0 {
		_ = endWithJob(false)
	}
}

func exitCode(state *os.ProcessState) int { return state.ExitCode() }
