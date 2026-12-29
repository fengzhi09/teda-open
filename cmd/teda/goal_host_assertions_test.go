//go:build !windows

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"teda/internal/backendlaunch"
	"teda/internal/uiprotocol"
)

// newAssertionPlanFixture 构造已登记执行服务路径的合成环境：预览返回唯一可用编程组合，
// start 只在携带非空当前提议断言时返回成功，便于核对断言确实进入 ui.goals.start。
func newAssertionPlanFixture(t *testing.T) (*goalHost, *goalMockServer, *int, backendlaunch.ManagedPaths, uiprotocol.CapabilitiesOut) {
	t.Helper()
	_, root, paths := setupIsolatedGoalEnv(t)
	srv := newGoalMockServer(t, "b-reg-assert")
	srv.previewFunc = func(args uiprotocol.GoalsPreviewArgs) (uiprotocol.GoalsPreviewOut, *uiprotocol.Problem) {
		return registeredPreviewOut(paths, args.Draft), nil
	}
	startCalls := 0
	srv.startFunc = func(args uiprotocol.GoalsStartArgs) (uiprotocol.GoalsStartOut, *uiprotocol.Problem) {
		startCalls++
		if !args.Confirmed || len(args.Assertions) == 0 {
			return uiprotocol.GoalsStartOut{}, &uiprotocol.Problem{Code: uiprotocol.CodeInvalidArgument, Message: "expected confirmed assertions"}
		}
		return uiprotocol.GoalsStartOut{
			CommandID: args.CommandID, TopicID: "top-assert-1", GoalID: "goal-assert-1", TaskID: "task-assert-1",
			SuiteID: args.SuiteID, SuiteRevision: args.SuiteRevision,
			Workspace: &uiprotocol.WorkspaceIdentityOut{WorkspaceID: paths.WorkspaceID, Label: "sample-app", Status: uiprotocol.WorkspaceStatusExplicit},
		}, nil
	}
	caps := uiprotocol.CapabilitiesOut{
		Base:      uiprotocol.Base{InstanceID: "b-reg-assert"},
		Workspace: &uiprotocol.WorkspaceIdentityOut{WorkspaceID: paths.WorkspaceID, Label: "sample-app", Status: uiprotocol.WorkspaceStatusExplicit, ConfigRevision: "cfg-rev-101"},
		Tasks:     uiprotocol.TasksCapabilities{ExecutionAvailable: true, Mode: uiprotocol.TaskModePersistent},
	}
	host := newGoalHost(srv.client(t), caps, root, "mcode")
	return host, srv, &startCalls, paths, caps
}

// TestGoalHostStartRejectsTamperedPlanStartAssertions 核对用户确认界面中的启动断言被篡改（改文本、
// 改路径、追加或清空）或提议断言被替换时，Start 必须在任何副作用前拒绝，且绝不调用 ui.goals.start。
func TestGoalHostStartRejectsTamperedPlanStartAssertions(t *testing.T) {
	host, _, startCalls, _, _ := newAssertionPlanFixture(t)
	plan, err := host.Plan(context.Background(), sampleCodingOffer())
	if err != nil || !plan.Ready {
		t.Fatalf("Plan: ready=%v err=%v gaps=%v", plan.Ready, err, plan.Gaps)
	}

	cases := []struct {
		name   string
		mutate func(*goalPlan)
	}{
		{"改断言文本", func(p *goalPlan) { p.StartArgs.Assertions[0].Text = "/tampered" }},
		{"改断言路径", func(p *goalPlan) { p.StartArgs.Assertions[0].Path = "OTHER.md" }},
		{"追加断言", func(p *goalPlan) {
			p.StartArgs.Assertions = append(p.StartArgs.Assertions, uiprotocol.ChatGoalAssertion{
				Kind: uiprotocol.ChatGoalAssertionFileContains, Path: "extra.md", Text: "extra",
			})
		}},
		{"清空断言", func(p *goalPlan) { p.StartArgs.Assertions = nil }},
		{"替换提议断言", func(p *goalPlan) { p.Offer.Assertions[0].Text = "/other" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tampered := plan
			tampered.StartArgs = cloneGoalsStartArgs(plan.StartArgs)
			tampered.Offer = cloneChatGoalOffer(plan.Offer)
			tc.mutate(&tampered)
			if _, err := host.Start(context.Background(), tampered, "cmd-tamper-assert-"+strings.ReplaceAll(tc.name, " ", "-")); err == nil {
				t.Fatalf("篡改场景 %q 必须被拒绝", tc.name)
			}
			if *startCalls != 0 {
				t.Fatalf("篡改场景 %q 不得调用 ui.goals.start，实际 %d", tc.name, *startCalls)
			}
		})
	}
}

// TestGoalHostStartReplayRejectsChangedRecordedAssertions 核对同一 command_id 的恢复重放绑定原断言：
// 原命令记录中的断言被改动后，重放必须拒绝，且绝不把新断言发给执行服务。
func TestGoalHostStartReplayRejectsChangedRecordedAssertions(t *testing.T) {
	host, _, startCalls, _, _ := newAssertionPlanFixture(t)
	plan, err := host.Plan(context.Background(), sampleCodingOffer())
	if err != nil || !plan.Ready {
		t.Fatalf("Plan: ready=%v err=%v gaps=%v", plan.Ready, err, plan.Gaps)
	}
	const cmdID = "cmd-replay-assert-1"
	if _, err := host.Start(context.Background(), plan, cmdID); err != nil {
		t.Fatalf("首次 Start: %v", err)
	}
	if *startCalls != 1 {
		t.Fatalf("首次 Start 应恰好调用一次 ui.goals.start，实际 %d", *startCalls)
	}

	host.mu.Lock()
	rec := host.commands[cmdID]
	if rec == nil || rec.startArgs == nil || len(rec.startArgs.Assertions) != 1 {
		host.mu.Unlock()
		t.Fatalf("命令记录缺少已派发断言：%+v", rec)
	}
	rec.startArgs.Assertions[0].Text = "/tampered-record"
	host.mu.Unlock()

	if _, err := host.Start(context.Background(), plan, cmdID); err == nil ||
		!strings.Contains(err.Error(), "原命令的核验断言与确认快照不一致") {
		t.Fatalf("断言被改动的同 command_id 重放必须被拒绝，实际 err=%v", err)
	}
	if *startCalls != 1 {
		t.Fatalf("拒绝重放不得再次调用 ui.goals.start，实际 %d", *startCalls)
	}
}

// TestGoalHostStartRejectsRecordAssertionMismatch 核对记录内部不变量：启动入参断言必须与提议转换结果
// 完全一致；任一侧被改动都在派发前被拒绝。
func TestGoalHostStartRejectsRecordAssertionMismatch(t *testing.T) {
	host, _, startCalls, _, _ := newAssertionPlanFixture(t)
	plan, err := host.Plan(context.Background(), sampleCodingOffer())
	if err != nil || !plan.Ready {
		t.Fatalf("Plan: ready=%v err=%v gaps=%v", plan.Ready, err, plan.Gaps)
	}
	host.mu.Lock()
	rec := host.plans[plan.PlanDigest]
	rec.assertions = cloneAcceptanceAssertions(rec.assertions)
	rec.assertions[0].Text = "/changed-record"
	host.plans[plan.PlanDigest] = rec
	host.mu.Unlock()

	if _, err := host.Start(context.Background(), plan, "cmd-record-mismatch-1"); err == nil ||
		!strings.Contains(err.Error(), "启动断言与提议快照不一致") {
		t.Fatalf("记录断言与启动入参不一致必须被拒绝，实际 err=%v", err)
	}
	if *startCalls != 0 {
		t.Fatalf("记录断言不一致不得调用 ui.goals.start，实际 %d", *startCalls)
	}
}

// TestGoalAssertionConversionsPreserveJSONAndDeepCopy 核对协议 DTO 与受管验收断言双向转换保持完全相同的
// JSON 字段与数据，且不共享 JSONPath 与 RawMessage 底层数组，确保旧摘要与重放语义不变。
func TestGoalAssertionConversionsPreserveJSONAndDeepCopy(t *testing.T) {
	origin := []uiprotocol.ChatGoalAssertion{{
		Kind: uiprotocol.ChatGoalAssertionJSONEquals, Name: "版本", Path: "manifest.json",
		JSONPath: []string{"meta", "version"}, Value: json.RawMessage(`{"x":1}`),
	}}
	managed := acceptanceAssertionsFromChat(origin)
	rawProtocol, err := json.Marshal(origin)
	if err != nil {
		t.Fatal(err)
	}
	rawManaged, err := json.Marshal(managed)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(rawProtocol, rawManaged) {
		t.Fatalf("协议 DTO 与受管断言 JSON 必须完全一致：protocol=%s managed=%s", rawProtocol, rawManaged)
	}
	managed[0].JSONPath[0] = "mutated"
	managed[0].Value[0] = '['
	if origin[0].JSONPath[0] != "meta" || origin[0].Value[0] != '{' {
		t.Fatalf("转换不得与原值共享底层数据：origin=%+v", origin[0])
	}

	back := chatGoalAssertionsFromAcceptance([]backendlaunch.AcceptanceAssertion{{
		Kind: uiprotocol.ChatGoalAssertionJSONEquals, Name: "版本", Path: "manifest.json",
		JSONPath: []string{"meta", "version"}, Value: json.RawMessage(`{"x":1}`),
	}})
	if !equalChatGoalAssertionLists(back, origin) {
		t.Fatalf("双向转换不得改变断言数据：got=%+v want=%+v", back, origin)
	}
	back[0].JSONPath[0] = "mutated"
	back[0].Value[0] = '['
	if origin[0].JSONPath[0] != "meta" || origin[0].Value[0] != '{' {
		t.Fatalf("反向转换不得与原值共享底层数据：origin=%+v", origin[0])
	}
}

// TestCloneGoalsStartArgsDeepCopiesAssertions 核对启动入参深拷贝会复制 JSONPath 与原始 JSON 值，
// 避免恢复/重放副本与原计划共享底屽数据后被界面或并发流程改动。
func TestCloneGoalsStartArgsDeepCopiesAssertions(t *testing.T) {
	src := uiprotocol.GoalsStartArgs{
		Assertions: []uiprotocol.ChatGoalAssertion{{
			Kind: uiprotocol.ChatGoalAssertionJSONEquals, Name: "版本", Path: "manifest.json",
			JSONPath: []string{"meta", "version"}, Value: json.RawMessage(`{"x":1}`),
		}},
	}
	cp := cloneGoalsStartArgs(src)
	cp.Assertions[0].JSONPath[0] = "mutated"
	cp.Assertions[0].Value[0] = '['
	if src.Assertions[0].JSONPath[0] != "meta" || src.Assertions[0].Value[0] != '{' {
		t.Fatalf("深拷贝不得共享断言底层数据：src=%+v", src.Assertions[0])
	}
	if equalChatGoalAssertionLists(src.Assertions, cp.Assertions) {
		t.Fatal("改动副本后不应再与原断言相等")
	}
}
