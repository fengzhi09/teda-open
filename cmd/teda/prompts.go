package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"time"

	"teda/internal/promptadmin"
	"teda/internal/roleprompt"
)

// runPrompts 只读预览角色提示词快照，或以 --admin 启动本机管理页面。
func runPrompts(args []string) error {
	set := newFlagSet("prompts")
	dir := set.String("dir", "", "已受信任的提示词目录")
	role := set.String("role", "", "角色名，与 --admin 互斥")
	admin := set.Bool("admin", false, "启动本机管理员编辑器，地址打印在终端")
	port := set.Int("port", 0, "管理员编辑器使用的 127.0.0.1 端口，0 表示随机")
	samples := set.String("eval-samples", "", "受信的本机评测样本 JSON 文件")
	model := set.String("eval-model-config", "", "受信的本机回环模型 JSON 配置文件")
	maxCases := set.Int("eval-max-cases", 0, "评测样本数上限，1 至 20")
	timeout := set.Int("eval-timeout", 0, "单次对照评测总时限（秒），1 至 300")
	done, err := parseArgs(set, args)
	if done {
		fmt.Println("  teda prompts --admin --dir DIR --eval-samples CASES.json --eval-model-config MODEL.json --eval-max-cases N --eval-timeout SECONDS")
		return nil
	}
	if err != nil {
		return err
	}
	if *dir == "" {
		return fmt.Errorf("prompts 缺少 --dir，输入 teda help 查看用法")
	}
	if *admin && *role != "" {
		return fmt.Errorf("prompts --admin 与 --role 互斥，输入 teda help 查看用法")
	}
	var evalRequested bool
	set.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "eval-samples", "eval-model-config", "eval-max-cases", "eval-timeout":
			evalRequested = true
		}
	})
	if evalRequested && (!*admin || *samples == "" || *model == "" || *maxCases < 1 || *maxCases > 20 || *timeout < 1 || *timeout > 300) {
		return fmt.Errorf("评测需要 --admin、--eval-samples、--eval-model-config、--eval-max-cases（1 至 20）和 --eval-timeout（1 至 300 秒）")
	}
	if !*admin {
		if *role == "" {
			return fmt.Errorf("prompts 缺少 --role，输入 teda help 查看用法")
		}
		if *port != 0 {
			return fmt.Errorf("prompts --port 仅用于 --admin，输入 teda help 查看用法")
		}
		snap, err := roleprompt.Load(*dir, *role)
		if err != nil {
			return err
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetEscapeHTML(false)
		return enc.Encode(snap)
	}
	if *port < 0 || *port > 65535 {
		return fmt.Errorf("prompts --port 须在 0 到 65535 之间，输入 teda help 查看用法")
	}
	// Lstat 不跟随链接，因此目录自身是符号链接时同样被拒绝，避免编辑落到别处。
	if info, err := os.Lstat(*dir); err != nil || !info.IsDir() {
		return fmt.Errorf("prompts --dir 须是现有目录且不能是符号链接，输入 teda help 查看用法")
	}
	var evaluation *promptadmin.Evaluation
	if evalRequested {
		evaluation, err = promptadmin.LoadEvaluation(*samples, *model, *maxCases, time.Duration(*timeout)*time.Second)
		if err != nil {
			return err
		}
	}
	return promptadmin.Run(*dir, *port, os.Stdout, evaluation)
}
