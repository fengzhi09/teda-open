package backend

import (
	"context"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

// newAdviserChatServer 启动带真实离线 ACP 假 mcode 的后台，按 cfg.ChatGoalAdviser / Tasks 测试。
func newAdviserChatServer(t *testing.T, configure func(*Config)) (chatServer, string, string) {
	t.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("离线聊天夹具需要 python3")
	}
	script := `#!/usr/bin/env python3
import json, os, sys

session = "adviser-http-%d" % os.getpid()
FENCE = chr(96) * 3

def send(msg):
    sys.stdout.write(json.dumps(msg, ensure_ascii=False) + "\n")
    sys.stdout.flush()

def chunk(text):
    send({"jsonrpc": "2.0", "method": "session/update", "params": {
        "sessionId": session,
        "update": {"sessionUpdate": "agent_message_chunk", "content": {"type": "text", "text": text}}
    }})

for line in sys.stdin:
    line = line.strip()
    if not line:
        continue
    m = json.loads(line)
    method = m.get("method", "")
    req_id = m.get("id")
    if method == "initialize":
        params = m.get("params") or {}
        send({"jsonrpc": "2.0", "id": req_id, "result": {
            "protocolVersion": params.get("protocolVersion", 1),
            "agentCapabilities": {},
            "agentInfo": {"name": "mcode", "title": "mcode-adviser", "version": "0.1.0"},
            "authMethods": []
        }})
    elif method == "session/new":
        send({"jsonrpc": "2.0", "id": req_id, "result": {"sessionId": session}})
    elif method == "session/prompt":
        parts = []
        for item in m.get("params", {}).get("prompt", []):
            if item.get("type") == "text":
                parts.append(item.get("text", ""))
        text = "".join(parts)
        last = text.splitlines()[-1] if text else ""
        if last == "CONSULT":
            chunk("这是普通中文咨询回答，不会生成目标提议。")
        elif last == "OFFER_V1":
            offer = {
                "title": "登录与交付清单",
                "objective": "补齐登录实现并更新清单引用",
                "constraints": ["不改动已有路由"],
                "acceptance": ["登录入口存在", "交付清单引用真实文件"],
                "steps": ["编写登录入口", "登记交付清单"],
                "dimensions": {"deliverable": "code", "intent": "feature", "stage": "implement", "domain_object": "auth"},
                "assertions": [
                    {"kind": "file_contains", "name": "入口", "path": "src/login.go", "text": "func Login"},
                    {"kind": "file_not_contains", "name": "无占位", "path": "src/login.go", "text": "TODO_REMOVE"},
                    {"kind": "json_equals", "name": "版本", "path": "docs/manifest.json", "json_path": ["meta", "version"], "value": 2},
                    {"kind": "file_refs", "name": "清单引用", "path": "docs/manifest.json", "json_path": ["deliverables", "files"]}
                ]
            }
            raw = json.dumps(offer, ensure_ascii=False)
            chunk("中文方案：我们将先补齐登录入口，再更新交付清单。\n【TEDA_")
            chunk("GOAL_OFFER】\n" + FENCE + "json\n" + raw[:48])
            chunk(raw[48:] + "\n" + FENCE + "\n")
        elif last == "OFFER_V2_REVISE":
            offer = {
                "title": "手机号登录方案",
                "objective": "改为手机号验证码登录，先待用户确认字段",
                "steps": ["确认字段定义", "实现验证码登录"],
                "dimensions": {"deliverable": "code", "intent": "feature"}
            }
            chunk("已按你的补充修改为手机号登录方案，目前暂无可判定断言，请先确认字段。\n【TEDA_GOAL_OFFER】\n" + FENCE + "json\n" +
                  json.dumps(offer, ensure_ascii=False) + "\n" + FENCE + "\n")
        elif last == "MALFORMED":
            chunk("中文说明。\n【TEDA_GOAL_OFFER】\n" + FENCE + "json\n" +
                  '{"title":"越权","objective":"坏","suite_id":"teda/coding","leak_token":"NEVER_LEAK_HISTORY"}' +
                  "\n" + FENCE + "\n")
        elif last == "OLD_WORK_MARKER":
            chunk("旧方案：准备读取 README.md。\n【确认后开工】")
        elif last == "NEGATE":
            chunk("好的，已取消立项建议，我们继续讨论。")
        elif last in ("OFFER_V3", "OFFER_V4"):
            offer = {"title": "生命周期测试-" + last, "objective": "验证消费与关闭失效"}
            chunk("中文方案：" + last + "\n【TEDA_GOAL_OFFER】\n" + FENCE + "json\n" + json.dumps(offer, ensure_ascii=False) + "\n" + FENCE + "\n")
        else:
            chunk("收到：" + last)
        send({"jsonrpc": "2.0", "id": req_id, "result": {"stopReason": "end_turn"}})
`
	bin := t.TempDir()
	scriptPath := filepath.Join(bin, "adviser_mcode.py")
	if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	wrapper := "#!/bin/sh\nexec \"" + python + "\" \"" + scriptPath + "\" \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "mcode"), []byte(wrapper), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	home := t.TempDir()
	xdgData := filepath.Join(home, "data")
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", xdgData)

	ws := filepath.Join(t.TempDir(), "proj")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "README.md"), []byte("orig"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := Config{
		Workspace:          ws,
		WorkspaceLabel:     "demo-adviser",
		Token:              chatTestToken,
		StateDir:           t.TempDir(),
		BudgetSettingsPath: filepath.Join(t.TempDir(), "budget.json"),
	}
	if configure != nil {
		configure(&cfg)
	}
	svc, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Close)
	server := httptest.NewServer(svc.Handler(HandlerOptions{}))
	t.Cleanup(server.Close)
	client, err := uiclient.New(uiclient.Config{URL: server.URL, Token: chatTestToken})
	if err != nil {
		t.Fatal(err)
	}
	return chatServer{client: client, url: server.URL, instance: svc.InstanceID(), service: svc}, ws, xdgData
}

func waitAdviserIdle(t *testing.T, s chatServer, convRef string) uiprotocol.ChatOut {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		out := callOK[uiprotocol.ChatOut](t, s.client, uiprotocol.FuncChatGet, uiprotocol.ChatGetArgs{ConversationRef: convRef})
		if out.Stage == "idle" {
			return out
		}
		if out.Stage == "failed" || out.Stage == "closed" {
			t.Fatalf("等待 idle 时进入异常终态：stage=%s err=%q entries=%+v", out.Stage, out.Error, out.Entries)
		}
		if time.Now().After(deadline) {
			t.Fatalf("等待 idle 超时：stage=%s", out.Stage)
		}
		time.Sleep(15 * time.Millisecond)
	}
}

func TestChatGoalAdviserOffRejectsLegacyWorkMarkerAndOfferID(t *testing.T) {
	s, _, _ := newAdviserChatServer(t, func(c *Config) {
		c.ChatGoalAdviser = false
	})
	start := callOK[uiprotocol.ChatOut](t, s.client, uiprotocol.FuncChatSend, uiprotocol.ChatSendArgs{
		AgentRef: "mcode", CommandID: "legacy-1", Text: "OLD_WORK_MARKER", ExpectedBackendInstanceID: s.instance,
	})
	done := waitAdviserIdle(t, s, start.ConversationRef)
	if done.WorkOfferID != "" || done.GoalOffer != nil {
		t.Fatalf("旧【确认后开工】尾标绝不得生成 WorkOfferID 或 GoalOffer：work=%q goal=%+v", done.WorkOfferID, done.GoalOffer)
	}
	err := s.client.Call(context.Background(), uiprotocol.FuncChatSend, uiprotocol.ChatSendArgs{
		ConversationRef: start.ConversationRef, AgentRef: "mcode", CommandID: "legacy-2",
		Text: "按方案开始", WorkOfferID: "offer-legacy", ExpectedBackendInstanceID: s.instance,
	}, new(uiprotocol.ChatOut))
	if !budgetErrorCode(err, uiprotocol.CodeConflict) {
		t.Fatalf("未开启 ChatGoalAdviser 时携带旧 work_offer_id 也必须返回 Conflict：%v", err)
	}
}
