package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"teda/internal/backendlaunch"
	"teda/internal/session"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

// 传输期限：打开 90 秒，其余调用沿用客户端默认 100 秒，模型阶段合计 35 秒；任何失败都不重试。
const (
	openTimeout    = 100 * time.Second
	modelTimeout   = 35 * time.Second
	releaseTimeout = 5 * time.Second
)

func runDiagnose(args []string) error {
	set := newFlagSet("diagnose")
	session := set.String("session", "", "会话文件路径（自动模式）")
	backendURL := set.String("backend", "", "已运行后台的地址，例如 http://127.0.0.1:8787")
	source := set.String("source", "", "后台给出的 source_ref，仅配合 --backend")
	turn := set.Int("turn", 0, "只诊断指定回合，0 为全快照")
	asJSON := set.Bool("json", false, "以 JSON 输出")
	useModel := set.Bool("model", false, "请求语义分析")
	allowModel := set.Bool("allow-model", false, "明确同意发送限定证据")
	helped, err := parseArgs(set, args)
	if helped {
		return nil
	}
	if err != nil {
		return err
	}
	// 未同意时在连接任何后台之前拒绝：不产生任何模型请求。
	switch {
	case *useModel && !*allowModel:
		return errors.New("--model 需要同时加 --allow-model 才会发送证据")
	case *turn < 0:
		return errors.New("--turn 不能为负数")
	}
	explicit := strings.TrimSpace(*backendURL)
	var client *uiclient.Client
	var caps uiprotocol.CapabilitiesOut
	if explicit == "" {
		if strings.TrimSpace(*session) == "" {
			return errors.New("diagnose 需要 --session PATH")
		}
		if *source != "" {
			return errors.New("--source 只能与 --backend 一起使用")
		}
		backend, err := backendlaunch.Start(context.Background(), backendlaunch.Options{SessionPath: *session})
		if err != nil {
			return fmt.Errorf("启动后台失败：%w", err)
		}
		defer func() {
			if err := backend.Close(); err != nil {
				fmt.Fprintln(os.Stderr, "提示："+safeText(err.Error()))
			}
		}()
		if client, err = backend.Client(); err != nil {
			return fmt.Errorf("连接后台失败：%w", err)
		}
		if caps, err = capabilities(client); err != nil {
			return err
		}
		if *source, err = soleInitialSource(caps); err != nil {
			return err
		}
	} else {
		switch {
		case strings.TrimSpace(*session) != "":
			return errExplicitWithSession
		case strings.TrimSpace(*source) == "":
			return errors.New("显式连接后台需要 --source REF")
		}
		// 共享后台：本进程只取消自己的调用、释放自己的快照。
		if client, caps, err = connectExplicit(explicit); err != nil {
			return err
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return diagnose(ctx, client, caps, diagnoseRequest{
		SourceRef: *source, Turn: *turn, UseModel: *useModel, AsJSON: *asJSON,
	}, os.Stdout, os.Stderr)
}

// diagnoseRequest 是一次诊断在连接建立后的全部输入。
type diagnoseRequest struct {
	SourceRef string
	Turn      int
	UseModel  bool
	AsJSON    bool
}

// diagnose 经 JSON 调用完成 打开 → 本地诊断 →（准备 → 提交）→ 释放。本进程不读源文件。
func diagnose(ctx context.Context, client *uiclient.Client, caps uiprotocol.CapabilitiesOut, in diagnoseRequest, stdout, stderr io.Writer) error {
	openCtx, cancelOpen := context.WithTimeout(ctx, openTimeout)
	var opened uiprotocol.SessionOpenOut
	err := client.Call(openCtx, uiprotocol.FuncSessionOpen, uiprotocol.SessionOpenArgs{SourceRef: in.SourceRef}, &opened)
	cancelOpen()
	if err != nil {
		return fmt.Errorf("打开会话失败：%w", err)
	}
	defer releaseSnapshot(client, opened.SnapshotRef)

	var local uiprotocol.DiagnosisLocalOut
	err = client.Call(ctx, uiprotocol.FuncDiagnosisLocal,
		uiprotocol.DiagnosisLocalArgs{SnapshotRef: opened.SnapshotRef, Turn: in.Turn}, &local)
	if err != nil {
		if in.Turn > 0 && errorCode(err) == uiprotocol.CodeInvalidArgument {
			return fmt.Errorf("未找到第 %d 回合（该会话包含回合：%s）", in.Turn, turnList(opened.TurnNumbers))
		}
		return fmt.Errorf("本地诊断失败：%w", err)
	}
	var semantic *uiprotocol.DiagnosisSubmitOut
	if in.UseModel {
		if !caps.Semantic.ModelConfigured {
			return errors.New("未配置模型：后台没有读到可用的模型配置")
		}
		out, err := semanticDiagnosis(ctx, client, opened.SnapshotRef, in.Turn, stderr)
		if err != nil {
			return fmt.Errorf("语义分析失败：%w", err)
		}
		semantic = &out
	}
	return renderDiagnosis(stdout, local, semantic, in.AsJSON)
}

// semanticDiagnosis 先取固定计划、把将发送的证据展示给用户，再凭 --allow-model 的同意提交一次。
func semanticDiagnosis(ctx context.Context, client *uiclient.Client, snapshotRef string, turn int, stderr io.Writer) (uiprotocol.DiagnosisSubmitOut, error) {
	var out uiprotocol.DiagnosisSubmitOut
	modelCtx, cancel := context.WithTimeout(ctx, modelTimeout)
	defer cancel()
	var plan uiprotocol.DiagnosisPrepareOut
	err := client.Call(modelCtx, uiprotocol.FuncDiagnosisPrepare,
		uiprotocol.DiagnosisPrepareArgs{SnapshotRef: snapshotRef, Turn: turn}, &plan)
	if err != nil {
		return out, err
	}
	if _, err := fmt.Fprintf(stderr, "模型分析计划：%s；目的地 %s / %s；实际发送 %d 处证据摘录，共 %d 字节。\n",
		safeText(plan.ScopeSummary), safeText(plan.Destination.Host), safeText(plan.Destination.Model),
		plan.Scope.RefCount, plan.Scope.RequestBytes); err != nil {
		return out, errors.New("无法显示模型分析计划，未发送任何内容")
	}
	for i, ref := range plan.DisplayedRefs {
		if _, err := fmt.Fprintf(stderr, "  证据 %d：第 %d 行（回合 %d）\n", i+1, ref.Line, ref.Turn); err != nil {
			return out, errors.New("无法完整显示证据引用，未发送任何内容")
		}
	}
	err = client.Call(modelCtx, uiprotocol.FuncDiagnosisSubmit, uiprotocol.DiagnosisSubmitArgs{
		PlanRef: plan.PlanRef, PlanDigest: plan.PlanDigest, DisplayedRefs: plan.DisplayedRefs, Consent: true,
	}, &out)
	return out, err
}

// releaseSnapshot 只释放本进程打开的快照；结果不影响诊断，也不终止后台。
func releaseSnapshot(client *uiclient.Client, snapshotRef string) {
	if snapshotRef == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), releaseTimeout)
	defer cancel()
	var out uiprotocol.SessionReleaseOut
	_ = client.Call(ctx, uiprotocol.FuncSessionRelease, uiprotocol.SessionReleaseArgs{SnapshotRef: snapshotRef}, &out)
}

// 以下呈现结构保持旧 Report 的 PascalCase 字段，不导入业务内核。
type reportView struct {
	SnapshotID string        `json:"SnapshotID"`
	Turn       int           `json:"Turn"`
	Findings   []findingView `json:"Findings"`
	Summary    string        `json:"Summary"`
}

type findingView struct {
	Level  string    `json:"Level"`
	Title  string    `json:"Title"`
	Detail string    `json:"Detail"`
	Refs   []refView `json:"Refs"`
}

type refView struct {
	SnapshotID string `json:"SnapshotID"`
	Line       int    `json:"Line"`
	Turn       int    `json:"Turn"`
	CallID     string `json:"CallID"`
}

func presentFindings(snapshotID string, findings []uiprotocol.Finding) []findingView {
	out := make([]findingView, 0, len(findings))
	for _, finding := range findings {
		refs := make([]refView, 0, len(finding.Refs))
		for _, ref := range finding.Refs {
			refs = append(refs, refView{SnapshotID: snapshotID, Line: ref.Line, Turn: ref.Turn, CallID: ref.CallID})
		}
		out = append(out, findingView{Level: finding.Level, Title: finding.Title, Detail: finding.Detail, Refs: refs})
	}
	return out
}

func renderDiagnosis(stdout io.Writer, local uiprotocol.DiagnosisLocalOut, semantic *uiprotocol.DiagnosisSubmitOut, asJSON bool) error {
	localView := reportView{
		SnapshotID: local.ContentDigest, Turn: local.Turn,
		Findings: presentFindings(local.ContentDigest, local.Findings), Summary: local.Summary,
	}
	var semanticView *reportView
	if semantic != nil {
		semanticView = &reportView{
			SnapshotID: local.ContentDigest, Turn: semantic.Turn,
			Findings: presentFindings(local.ContentDigest, semantic.Findings), Summary: semantic.Summary,
		}
	}
	if asJSON {
		var payload any = localView
		if semanticView != nil {
			payload = map[string]any{"local": localView, "semantic": *semanticView}
		}
		encoder := json.NewEncoder(stdout)
		encoder.SetIndent("", "  ")
		return encoder.Encode(payload)
	}
	printReport(stdout, "本地诊断", localView)
	if semanticView != nil {
		printReport(stdout, "语义分析（推断）", *semanticView)
	}
	return nil
}

func printReport(out io.Writer, title string, report reportView) {
	scope := "全快照"
	if report.Turn > 0 {
		scope = fmt.Sprintf("第 %d 回合", report.Turn)
	}
	fmt.Fprintf(out, "%s（%s）\n", title, scope)
	if report.Summary != "" {
		fmt.Fprintf(out, "摘要：%s\n", safeText(report.Summary))
	}
	for i, finding := range report.Findings {
		fmt.Fprintf(out, "%d. [%s] %s\n", i+1, levelText(finding.Level), safeText(finding.Title))
		if finding.Detail != "" {
			fmt.Fprintf(out, "   %s\n", safeText(finding.Detail))
		}
		for _, ref := range finding.Refs {
			fmt.Fprintf(out, "   出处：第 %d 行（回合 %d）\n", ref.Line, ref.Turn)
		}
		if len(finding.Refs) == 0 {
			fmt.Fprintln(out, "   出处：无（证据不足）")
		}
	}
}

func levelText(level string) string {
	switch level {
	case "fact":
		return "已观察"
	case "inference":
		return "推断"
	case "gap":
		return "证据不足"
	default:
		return level
	}
}

func turnList(turns []int) string {
	if len(turns) == 0 {
		return "无"
	}
	parts := make([]string, 0, len(turns))
	for _, turn := range turns {
		parts = append(parts, fmt.Sprintf("%d", turn))
	}
	return strings.Join(parts, "、")
}

func errorCode(err error) string {
	var uerr *uiclient.Error
	if errors.As(err, &uerr) {
		return uerr.Code
	}
	return ""
}

// safeText 复用 session 包的终端控制序列过滤，只影响显示，不改变报告内容本身。
// TUI 不经此处依赖 session：本命令不是 UI 边界包。
func safeText(s string) string { return session.SafeText(s) }
