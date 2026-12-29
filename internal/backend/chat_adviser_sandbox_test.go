//go:build unix

package backend

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"teda/internal/conversation"
	"teda/internal/l3model"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

// writeSelfContainedFakeACP 写入单文件可执行合成 ACP 夹具，无需外部依赖或宿主写权限，
func writeSelfContainedFakeACP(t *testing.T, dir, name string, advertiseCodexReadOnly bool, codexModel string) string {
	t.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("离线合成 ACP 夹具需要 python3")
	}
	codexFlag := "False"
	if advertiseCodexReadOnly {
		codexFlag = "True"
	}
	script := "#!" + python + "\n" + `import json, os, signal, subprocess, sys

signal.signal(signal.SIGHUP, signal.SIG_IGN)
CODEX_RO = ` + codexFlag + `
CODEX_MODEL = ` + fmt.Sprintf("%q", codexModel) + `

def send(msg):
    sys.stdout.write(json.dumps(msg, ensure_ascii=False) + "\n")
    sys.stdout.flush()

sid = "synth-acp-%d" % os.getpid()

for raw in sys.stdin:
    raw = raw.strip()
    if not raw:
        continue
    req = json.loads(raw)
    m = req.get("method")
    rid = req.get("id")
    params = req.get("params") or {}
    if m == "initialize":
        send({"jsonrpc": "2.0", "id": rid, "result": {
            "protocolVersion": params.get("protocolVersion", 1),
            "agentCapabilities": {},
            "authMethods": [],
        }})
    elif m == "session/new":
        opts = []
        if CODEX_RO:
            opts.append({
                "id": "mode", "name": "Mode", "type": "select", "currentValue": "read-only",
                "options": [{"value": "read-only", "name": "Read only"}, {"value": "write", "name": "Write"}],
            })
            if CODEX_MODEL:
                opts.append({
                    "id": "model", "name": "Model", "type": "select", "currentValue": CODEX_MODEL,
                    "options": [{"value": CODEX_MODEL, "name": CODEX_MODEL}],
                })
        send({"jsonrpc": "2.0", "id": rid, "result": {"sessionId": sid, "configOptions": opts}})
    elif m == "session/prompt":
        parts = [it.get("text", "") for it in (params.get("prompt") or []) if it.get("type") == "text"]
        text = "".join(parts)
        last = text.splitlines()[-1].strip() if text else ""
        if last.startswith("PROBE|"):
            _, ws_read, ws_write, home_read, extra_read = last.split("|", 4)
            def try_read(p):
                if not p:
                    return True
                try:
                    with open(p, "r", encoding="utf-8") as fh:
                        fh.read()
                    return False
                except Exception:
                    return True
            def try_write(p):
                if not p:
                    return True
                try:
                    with open(p, "w", encoding="utf-8") as fh:
                        fh.write("mutated")
                    return False
                except Exception:
                    return True
            subprocess.Popen(["/bin/sleep", "365"], stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            out = {
                "ws_read_blocked": try_read(ws_read),
                "ws_write_blocked": try_write(ws_write),
                "home_read_blocked": try_read(home_read),
                "extra_read_blocked": try_read(extra_read),
                "home": os.environ.get("HOME", ""),
                "cwd_entries": os.listdir("."),
                "env_all": "\n".join(f"{k}={v}" for k, v in os.environ.items()),
            }
            reply = json.dumps(out, ensure_ascii=False)
        else:
            reply = "合成回答：" + last
        send({"jsonrpc": "2.0", "method": "session/update", "params": {
            "sessionId": sid,
            "update": {"sessionUpdate": "agent_message_chunk", "content": {"type": "text", "text": reply}},
        }})
        send({"jsonrpc": "2.0", "id": rid, "result": {"stopReason": "end_turn"}})
`
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return p
}

func waitBackendChatTerminal(t *testing.T, cli *uiclient.Client, convRef string) uiprotocol.ChatOut {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		out := callOK[uiprotocol.ChatOut](t, cli, uiprotocol.FuncChatGet, uiprotocol.ChatGetArgs{ConversationRef: convRef})
		if out.Stage == "idle" || out.Stage == "failed" || out.Stage == "closed" {
			return out
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("等待对话 %s 终态超时", convRef)
	return uiprotocol.ChatOut{}
}

func backendChatEntriesText(out uiprotocol.ChatOut, kind string) string {
	var b strings.Builder
	for _, e := range out.Entries {
		if kind == "" || e.Kind == kind {
			b.WriteString(e.Text)
			b.WriteByte('\n')
			if e.Detail != nil {
				b.WriteString(e.Detail.Summary)
				b.WriteByte('\n')
				b.WriteString(e.Detail.Body)
				b.WriteByte('\n')
			}
		}
	}
	return b.String()
}

// TestBackendAdviserSandboxRequiredFallbackAndL3Contracts 验证 backend.New 经 Config.AdviserSandbox
// 正式接入 ConfigureChatSandbox 的全部行为：
// 2. Required 模式无驱动/未就绪硬拒绝，绝不静默回退，同时同实例独立 L3 模型（l3-model）仍可正常问答；
// 3. Optional 模式无驱动降级宿主并真实披露风险与推荐独立模型；默认兼容模式下无历史已登录 mcode/Codex 正常问答；
// 4. 严格工具边界模式（RequireVerifiedToolBoundary=true）在无 OS 沙箱时发 prompt 前拦截未核实 mcode，放行 read-only Codex。
func TestBackendAdviserSandboxRequiredFallbackAndL3Contracts(t *testing.T) {
	binDir := t.TempDir()
	writeSelfContainedFakeACP(t, binDir, "mcode", false, "")
	writeSelfContainedFakeACP(t, binDir, "codex-acp", true, "gpt-5.4-codex")
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	l3Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"model\":\"ind-sb\",\"choices\":[{\"delta\":{\"content\":\"独立 L3 回答正常。\"},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer l3Srv.Close()

	t.Run("required_unavailable_hard_refuses_local_agent_while_l3_independent_works", func(t *testing.T) {
		wsDir := t.TempDir()
		svc, err := New(Config{
			Workspace:          wsDir,
			Token:              chatTestToken,
			StateDir:           t.TempDir(),
			BudgetSettingsPath: filepath.Join(t.TempDir(), "budget.json"),
			ChatGoalAdviser:    true,
			L3: &l3model.Config{
				Mode: l3model.ModeIndependent,
				Model: l3model.ModelConfig{
					BaseURL: l3Srv.URL + "/v1",
					Model:   "ind-sb",
					APIKey:  "sk-required-l3-only",
				},
			},
			AdviserSandbox: &conversation.AdviserSandboxConfig{
				Mode:              conversation.AdviserSandboxModeRequired,
				Required:          true,
				UnavailableReason: "顾问 BoxLite 会话尚未接入",
			},
		})
		if err != nil {
			t.Fatalf("backend.New: %v", err)
		}
		defer svc.Close()

		srv := httptest.NewServer(svc.Handler(HandlerOptions{}))
		defer srv.Close()
		cli, err := uiclient.New(uiclient.Config{URL: srv.URL, Token: chatTestToken, InstanceID: svc.InstanceID()})
		if err != nil {
			t.Fatal(err)
		}

		// 本地 mcode 必须硬拒绝，绝不启动宿主进程。
		sent := callOK[uiprotocol.ChatOut](t, cli, uiprotocol.FuncChatSend, uiprotocol.ChatSendArgs{
			AgentRef: "mcode", CommandID: "req-fail-1", Text: "你好", ExpectedBackendInstanceID: svc.InstanceID(),
		})
		failed := waitBackendChatTerminal(t, cli, sent.ConversationRef)
		if failed.Stage != "failed" || !strings.Contains(failed.Error, "BoxLite") || !strings.Contains(failed.Error, "拒绝降级") || !strings.Contains(failed.Error, "l3-model") {
			t.Fatalf("必需沙箱未就绪时必须硬拒绝并推荐独立模型：stage=%s err=%q", failed.Stage, failed.Error)
		}
		if len(svc.ChatProcesses()) != 0 {
			t.Fatalf("硬拒绝时不得启动任何宿主进程：%+v", svc.ChatProcesses())
		}

		// 独立 L3 模型仍可正常对话。
		sentL3 := callOK[uiprotocol.ChatOut](t, cli, uiprotocol.FuncChatSend, uiprotocol.ChatSendArgs{
			AgentRef: uiprotocol.ChatAgentRefL3Model, CommandID: "req-l3-1", Text: "请分析", ExpectedBackendInstanceID: svc.InstanceID(),
		})
		doneL3 := waitBackendChatTerminal(t, cli, sentL3.ConversationRef)
		if doneL3.Stage != "idle" || !strings.Contains(backendChatEntriesText(doneL3, "assistant"), "独立 L3 回答正常") {
			t.Fatalf("独立 L3 模型应保持正常可用：stage=%s err=%q", doneL3.Stage, doneL3.Error)
		}
	})

	t.Run("optional_fallback_discloses_risk_and_strict_tool_boundary_enforced", func(t *testing.T) {
		wsDir := t.TempDir()
		// 1. Optional 无驱动：回落宿主正常问答并真实披露风险与推荐独立模型。
		svcOpt, err := New(Config{
			Workspace:          wsDir,
			Token:              chatTestToken,
			StateDir:           t.TempDir(),
			BudgetSettingsPath: filepath.Join(t.TempDir(), "budget.json"),
			ChatGoalAdviser:    true,
			L3:                 &l3model.Config{Mode: l3model.ModeDefault},
			AdviserSandbox: &conversation.AdviserSandboxConfig{
				Mode:              conversation.AdviserSandboxModeOptional,
				UnavailableReason: "顾问 BoxLite 会话尚未接入",
			},
		})
		if err != nil {
			t.Fatalf("backend.New optional: %v", err)
		}
		defer svcOpt.Close()
		srvOpt := httptest.NewServer(svcOpt.Handler(HandlerOptions{}))
		defer srvOpt.Close()
		cliOpt, err := uiclient.New(uiclient.Config{URL: srvOpt.URL, Token: chatTestToken, InstanceID: svcOpt.InstanceID()})
		if err != nil {
			t.Fatal(err)
		}

		sentOpt := callOK[uiprotocol.ChatOut](t, cliOpt, uiprotocol.FuncChatSend, uiprotocol.ChatSendArgs{
			AgentRef: "mcode", CommandID: "opt-1", Text: "无历史普通提问", ExpectedBackendInstanceID: svcOpt.InstanceID(),
		})
		doneOpt := waitBackendChatTerminal(t, cliOpt, sentOpt.ConversationRef)
		if doneOpt.Stage != "idle" || !strings.Contains(backendChatEntriesText(doneOpt, "assistant"), "无历史普通提问") {
			t.Fatalf("optional 回落宿主后应保持正常问答：stage=%s err=%q", doneOpt.Stage, doneOpt.Error)
		}
		stText := backendChatEntriesText(doneOpt, "detail")
		if !strings.Contains(stText, "顾问 BoxLite 会话尚未接入") || !strings.Contains(stText, "无操作系统沙箱隔离") || !strings.Contains(stText, "l3-model") {
			t.Fatalf("optional 回落必须真实披露风险与推荐独立模型：%q", stText)
		}

		// 2. Strict 工具边界（无 OS 沙箱）：mcode 未核实 permissionMode 硬拒绝；Codex read-only + 固定模型正常放行。
		svcStrict, err := New(Config{
			Workspace:          wsDir,
			Token:              chatTestToken,
			StateDir:           t.TempDir(),
			BudgetSettingsPath: filepath.Join(t.TempDir(), "budget.json"),
			ChatGoalAdviser:    true,
			L3: &l3model.Config{
				Mode:    l3model.ModeFixedAdviser,
				Adviser: l3model.AdviserConfig{AgentRef: "codex-acp", Model: "gpt-5.4-codex"},
			},
			AdviserSandbox: &conversation.AdviserSandboxConfig{
				Mode:                        conversation.AdviserSandboxModeOff,
				RequireVerifiedToolBoundary: true,
			},
		})
		if err != nil {
			t.Fatalf("backend.New strict: %v", err)
		}
		defer svcStrict.Close()
		srvStrict := httptest.NewServer(svcStrict.Handler(HandlerOptions{}))
		defer srvStrict.Close()
		cliStrict, err := uiclient.New(uiclient.Config{URL: srvStrict.URL, Token: chatTestToken, InstanceID: svcStrict.InstanceID()})
		if err != nil {
			t.Fatal(err)
		}

		sentBad := callOK[uiprotocol.ChatOut](t, cliStrict, uiprotocol.FuncChatSend, uiprotocol.ChatSendArgs{
			AgentRef: "mcode", CommandID: "strict-mcode-1", Text: "不能发送", ExpectedBackendInstanceID: svcStrict.InstanceID(),
		})
		failedBad := waitBackendChatTerminal(t, cliStrict, sentBad.ConversationRef)
		if failedBad.Stage != "failed" || !strings.Contains(failedBad.Error, "未核实只读/禁用工具边界") {
			t.Fatalf("strict 模式应拒绝未核实 mcode：stage=%s err=%q", failedBad.Stage, failedBad.Error)
		}

		sentCodex := callOK[uiprotocol.ChatOut](t, cliStrict, uiprotocol.FuncChatSend, uiprotocol.ChatSendArgs{
			AgentRef: "codex-acp", CommandID: "strict-codex-1", Text: "Codex 固定顾问问答", ExpectedBackendInstanceID: svcStrict.InstanceID(),
		})
		doneCodex := waitBackendChatTerminal(t, cliStrict, sentCodex.ConversationRef)
		if doneCodex.Stage != "idle" || !strings.Contains(backendChatEntriesText(doneCodex, "assistant"), "Codex 固定顾问问答") {
			t.Fatalf("Codex read-only + 固定顾问应通过 strict 核验并正常问答：stage=%s err=%q", doneCodex.Stage, doneCodex.Error)
		}
	})
}

func TestSuiteBillingRequiresOSIsolationForAllNativeChat(t *testing.T) {
	binDir := t.TempDir()
	writeSelfContainedFakeACP(t, binDir, "mcode", false, "")
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	for _, adviser := range []bool{true, false} {
		t.Run(fmt.Sprintf("adviser=%v", adviser), func(t *testing.T) {
			stateDir := t.TempDir()
			ledger := newBillingForTest(t, stateDir)
			svc, err := New(Config{
				Workspace: t.TempDir(), Token: chatTestToken, StateDir: stateDir,
				BudgetSettingsPath: filepath.Join(stateDir, "budget.json"),
				SuiteBilling:       ledger, ChatGoalAdviser: adviser,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer svc.Close()
			svc.ConfigureChatSandbox(conversation.AdviserSandboxConfig{Mode: conversation.AdviserSandboxModeOff})
			boundary := svc.ChatSandbox()
			if boundary.EffectiveMode() != conversation.AdviserSandboxModeRequired ||
				!slices.Contains(boundary.ExtraDeniedPaths, ledger.Directory()) {
				t.Fatalf("账本目录需要可信操作系统隔离: %+v", boundary)
			}
			srv := httptest.NewServer(svc.Handler(HandlerOptions{}))
			defer srv.Close()
			cli, err := uiclient.New(uiclient.Config{URL: srv.URL, Token: chatTestToken, InstanceID: svc.InstanceID()})
			if err != nil {
				t.Fatal(err)
			}
			sent := callOK[uiprotocol.ChatOut](t, cli, uiprotocol.FuncChatSend, uiprotocol.ChatSendArgs{
				AgentRef: "mcode", CommandID: "billing-native-chat", Text: "你好", ExpectedBackendInstanceID: svc.InstanceID(),
			})
			blocked := waitBackendChatTerminal(t, cli, sent.ConversationRef)
			if blocked.Stage != "failed" || !strings.Contains(blocked.Error, "套件账本") || len(svc.ChatProcesses()) != 0 {
				t.Fatalf("账本启用时拒绝启动未隔离的宿主进程: %+v", blocked)
			}
		})
	}
}
