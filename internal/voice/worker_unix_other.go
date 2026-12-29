//go:build unix && !linux

package voice

import "syscall"

func workerAttributes() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true}
}
