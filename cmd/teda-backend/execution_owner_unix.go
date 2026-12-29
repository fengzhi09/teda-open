//go:build !windows

package main

import (
	"os/exec"
	"syscall"
)

const executionOwnerSupported = true

func detachExecutionOwner(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}
