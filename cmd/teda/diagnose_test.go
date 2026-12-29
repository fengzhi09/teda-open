package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

const testToken = "testtoken-000000"

// fakeBackend 用 httptest 冒充独立后台，按合同回放诊断所需的函数并记录调用顺序。
type fakeBackend struct {
	mu     sync.Mutex
	calls  []string
	submit uiprotocol.DiagnosisSubmitArgs
	server *httptest.Server
}

func newFakeBackend(t *testing.T) (*fakeBackend, *uiclient.Client) {
	t.Helper()
	f := &fakeBackend{}
	f.server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.server.Close)
	client, err := uiclient.New(uiclient.Config{URL: f.server.URL, Token: testToken, InstanceID: "b-fake"})
	if err != nil {
		t.Fatal(err)
	}
	return f, client
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func (f *fakeBackend) problem(w http.ResponseWriter, status int, requestID, code string) {
	writeJSON(w, status, uiprotocol.ErrorResponse{
		APIVersion: uiprotocol.APIVersion, RequestID: requestID, InstanceID: "b-fake",
		Error: uiprotocol.Problem{Code: code, Message: "server detail must never reach the client"},
	})
}

func (f *fakeBackend) serve(w http.ResponseWriter, r *http.Request) {
	var req uiprotocol.Request
	if json.NewDecoder(r.Body).Decode(&req) != nil || req.FuncAuth != testToken {
		f.problem(w, http.StatusUnauthorized, "", uiprotocol.CodeUnauthenticated)
		return
	}
	var common struct {
		RequestID string `json:"request_id"`
	}
	_ = json.Unmarshal(req.FuncArgs, &common)
	f.mu.Lock()
	f.calls = append(f.calls, req.FuncName)
	f.mu.Unlock()
	base := func() uiprotocol.Base {
		return uiprotocol.Base{APIVersion: uiprotocol.APIVersion, RequestID: common.RequestID, InstanceID: "b-fake"}
	}
	switch req.FuncName {
	case uiprotocol.FuncCapabilitiesGet:
		writeJSON(w, http.StatusOK, struct {
			uiprotocol.Base
			Semantic uiprotocol.SemanticCapabilities `json:"semantic"`
		}{base(), uiprotocol.SemanticCapabilities{ModelConfigured: true}})
	case uiprotocol.FuncSessionOpen:
		var args uiprotocol.SessionOpenArgs
		_ = uiprotocol.DecodeStrict(req.FuncArgs, &args)
		if args.SourceRef != "s-1" {
			f.problem(w, http.StatusNotFound, common.RequestID, uiprotocol.CodeNotFound)
			return
		}
		writeJSON(w, http.StatusOK, uiprotocol.SessionOpenOut{Base: base(), SnapshotRef: "snap-1", ContentDigest: "digest-1", TurnNumbers: []int{1, 2}})
	case uiprotocol.FuncDiagnosisLocal:
		var args uiprotocol.DiagnosisLocalArgs
		_ = uiprotocol.DecodeStrict(req.FuncArgs, &args)
		if args.Turn != 0 && args.Turn != 1 && args.Turn != 2 {
			f.problem(w, http.StatusBadRequest, common.RequestID, uiprotocol.CodeInvalidArgument)
			return
		}
		out := uiprotocol.DiagnosisLocalOut{Base: base(), SnapshotRef: "snap-1", ContentDigest: "digest-1", Turn: args.Turn, Summary: "本地摘要\x1b[31m"}
		if args.Turn == 0 {
			out.Findings = []uiprotocol.Finding{{
				Level: "fact", Title: "已观察的结论", Detail: "细节",
				Refs: []uiprotocol.Ref{{Line: 5, Turn: 1, CallID: "call-a"}},
			}}
		}
		writeJSON(w, http.StatusOK, out)
	case uiprotocol.FuncDiagnosisPrepare:
		writeJSON(w, http.StatusOK, uiprotocol.DiagnosisPrepareOut{
			Base: base(), PlanRef: "plan-1", PlanDigest: "digest-plan",
			Destination:      uiprotocol.SemanticDestination{Host: "model.example", Model: "demo"},
			DisplayedRefs:    []uiprotocol.Ref{{Line: 5, Turn: 1, CallID: "call-a"}},
			Scope:            uiprotocol.PlanScope{RefCount: 1, RequestBytes: 120},
			ScopeSummary:     "回合 0，实际发送 1 处证据摘录，共 120 字节。",
			ExpiresInSeconds: 600,
		})
	case uiprotocol.FuncDiagnosisSubmit:
		var args uiprotocol.DiagnosisSubmitArgs
		_ = uiprotocol.DecodeStrict(req.FuncArgs, &args)
		f.mu.Lock()
		f.submit = args
		f.mu.Unlock()
		writeJSON(w, http.StatusOK, uiprotocol.DiagnosisSubmitOut{
			Base: base(), PlanRef: "plan-1", SnapshotRef: "snap-1",
			Findings: []uiprotocol.Finding{{Level: "inference", Title: "推断结论", Refs: []uiprotocol.Ref{{Line: 5, Turn: 1, CallID: "call-a"}}}},
			Summary:  "语义摘要", SentRefs: []uiprotocol.Ref{{Line: 5, Turn: 1, CallID: "call-a"}},
		})
	case uiprotocol.FuncSessionRelease:
		writeJSON(w, http.StatusOK, uiprotocol.SessionReleaseOut{Base: base(), SnapshotRef: "snap-1", Status: "released"})
	default:
		f.problem(w, http.StatusNotFound, common.RequestID, uiprotocol.CodeUnknownFunction)
	}
}

func (f *fakeBackend) recorded() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func modelReady() uiprotocol.CapabilitiesOut {
	return uiprotocol.CapabilitiesOut{Semantic: uiprotocol.SemanticCapabilities{ModelConfigured: true}}
}

func decode(t *testing.T, buf *bytes.Buffer) map[string]json.RawMessage {
	t.Helper()
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(buf.Bytes(), &payload); err != nil {
		t.Fatalf("输出不是 JSON 对象：%v\n%s", err, buf.String())
	}
	return payload
}

func mustJSON(t *testing.T, value any) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func keys(raw json.RawMessage) []string {
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(raw, &fields)
	names := make([]string, 0, len(fields))
	for name := range fields {
		names = append(names, name)
	}
	return names
}

func assertKeys(t *testing.T, raw json.RawMessage, want ...string) {
	t.Helper()
	got := keys(raw)
	sortStrings(got)
	sortStrings(want)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("字段集合 = %v，期望 %v（%s）", got, want, raw)
	}
}

func sortStrings(list []string) {
	for i := 1; i < len(list); i++ {
		for j := i; j > 0 && list[j] < list[j-1]; j-- {
			list[j], list[j-1] = list[j-1], list[j]
		}
	}
}

func TestDiagnoseLocalJSONKeepsReportShapeAndReleases(t *testing.T) {
	f, client := newFakeBackend(t)
	var out bytes.Buffer
	err := diagnose(context.Background(), client, modelReady(), diagnoseRequest{SourceRef: "s-1", AsJSON: true}, &out, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	payload := decode(t, &out)
	assertKeys(t, out.Bytes(), "SnapshotID", "Turn", "Findings", "Summary")
	var findings []map[string]json.RawMessage
	if json.Unmarshal(payload["Findings"], &findings) != nil || len(findings) != 1 {
		t.Fatalf("Findings 不符：%s", payload["Findings"])
	}
	assertKeys(t, mustJSON(t, findings[0]), "Level", "Title", "Detail", "Refs")
	var refs []map[string]json.RawMessage
	_ = json.Unmarshal(findings[0]["Refs"], &refs)
	assertKeys(t, mustJSON(t, refs[0]), "SnapshotID", "Line", "Turn", "CallID")
	if string(payload["SnapshotID"]) != `"digest-1"` || string(findings[0]["Level"]) != `"fact"` {
		t.Fatalf("字段取值不符：%s", out.String())
	}
	if got := f.recorded(); !reflect.DeepEqual(got, []string{"ui.session.open", "ui.diagnosis.local", "ui.session.release"}) {
		t.Fatalf("调用顺序 = %q，未同意模型时不得出现 prepare/submit", got)
	}
}

func TestDiagnoseEmptyFindingsStayArrays(t *testing.T) {
	_, client := newFakeBackend(t)
	var out bytes.Buffer
	if err := diagnose(context.Background(), client, modelReady(), diagnoseRequest{SourceRef: "s-1", Turn: 1, AsJSON: true}, &out, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if payload := decode(t, &out); string(payload["Findings"]) != "[]" {
		t.Fatalf("空结论应输出 []：%s", payload["Findings"])
	}
}

func TestDiagnoseModelPreparesThenSubmitsWithDisplayedRefs(t *testing.T) {
	f, client := newFakeBackend(t)
	var out, planOut bytes.Buffer
	err := diagnose(context.Background(), client, modelReady(), diagnoseRequest{SourceRef: "s-1", UseModel: true, AsJSON: true}, &out, &planOut)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"ui.session.open", "ui.diagnosis.local", "ui.diagnosis.prepare", "ui.diagnosis.submit", "ui.session.release"}
	if got := f.recorded(); !reflect.DeepEqual(got, want) {
		t.Fatalf("调用顺序 = %q，期望 %q", got, want)
	}
	if !f.submit.Consent || f.submit.PlanRef != "plan-1" || f.submit.PlanDigest != "digest-plan" ||
		!reflect.DeepEqual(f.submit.DisplayedRefs, []uiprotocol.Ref{{Line: 5, Turn: 1, CallID: "call-a"}}) {
		t.Fatalf("提交没有沿用准备时的固定计划与已展示证据：%+v", f.submit)
	}
	if !strings.Contains(planOut.String(), "实际发送 1 处证据摘录") || !strings.Contains(planOut.String(), "第 5 行（回合 1）") {
		t.Fatalf("提交前未展示计划与证据：%s", planOut.String())
	}
	payload := decode(t, &out)
	assertKeys(t, out.Bytes(), "local", "semantic")
	var semantic, local reportView
	if err := json.Unmarshal(payload["semantic"], &semantic); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(payload["local"], &local); err != nil {
		t.Fatal(err)
	}
	if len(semantic.Findings) != 1 || semantic.Findings[0].Level != "inference" || len(local.Findings) != 1 || local.Findings[0].Level != "fact" {
		t.Fatalf("模型输出应为 {local, semantic}：%s", out.String())
	}
}

func TestDiagnoseTextOutputAndControlSequenceFiltering(t *testing.T) {
	_, client := newFakeBackend(t)
	var out bytes.Buffer
	if err := diagnose(context.Background(), client, modelReady(), diagnoseRequest{SourceRef: "s-1", UseModel: true}, &out, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	for _, want := range []string{"本地诊断（全快照）", "摘要：本地摘要", "1. [已观察] 已观察的结论", "   细节", "   出处：第 5 行（回合 1）", "语义分析（推断）", "1. [推断] 推断结论"} {
		if !strings.Contains(text, want) {
			t.Fatalf("文本输出缺少 %q：\n%s", want, text)
		}
	}
	if strings.Contains(text, "\x1b") {
		t.Fatal("控制序列进入终端输出")
	}
}

func TestDiagnoseInvalidTurnIsRejectedByBackend(t *testing.T) {
	f, client := newFakeBackend(t)
	var out bytes.Buffer
	err := diagnose(context.Background(), client, modelReady(), diagnoseRequest{SourceRef: "s-1", Turn: 9}, &out, &bytes.Buffer{})
	if err == nil || err.Error() != "未找到第 9 回合（该会话包含回合：1、2）" {
		t.Fatalf("回合非法时的说明不符：%v", err)
	}
	if got := f.recorded(); !reflect.DeepEqual(got, []string{"ui.session.open", "ui.diagnosis.local", "ui.session.release"}) {
		t.Fatalf("非法回合后不应继续调用：%q", got)
	}
}

func TestDiagnoseBackendErrorTextIsSafe(t *testing.T) {
	_, client := newFakeBackend(t)
	err := diagnose(context.Background(), client, modelReady(), diagnoseRequest{SourceRef: "missing-ref"}, &bytes.Buffer{}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "打开会话失败：") || !strings.Contains(err.Error(), "NotFound") {
		t.Fatalf("应给出稳定的打开失败说明：%v", err)
	}
	if strings.Contains(err.Error(), testToken) || strings.Contains(err.Error(), "server detail") {
		t.Fatalf("错误文本泄漏凭据或后台原文：%v", err)
	}
}

func TestFlagRulesRejectBeforeConnecting(t *testing.T) {
	cases := []struct {
		name string
		run  func() error
		want string
	}{
		{"model 未同意", func() error { return runDiagnose([]string{"--session", "x.jsonl", "--model"}) }, "--allow-model"},
		{"显式后台加 session", func() error {
			return runDiagnose([]string{"--session", "x.jsonl", "--backend", "http://127.0.0.1:1", "--model", "--allow-model"})
		}, "--source"},
		{"inspect 显式后台加 session", func() error { return runInspect([]string{"--session", "x.jsonl", "--backend", "http://127.0.0.1:1"}) }, "--source"},
		{"inspect 无后台却给 source", func() error { return runInspect([]string{"--source", "s-1"}) }, "--backend"},
		{"diagnose 缺少会话", func() error { return runDiagnose([]string{"--json"}) }, "--session PATH"},
		{"turn 为负", func() error { return runDiagnose([]string{"--session", "x", "--turn", "-1"}) }, "负数"},
		{"diagnose 多余位置参数", func() error { return runDiagnose([]string{"extra"}) }, "不接受位置参数"},
	}
	for _, tc := range cases {
		if err := tc.run(); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s：期望含 %q 的错误，得到 %v", tc.name, tc.want, err)
		}
	}
}

func TestExplicitConnectionRequiresTokenAndPinsInstance(t *testing.T) {
	t.Setenv("TEDA_BACKEND_TOKEN", "")
	if _, _, err := connectExplicit("http://127.0.0.1:1"); err == nil || !strings.Contains(err.Error(), "TEDA_BACKEND_TOKEN") {
		t.Fatalf("缺少凭据时应拒绝：%v", err)
	}
	f, _ := newFakeBackend(t)
	t.Setenv("TEDA_BACKEND_TOKEN", "wrongtoken-00000")
	if _, _, err := connectExplicit(f.server.URL); err == nil || !strings.Contains(err.Error(), "Unauthenticated") {
		t.Fatalf("凭据错误时应拒绝：%v", err)
	}
	t.Setenv("TEDA_BACKEND_TOKEN", testToken)
	client, caps, err := connectExplicit(f.server.URL)
	if err != nil {
		t.Fatal(err)
	}
	if client.InstanceID() != "b-fake" || caps.InstanceID != "b-fake" {
		t.Fatalf("握手后未固定实例：%q %q", client.InstanceID(), caps.InstanceID)
	}
	if got := f.recorded(); len(got) != 1 || got[0] != uiprotocol.FuncCapabilitiesGet {
		t.Fatalf("调用记录不符：%q", got)
	}
}

func TestSoleInitialSourceRefusesToGuess(t *testing.T) {
	if ref, err := soleInitialSource(uiprotocol.CapabilitiesOut{InitialSourceRefs: []string{"s-1"}}); err != nil || ref != "s-1" {
		t.Fatalf("唯一来源应直接使用：%q %v", ref, err)
	}
	for _, refs := range [][]string{nil, {"s-1", "s-2"}} {
		if _, err := soleInitialSource(uiprotocol.CapabilitiesOut{InitialSourceRefs: refs}); err == nil {
			t.Fatalf("来源为 %q 时不应猜测", refs)
		}
	}
}

// setupNoFallbackGuards 配置一个可连接的显式后台与可记录执行的假后台二进制：
// 任何拒绝或失败路径都不应触碰这两者。
func setupNoFallbackGuards(t *testing.T) (*fakeBackend, string) {
	t.Helper()
	fallback, _ := newFakeBackend(t)
	dir := t.TempDir()
	sentinel := filepath.Join(dir, "spawned")
	bin := filepath.Join(dir, "fake-teda-backend")
	script := fmt.Sprintf("#!/bin/sh\necho spawned > %q\nexit 1\n", sentinel)
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEDA_BACKEND_URL", fallback.server.URL)
	t.Setenv("TEDA_BACKEND_TOKEN", testToken)
	t.Setenv("TEDA_BACKEND_BINARY", bin)
	return fallback, sentinel
}

func assertNoFallbackTriggered(t *testing.T, fallback *fakeBackend, sentinel string) {
	t.Helper()
	if got := fallback.recorded(); len(got) != 0 {
		t.Fatalf("失败或拒绝路径不得回退到 TEDA_BACKEND_URL，实际调用 %q", got)
	}
	if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
		t.Fatalf("失败或拒绝路径不得回退启动自动后台（sentinel stat=%v）", err)
	}
}

func TestWorkCommandRejected(t *testing.T) {
	fallback, sentinel := setupNoFallbackGuards(t)
	secretPath := "/private/synthetic-work-connection.json"
	for _, args := range [][]string{
		{"work"},
		{"work", "--backend-config", secretPath},
	} {
		err := run(args)
		if err == nil || !strings.Contains(err.Error(), "未知命令") || !strings.Contains(err.Error(), "teda help") {
			t.Fatalf("旧 work 命令 %v 应被拒绝并提示帮助，实际 %v", args, err)
		}
		if strings.Contains(err.Error(), secretPath) {
			t.Fatalf("拒绝旧 work 命令时不应回显路径：%v", err)
		}
	}
	assertNoFallbackTriggered(t, fallback, sentinel)
}

func TestChatBackendFlagsMutex(t *testing.T) {
	fallback, sentinel := setupNoFallbackGuards(t)
	mutexCases := [][]string{
		{"--backend-config", "connection.json", "--backend", "http://127.0.0.1:1"},
		{"chat", "--backend-config", "connection.json", "--backend", "http://127.0.0.1:1"},
		{"--backend-config=", "--backend="},
		{"chat", "--backend-config=", "--backend="},
	}
	for _, args := range mutexCases {
		err := run(args)
		if !errors.Is(err, errBackendMutex) {
			t.Fatalf("%v 应因 --backend-config 与 --backend 互斥被拒，实际 %v", args, err)
		}
	}
	for _, args := range [][]string{
		{"--backend-config", ""},
		{"chat", "--backend-config", "   "},
	} {
		err := run(args)
		if err == nil || !strings.Contains(err.Error(), "--backend-config 不能为空") {
			t.Fatalf("%v 空配置路径应被拒绝，实际 %v", args, err)
		}
	}
	assertNoFallbackTriggered(t, fallback, sentinel)
}

func TestConnectBackendConfigPinsInstance(t *testing.T) {
	f, _ := newFakeBackend(t)
	path := filepath.Join(t.TempDir(), "connection.json")
	content := fmt.Sprintf(`{"url":%q,"token":%q,"backend_instance_id":"b-fake"}`, f.server.URL, testToken)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	client, caps, err := connectBackendConfig(path)
	if err != nil {
		t.Fatalf("合法 0600 连接文件应成功连接：%v", err)
	}
	if client.InstanceID() != "b-fake" || caps.InstanceID != "b-fake" {
		t.Fatalf("握手后未固定实例：%q %q", client.InstanceID(), caps.InstanceID)
	}
	if got := f.recorded(); len(got) != 1 || got[0] != uiprotocol.FuncCapabilitiesGet {
		t.Fatalf("调用记录不符：%q", got)
	}
}
