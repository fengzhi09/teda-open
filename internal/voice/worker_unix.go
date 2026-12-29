//go:build unix

package voice

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

func configureWorker(cmd *exec.Cmd) {
	cmd.SysProcAttr = workerAttributes()
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
}
