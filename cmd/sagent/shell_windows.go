//go:build windows

package main

import (
	"os/exec"
	"syscall"
)

func snpIsElevated() bool { return isProcessElevated() }

func shellSysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{CreationFlags: 0x00000200 /* CREATE_NEW_PROCESS_GROUP */}
}

func killProcessTree(cmd *execCmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = exec.Command("taskkill", "/T", "/F", "/PID", itoaInt(cmd.Process.Pid)).Run()
	_ = cmd.Process.Kill()
}
