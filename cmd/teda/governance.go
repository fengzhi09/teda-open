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
	"strings"
	"syscall"
	"time"

	"teda/internal/backendlaunch"
	"teda/internal/governance"
	"teda/internal/l2config"
	"teda/internal/l3model"
	"teda/internal/uiclient"
)

const governanceUsage = `teda governance watch --dir DIR --workspace ID --project REF --prompt-dir DIR --target coding-execute --allow-cross-task --allow-model --max-model-calls N
  可选 --once 或 --interval D、--batch-size N、--batch-wait D、--timeout D、--backend-config PATH、--model-config PATH
  私有反馈需 --observe-feedback。停止的反馈来源需 --observe-feedback --rebind-feedback --once。
teda governance watch-status --dir DIR
teda governance withdraw-skill --dir DIR --proposal sha256:SHA256
teda governance enqueue --dir DIR --id ID --prompt-dir DIR --target coding-plan|coding-execute --task TASK --allow-model
  跨任务观察加 --control TASK 或 --task TASK 并明确给出 --allow-cross-task
  可选 --feedback regression|false_positive|false_negative|expected --due-at TIME --timeout 2m
teda governance work --dir DIR --id ID
teda governance show --dir DIR --id ID
teda governance approve|reject|revoke --dir DIR --id ID --proposal SHA256
teda governance authorize-review --dir DIR --id ID --candidate SHA256 --review-task TASK --review-backend-config PATH
teda governance work --dir DIR --id ID --review-task TASK --review-run RUN --apply-id APPLY --review-backend-config PATH
  enqueue 和 work 默认核对当前工程已运行的受管后台，也可显式指定 --backend-config PATH。
  两者使用同一独立 L3 模型配置，可显式指定 --model-config PATH。
  私有候选文件供授权复验使用，治理命令不会将它写入生效角色目录。
`

type governanceRefs []string

func (r *governanceRefs) String() string { return strings.Join(*r, ",") }
func (r *governanceRefs) Set(ref string) error {
	*r = append(*r, ref)
	return nil
}

func runGovernance(args []string) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		fmt.Fprint(os.Stdout, governanceUsage)
		return nil
	}
	command := args[0]
	switch command {
	case "watch", "watch-status", "withdraw-skill":
		return runGovernanceWatch(command, args[1:])
	case "enqueue", "work", "show", "approve", "reject", "revoke", "authorize-review":
	default:
		return errors.New("未知治理命令，请运行 teda governance help")
	}
	flags := newFlagSet("governance " + command)
	dir := flags.String("dir", "", "私有治理状态目录")
	id := flags.String("id", "", "操作编号")
	backendConfig := flags.String("backend-config", "", "源后台的私有连接文件")
	reviewBackend := flags.String("review-backend-config", "", "独立复测后台的私有连接文件")
	modelPath := flags.String("model-config", "", "独立 L3 模型配置")
	promptDir := flags.String("prompt-dir", "", "受信角色 Markdown 目录")
	target := flags.String("target", "", "获准治理的编程角色")
	allowModel := flags.Bool("allow-model", false, "明确许可向所选模型发送限定证据")
	allowCross := flags.Bool("allow-cross-task", false, "授权读取本次列出的多个任务")
	feedback := flags.String("feedback", "", "当前异常或正常回归反馈分类")
	due := flags.String("due-at", "", "最早领取时间，RFC3339")
	timeout := flags.Duration("timeout", 2*time.Minute, "每次领取的时间预算")
	proposal := flags.String("proposal", "", "确认的提案 SHA-256")
	candidate := flags.String("candidate", "", "确认的候选 SHA-256")
	reviewTask := flags.String("review-task", "", "授权的独立复测任务")
	reviewRun := flags.String("review-run", "", "独立复测运行")
	apply := flags.String("apply-id", "", "原独立复测编号")
	var tasks, controls governanceRefs
	flags.Var(&tasks, "task", "获准诊断的任务，可重复")
	flags.Var(&controls, "control", "获准的独立对照任务，可重复")
	helped, err := parseArgs(flags, args[1:])
	if helped || err != nil {
		return err
	}
	if strings.TrimSpace(*dir) == "" || strings.TrimSpace(*id) == "" {
		return errors.New("治理需要 --dir 和 --id")
	}
	if command == "enqueue" && (!*allowModel || (len(tasks)+len(controls) > 1 && !*allowCross)) {
		return errors.New("治理需要显式模型同意与跨任务授权")
	}
	abs, err := filepath.Abs(*dir)
	if err != nil {
		return err
	}
	store, err := governance.Open(abs)
	if err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if command == "show" {
		j, err := store.Read(*id)
		if err != nil {
			return err
		}
		return writeGovernance(store, j)
	}
	update := func(j *governance.Job, beforeCall func(context.Context) error) (*governance.Job, error) {
		if command != "enqueue" && j == nil {
			return nil, errors.New("治理任务不存在")
		}
		if command == "work" && j.Project != "" && (j.State == governance.Queued || j.State == governance.Running) {
			return nil, errors.New("监测观察只能由已授权的监测进程领取")
		}
		switch command {
		case "approve", "reject", "revoke":
			operator, err := user.Current()
			if err != nil {
				return nil, errors.New("无法核对本机人工操作者")
			}
			if command == "revoke" {
				if j.Proposal == "" || *proposal != j.Proposal {
					return nil, errors.New("撤销须绑定原提案摘要")
				}
				j.State, j.Reason = governance.Revoked, operator.Uid
			} else if err := j.Approve(*proposal, operator.Uid, command == "reject"); err != nil {
				return nil, err
			}
			return j, store.Save(j)
		}
		reader, err := governanceReader(ctx, *backendConfig)
		if err != nil {
			return nil, err
		}
		if command != "enqueue" {
			if err := store.RebindWatchSource(ctx, j, &reader); err != nil {
				return nil, err
			}
		}

		var review governance.Reader
		if command == "authorize-review" || (command == "work" && (*reviewTask != "" || *reviewRun != "" || *apply != "")) {
			if *reviewBackend == "" {
				return nil, errors.New("独立复核需要 --review-backend-config")
			}
			review, err = governanceReader(ctx, *reviewBackend)
			if err != nil {
				return nil, err
			}
		}
		if command == "authorize-review" {
			if err := store.CheckCandidate(j); err != nil {
				return nil, err
			}
			if err := j.AuthorizeReview(ctx, reader, review, *reviewTask, *candidate); err != nil {
				return nil, err
			}
			return j, store.Save(j)
		}
		cfg, err := loadGovernanceModel(*modelPath)
		if err != nil {
			return nil, err
		}
		model := governance.Model{Config: cfg.Model, BeforeCall: beforeCall}
		if command == "work" {
			var evidence *governance.Verification
			if *reviewTask != "" || *reviewRun != "" || *apply != "" {
				evidence = &governance.Verification{TaskID: *reviewTask, Run: *reviewRun, ApplyID: *apply}
			}
			return j, j.Work(ctx, store, reader, model, evidence, review)
		}
		if j != nil {
			return nil, errors.New("治理任务编号已登记")
		}
		var dueAt time.Time
		if *due != "" {
			dueAt, err = time.Parse(time.RFC3339, *due)
			if err != nil {
				return nil, errors.New("--due-at 需要 RFC3339 时间")
			}
		}
		j, err = governance.Enqueue(governance.Request{
			ID: *id, Workspace: reader.Workspace, Instance: reader.Instance, PromptDir: *promptDir,
			Target: *target, Tasks: tasks, Controls: controls, Feedback: *feedback, Model: model.Binding(),
			DueAt: dueAt, Budget: *timeout,
		})
		if err != nil {
			return nil, err
		}
		return j, store.Save(j)
	}
	var j *governance.Job
	if command == "enqueue" {
		j, err = store.Do(ctx, *id, func(j *governance.Job) (*governance.Job, error) { return update(j, nil) })
	} else {
		j, err = store.DoMaintenance(ctx, *id, command == "work", update)
	}
	if err != nil {
		return err
	}
	return writeGovernance(store, j)
}

func loadGovernanceModel(path string) (l3model.Config, error) {
	if path != "" {
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
			return l3model.Config{}, errors.New("L3 模型配置须为私有普通文件")
		}
	}
	cfg, err := l3model.Load(l3model.LoadOptions{ConfigPath: path})
	if err == nil && cfg.Mode != l3model.ModeIndependent {
		err = errors.New("治理需要已有的独立 L3 模型")
	}
	return cfg, err
}

func writeGovernance(store governance.Store, j *governance.Job) error {
	out := struct {
		governance.Job
		CandidateFile string `json:"private_candidate_file,omitempty"`
	}{Job: j.Public()}
	if j.Candidate != "" {
		out.CandidateFile = store.CandidatePath(j)
	}
	return json.NewEncoder(os.Stdout).Encode(out)
}

func governanceReader(ctx context.Context, backendConfig string) (governance.Reader, error) {
	var r governance.Reader
	if backendConfig != "" {
		conn, err := l2config.ReadConnection(backendConfig)
		if err != nil {
			return r, err
		}
		if conn.BackendInstanceID == "" {
			return r, errors.New("治理连接须固定已登记后台实例")
		}
		client, err := uiclient.New(uiclient.Config{URL: conn.URL, Token: conn.Token, InstanceID: conn.BackendInstanceID})
		if err != nil {
			return r, err
		}
		caps, err := capabilities(client)
		if err != nil {
			return r, err
		}
		if !caps.Tasks.ExecutionAvailable || caps.Workspace == nil || caps.Workspace.ReadOnly {
			return r, errors.New("治理需要已运行的受管工作区")
		}
		return governance.Reader{Client: client, Workspace: caps.Workspace.WorkspaceID, Instance: caps.InstanceID}, nil
	}
	handle, err := backendlaunch.DiscoverManaged(ctx, backendlaunch.ManagedConnectOptions{})
	if err != nil {
		return r, err
	}
	defer handle.Release()
	return governance.Reader{Client: handle.Client, Workspace: handle.Paths.WorkspaceID, Instance: handle.InstanceID}, nil
}
