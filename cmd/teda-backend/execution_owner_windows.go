//go:build windows

package main

import "os/exec"

const executionOwnerSupported = false

func detachExecutionOwner(_ *exec.Cmd) {}
