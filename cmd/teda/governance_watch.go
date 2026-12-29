package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"os/user"
	"path/filepath"
	"syscall"
	"time"

	"teda/internal/experience"
	"teda/internal/governance"
)

func runGovernanceWatch(command string, args []string) error {
	flags := newFlagSet("governance " + command)
	dir := flags.String("dir", "", "私有监测和治理状态目录")
	if command != "watch" {
		var digest *string
		if command == "withdraw-skill" {
			digest = flags.String("proposal", "", "确认撤回的私有 Skill 候选摘要")
		}
		helped, err := parseArgs(flags, args)
		if helped || err != nil {
			return err
		}
		if digest != nil {
			if _, err := os.Lstat(*dir); err != nil {
				return errors.New("撤回需要 --dir 指定原私有监测目录")
			}
		}
		store, err := openWatchStore(*dir)
		if err != nil {
			return err
		}
		if digest != nil {
			operator, err := user.Current()
			if err != nil {
				return errors.New("无法核对本机人工操作者")
			}
			ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
			defer cancel()
			task, err := store.WithdrawSkill(ctx, *digest, operator.Uid)
			if err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(task)
		}
		status, err := store.WatchStatus()
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(status)
	}
	var cfg governance.WatchConfig
	flags.StringVar(&cfg.Workspace, "workspace", "", "授权的受管工作区编号")
	flags.StringVar(&cfg.Project, "project", "", "授权的工程登记编号")
	flags.StringVar(&cfg.PromptDir, "prompt-dir", "", "受信的角色 Markdown 目录")
	flags.StringVar(&cfg.Target, "target", "coding-execute", "获准治理的编程角色")
	flags.BoolVar(&cfg.ObserveFeedback, "observe-feedback", false, "授权读取本工程配置的私有反馈事实")
	flags.BoolVar(&cfg.RebindFeedback, "rebind-feedback", false, "重新绑定已经停止的反馈来源，仅用于单次扫描")
	flags.IntVar(&cfg.MaxCalls, "max-model-calls", 0, "该监测目录内累计可领取的模型调用次数")
	flags.IntVar(&cfg.BatchSize, "batch-size", 2, "送给 L5 的批次大小，范围为 2 至 8")
	flags.DurationVar(&cfg.BatchWait, "batch-wait", 5*time.Minute, "等待同批任务的最长时间")
	flags.DurationVar(&cfg.Timeout, "timeout", 2*time.Minute, "一次扫描或单项工作的时间预算")
	allowModel := flags.Bool("allow-model", false, "授权向所选回环模型发送限定证据")
	allowCross := flags.Bool("allow-cross-task", false, "授权合并本工程任务的治理证据")
	backendConfig := flags.String("backend-config", "", "源后台的私有连接文件")
	modelPath := flags.String("model-config", "", "回环地址的独立 L3 模型配置")
	once := flags.Bool("once", false, "执行一次扫描和领取后退出")
	interval := flags.Duration("interval", 30*time.Second, "持续监测的轮询间隔")
	helped, err := parseArgs(flags, args)
	if helped || err != nil {
		return err
	}
	if cfg.RebindFeedback && (!cfg.ObserveFeedback || !*once) {
		return errors.New("重新绑定反馈需要 --observe-feedback 和 --once")
	}
	if !*allowModel || !*allowCross || *interval <= 0 {
		return errors.New("监测需要显式模型同意、跨任务授权和正数轮询间隔")
	}
	local, err := loadGovernanceModel(*modelPath)
	if err != nil {
		return err
	}
	summarizer, err := experience.NewLocalModel(local)
	if err != nil {
		return err
	}
	model := governance.Model{Config: local.Model}
	cfg.Model = model.Binding()
	if err := cfg.Validate(); err != nil {
		return err
	}
	store, err := openWatchStore(*dir)
	if err != nil {
		return err
	}
	if state, err := store.WatchStatus(); err == nil {
		if state.Scope != cfg.WatchScope || cfg.MaxCalls < state.ModelCalls {
			return errors.New("本目录的工程、角色、模型或已使用预算与监测授权不符")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	return pollGovernance(ctx, store, cfg, model, summarizer, *backendConfig, *once, *interval)
}

func pollGovernance(ctx context.Context, store governance.Store, cfg governance.WatchConfig, model governance.Model, summarizer experience.Model, backendConfig string, once bool, interval time.Duration) error {
	encoder := json.NewEncoder(os.Stdout)
	for ctx.Err() == nil {
		reader, err := governanceReader(ctx, backendConfig)
		if err == nil && reader.Workspace != cfg.Workspace {
			return errors.New("运行后台与授权的监测工作区不符")
		}
		if err == nil {
			var state *governance.WatchStatus
			state, err = store.Poll(ctx, reader, cfg, model, summarizer)
			if err == nil && once {
				return encoder.Encode(state)
			}
		}
		if once {
			return err
		}
		if err != nil && ctx.Err() == nil {
			fmt.Fprintln(os.Stderr, "治理监测暂未完成本轮扫描。", err)
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}
	return nil
}

func openWatchStore(dir string) (governance.Store, error) {
	if dir == "" {
		return governance.Store{}, errors.New("监测需要 --dir 指定私有状态目录")
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return governance.Store{}, err
	}
	return governance.Open(dir)
}
