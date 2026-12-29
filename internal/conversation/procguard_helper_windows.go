//go:build windows

package conversation

import (
	"context"
	"errors"
)

func runProcGuardHelperPlatform(_ []string) error {
	return errors.New("Windows 平台由 Job Object 承担进程树回收，不启用 Unix procguard helper")
}

func startSupervisedHostPeerProcess(
	ctx context.Context,
	_ ProcGuardHelperConfig,
	program string,
	args []string,
	dir string,
	env []string,
) (*hostPeerProcess, error) {
	// Windows 直接使用内核 Job Object（KILL_ON_JOB_CLOSE），无需额外 Unix 监督子进程。
	return startHostPeerProcess(ctx, program, args, dir, env)
}
