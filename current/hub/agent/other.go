//go:build !windows

package main

import (
	"os/exec"
	"time"
)

func prepare(c *exec.Cmd) { c.WaitDelay = 3 * time.Second }
