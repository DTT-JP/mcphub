//go:build !windows

package main

import (
	"os"
	"syscall"
)

func snpIsElevated() bool { return os.Geteuid() == 0 }

func shellSysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true}
}

func killProcessTree(cmd *execCmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	_ = cmd.Process.Kill()
}
