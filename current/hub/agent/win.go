//go:build windows

package main

import (
	"os/exec"
	"strconv"
	"syscall"
	"time"
)

func prepare(c *exec.Cmd) {
	c.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	c.Cancel = func() error { // 子プロセスごと止める
		k := exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(c.Process.Pid))
		k.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
		return k.Run()
	}
	c.WaitDelay = 3 * time.Second
}
