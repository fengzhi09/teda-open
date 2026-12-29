package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"teda/internal/experience"
	"teda/internal/governance"
	"teda/internal/knowledge"
	"teda/internal/l2config"
	"teda/internal/l3model"
	"teda/internal/uiclient"
)

const experienceFileLimit = 64 << 10

func runKnowledgeExperience(args []string) error {
	if len(args) == 0 {
		return errors.New("knowledge experience 需要子命令：bind、propose、publish、grant 或 revoke")
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	ctx, timeout := context.WithTimeout(ctx, 3*time.Minute)
	defer timeout()

	switch args[0] {
	case "bind":
		return bindExperienceTask(ctx, args[1:])
	case "propose":
		return proposeExperience(ctx, args[1:])
	case "publish":
		return publishExperience(ctx, args[1:])
	case "grant":
		set := newFlagSet("knowledge experience grant")
		catalog := set.String("catalog", "", "受信知识目录文件")
		ref := set.String("ref", "", "已审核的经验引用")
		task := set.String("task", "", "另行授权的已登记任务")
		subject := set.String("subject", "", "原私有经验主体")
		purpose := set.String("purpose", "", "原授权用途")
		goal := set.String("confirm-goal", "", "额外确认的跨目标复用目标编号")
		conn := set.String("backend-config", "", "核对跨目标任务和标签的私有 connection.json")
		helped, err := parseArgs(set, args[1:])
		if helped || err != nil {
			return err
		}
		var target *knowledge.ExperienceReuseTarget
		if *goal != "" {
			client, err := connectExperienceBackend(*conn)
			if err != nil {
				return err
			}
			target, err = experience.ReadReuseTarget(ctx, client, *task, *goal)
			if err != nil {
				return err
			}
		}
		receipt, err := knowledge.GrantExperienceWithReceipt(ctx, *catalog, *ref, *task, *subject, *purpose, target)
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(receipt)
	case "revoke":
		set := newFlagSet("knowledge experience revoke")
		catalog := set.String("catalog", "", "受信知识目录文件")
		ref := set.String("ref", "", "要撤回的经验引用")
		task := set.String("task", "", "仅撤销此接收任务的复用授权")
		subject := set.String("subject", "", "复用授权的登记主体")
		purpose := set.String("purpose", "", "复用授权的用途")
		helped, err := parseArgs(set, args[1:])
		if helped || err != nil {
			return err
		}
		if *task != "" {
			receipt, err := knowledge.RevokeExperienceTask(ctx, *catalog, *ref, *task, *subject, *purpose)
			if err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(receipt)
		}
		if *subject != "" || *purpose != "" {
			return errors.New("仅撤销任务授权时必须同时指定 --task、--subject 与 --purpose")
		}
		return knowledge.RevokeExperience(ctx, *catalog, *ref)
	default:
		return errors.New("未知 knowledge experience 子命令")
	}
}

func bindExperienceTask(ctx context.Context, args []string) error {
	flags := newFlagSet("knowledge experience bind")
	catalog := flags.String("catalog", "", "私有目录文件的绝对路径")
	connection := flags.String("backend-config", "", "受管后台的私有 connection.json")
	task := flags.String("task", "", "实际的编码任务编号")
	goal := flags.String("goal", "", "明确授权的当前目标编号")
	subject := flags.String("subject", "", "私有经验接收主体")
	purpose := flags.String("purpose", "coding", "授权读取用途")
	recipient := flags.String("recipient", "", "接收端画像名称")
	tokenEnv := flags.String("token-env", knowledge.DefaultCredentialEnv, "读取凭据的环境变量名")
	helped, err := parseArgs(flags, args)
	if helped || err != nil {
		return err
	}
	client, err := connectExperienceBackend(*connection)
	if err != nil {
		return err
	}
	target, err := experience.ReadCodingRetryTarget(ctx, client, *task, *goal)
	if err != nil {
		return err
	}
	if err := knowledge.BindCodingExperienceTask(ctx, *catalog, *subject, *purpose, *recipient, *tokenEnv, target); err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(target)
}

func proposeExperience(ctx context.Context, args []string) error {
	set := newFlagSet("knowledge experience propose")
	connection := set.String("backend-config", "", "实际执行后台的私有 connection.json")
	task := set.String("task", "", "已结束的源编码任务")
	promptDir := set.String("prompts-dir", "", "受信角色提示词目录")
	modelPath := set.String("model-config", "", "回环地址的独立模型配置")
	output := set.String("out", "", "新建的私有经验候选文件")
	helped, err := parseArgs(set, args)
	if helped || err != nil {
		return err
	}
	if *connection == "" || *promptDir == "" || *modelPath == "" || *output == "" || *task == "" {
		return errors.New("必须设置 --backend-config、--task、--prompts-dir、--model-config 和 --out")
	}
	if _, err := os.Lstat(*output); !errors.Is(err, os.ErrNotExist) {
		return errors.New("候选文件已存在或无法核查")
	}
	modelFile, err := os.Lstat(*modelPath)
	if err != nil || !modelFile.Mode().IsRegular() || modelFile.Mode().Perm()&0o077 != 0 {
		return errors.New("经验提炼要求本机权限为 0600 的显式模型配置")
	}
	cfg, err := l3model.Load(l3model.LoadOptions{ConfigPath: *modelPath})
	if err != nil {
		return err
	}
	model, err := experience.NewLocalModel(cfg)
	if err != nil {
		return err
	}
	client, err := connectExperienceBackend(*connection)
	if err != nil {
		return err
	}
	ev, err := experience.ReadEvidence(ctx, client, *task)
	if err != nil {
		return err
	}
	p, err := experience.Propose(ctx, model, cfg.Model.Model, *promptDir, ev)
	if err != nil {
		return err
	}
	if err := saveExperienceProposal(*output, p); err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]string{"status": p.Status, "proposal_digest": p.Digest()})
}

func publishExperience(ctx context.Context, args []string) error {
	set := newFlagSet("knowledge experience publish")
	connection := set.String("backend-config", "", "源任务和验证样本使用的私有 connection.json")
	path := set.String("proposal", "", "人工审核过的私有候选文件")
	digest := set.String("approve-digest", "", "人工确认的精确候选摘要")
	catalog := set.String("catalog", "", "受信知识目录文件")
	subject := set.String("subject", "", "源任务现有的登记主体")
	purpose := set.String("purpose", "", "现有的阅读用途，如 coding_recovery:profile-ref")
	reviewer := set.String("reviewer", "", "确认材料、做法、适用范围及反例的审核人")
	positive := set.String("positive-task", "", "独立核验做法适用的编码任务")
	negative := set.String("negative-task", "", "独立核验排除条件的编码任务")
	helped, err := parseArgs(set, args)
	if helped || err != nil {
		return err
	}
	if *connection == "" || *path == "" || *digest == "" || *catalog == "" || *subject == "" || *purpose == "" ||
		*reviewer == "" || *positive == "" || *negative == "" {
		return errors.New("发布需要候选、摘要、审核人、两个独立样本、后台连接和现有目录授权")
	}
	p, err := readExperienceProposal(*path)
	if err != nil {
		return err
	}
	if p.Digest() != *digest {
		return errors.New("候选摘要已变化，请重新审核")
	}
	release, err := governance.GuardSkillPublication(ctx, *path, p)
	if err != nil {
		return err
	}
	defer release()
	client, err := connectExperienceBackend(*connection)
	if err != nil {
		return err
	}
	ref, err := experience.Publish(ctx, client, *catalog, *subject, *purpose, *reviewer, *digest, *positive, *negative, p)
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]string{"status": "private_verified", "evidence_ref": ref})
}

func saveExperienceProposal(path string, p experience.Proposal) error {
	body, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	if len(body) > experienceFileLimit {
		return errors.New("私有候选超过文件限额")
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".experience-proposal-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(append(body, '\n'))
	if err := errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	return os.Link(f.Name(), path)
}

func readExperienceProposal(path string) (experience.Proposal, error) {
	var p experience.Proposal
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return p, errors.New("候选必须是本机权限为 0600 的常规文件")
	}
	f, err := os.Open(path)
	if err != nil {
		return p, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, experienceFileLimit+1))
	if err != nil || len(raw) > experienceFileLimit || knowledge.StrictDecode(raw, &p) != nil {
		return p, fmt.Errorf("私有候选文件未通过结构校验")
	}
	return p, nil
}

func connectExperienceBackend(path string) (*uiclient.Client, error) {
	conn, err := l2config.ReadConnection(path)
	if err != nil {
		return nil, err
	}
	if conn.BackendInstanceID == "" {
		return nil, errors.New("经验取证需要已登记的后台实例")
	}
	client, caps, err := connectPinned(conn.URL, conn.Token)
	if err != nil {
		return nil, err
	}
	if conn.BackendInstanceID != caps.InstanceID {
		return nil, errors.New("后台实例与连接文件不一致")
	}
	return client, nil
}
