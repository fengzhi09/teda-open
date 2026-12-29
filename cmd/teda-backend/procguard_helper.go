package main

import (
	"errors"
	"fmt"
	"io"
	"os"

	"teda/internal/conversation"
)

func isProcGuardHelperInvocation(argv []string) bool {
	return len(argv) > 0 && argv[0] == conversation.ProcGuardHelperSubcommand
}

// runProcGuardHelperMain 以完全独立的子命令路径运行受管顾问进程树看护 helper，
// 不加载后台配置、不读取 TEDA_BACKEND_TOKEN、不打开工作区或托管任务运行时。
func runProcGuardHelperMain(args []string, stderr io.Writer) int {
	err := conversation.RunProcGuardHelper(args)
	if err == nil {
		return 0
	}
	if errors.Is(err, conversation.ErrProcGuardHelperUnconfirmed) {
		return conversation.ProcGuardHelperExitUnconfirmed
	}
	if stderr != nil {
		fmt.Fprintln(stderr, "teda-backend: "+err.Error())
	}
	return 1
}

// registerBackendProcGuardHelper 仅在真实 teda-backend 进程 main() 入口登记独立 helper 路径；
// 校验失败时保持未登记并由 conversation 层如实标明能力未核实，绝不降级使用未核验入口。
func registerBackendProcGuardHelper() {
	exe, err := os.Executable()
	if err != nil || exe == "" {
		return
	}
	_ = conversation.RegisterDefaultProcGuardHelper(conversation.ProcGuardHelperConfig{
		Executable: exe,
		Args:       []string{conversation.ProcGuardHelperSubcommand},
	})
}
