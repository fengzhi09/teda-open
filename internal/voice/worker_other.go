//go:build !unix

package voice

import "os/exec"

func configureWorker(*exec.Cmd) {}
