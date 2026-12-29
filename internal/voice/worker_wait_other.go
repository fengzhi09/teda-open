//go:build !linux

package voice

import "os/exec"

func waitWorkerBeforeReap(*exec.Cmd) bool { return false }
