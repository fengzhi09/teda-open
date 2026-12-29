//go:build windows

package backendlaunch

import (
	"os"
	"syscall"
)

func interactionMCPSignals() []os.Signal {
	return []os.Signal{os.Interrupt, syscall.SIGTERM}
}

func signalInteractionMCPTerminate(proc *os.Process) error {
	if proc == nil {
		return nil
	}
	return proc.Kill()
}

func checkInteractionMCPExecutable(info os.FileInfo) bool {
	return info != nil && info.Mode().IsRegular()
}
