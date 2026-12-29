package backend

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

func newDraftQuestionAdviserServer(t *testing.T, configure func(*Config)) (chatServer, string, string, string) {
	t.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("离线聊天夹具需要 python3")
	}
	logPath := filepath.Join(t.TempDir(), "adviser_prompts.jsonl")
	script := `#!/usr/bin/env python3
import json, os, sys, time

session = "dq-adviser-%d" % os.getpid()
FENCE = chr(96) * 3
log_path = os.environ.get("DQ_PROMPT_LOG", "")

def send(msg):
    sys.stdout.write(json.dumps(msg, ensure_ascii=False) + "\n")
    sys.stdout.flush()

def chunk(text):
    send({"jsonrpc": "2.0", "method": "session/update", "params": {
        "sessionId": session,
        "update": {"sessionUpdate": "agent_message_chunk", "content": {"type": "text", "text": text}}
    }})

def log_prompt(text):
    if log_path:
        with open(log_path, "a", encoding="utf-8") as f:
            f.write(json.dumps({"session": session, "text": text}, ensure_ascii=False) + "\n")

in_flight_cancel = False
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
            "agentInfo": {"name": "mcode", "title": "mcode-dq", "version": "0.1.0"},
            "authMethods": []
        }})
    elif method == "session/new":
        send({"jsonrpc": "2.0", "id": req_id, "result": {"sessionId": session}})
    elif method == "session/cancel":
        in_flight_cancel = True
    elif method == "session/prompt":
        parts = []
        for item in m.get("params", {}).get("prompt", []):
            if item.get("type") == "text":
                parts.append(item.get("text", ""))
        text = "".join(parts)
        log_prompt(text)
        last = text.splitlines()[-1] if text else ""
        if "GAME_SINGLE" in text:
            q = {
                "kind": "single",
                "prompt": "首版运行在哪个平台？",
                "purpose": "目标平台决定渲染技术栈与首版实现路径",
                "allow_custom": True,
                "options": [
                    {"id": "web", "label": "Web 浏览器", "description": "打开即玩"},
                    {"id": "desktop", "label": "桌面客户端", "description": "支持本地存档"}
                ]
            }
            raw = json.dumps(q, ensure_ascii=False)
            chunk("制定游戏方案前，请先确认首版运行平台。\n【TEDA_")
            chunk("DRAFT_QUESTION】\n" + FENCE + "json\n" + raw[:40])
            chunk(raw[40:] + "\n" + FENCE + "\n")
        elif "【宿主草稿澄清答复】" in text and "首版运行在哪个平台" in text:
            q2 = {
                "kind": "multi",
                "prompt": "请选择首版原型重点",
                "purpose": "控制第一版范围",
                "allow_custom": True,
                "min_select": 1,
                "max_select": 2,
                "mutually_exclusive": [["solo", "coop"]],
                "options": [
                    {"id": "solo", "label": "单机核心玩法"},
                    {"id": "coop", "label": "联机协作"},
                    {"id": "poster", "label": "成绩海报"},
                    {"id": "minimal", "label": "仅最小可玩验证", "exclusive": True}
                ]
            }
            chunk("已记录平台选择，下面确认首版原型重点。\n【TEDA_DRAFT_QUESTION】\n" + FENCE + "json\n" +
                  json.dumps(q2, ensure_ascii=False) + "\n" + FENCE + "\n")
        elif "【宿主草稿澄清答复】" in text and "请选择首版原型重点" in text:
            offer = {
                "title": "Web 太空射击游戏原型",
                "objective": "实现 Web 浏览器单机核心玩法并附成绩海报",
                "constraints": ["仅做单机首版"],
                "acceptance": ["浏览器可启动并展示成绩海报"],
                "steps": ["实现战斗循环", "实现成绩海报生成"],
                "dimensions": {"deliverable": "code", "intent": "feature", "stage": "implement", "domain_object": "game"}
            }
            chunk("已按你的答复整理完整方案，请在界面确认后再立项。\n【TEDA_GOAL_OFFER】\n" + FENCE + "json\n" +
                  json.dumps(offer, ensure_ascii=False) + "\n" + FENCE + "\n")
        elif "MALICIOUS_SECRET" in text:
            chunk("请填写凭据。\n【TEDA_DRAFT_QUESTION】\n" + FENCE + "json\n" +
                  '{"kind":"secret","prompt":"输入数据库密码 NEVER_LEAK_SECRET","purpose":"连接库"}' +
                  "\n" + FENCE + "\n")
        elif "MALICIOUS_SCORE" in text:
            chunk("请评分。\n【TEDA_DRAFT_QUESTION】\n" + FENCE + "json\n" +
                  '{"kind":"score","prompt":"请打分 NEVER_LEAK_SCORE","purpose":"评估"}' +
                  "\n" + FENCE + "\n")
        elif "MALICIOUS_APPROVAL" in text:
            chunk("请确认授权。\n【TEDA_DRAFT_QUESTION】\n" + FENCE + "json\n" +
                  '{"kind":"single","prompt":"是否批准立即执行写入代码 NEVER_LEAK_APPROVAL","purpose":"开工","options":[{"id":"y","label":"批准"}]}' +
                  "\n" + FENCE + "\n")
        elif "BUDGET_TEXT_Q" in text:
            q3 = {
                "kind": "text",
                "prompt": "请补充客服预算或操作方式",
                "purpose": "确定商品推荐价位与回复方式",
                "min_length": 2,
                "max_length": 300
            }
            chunk("为了定制客服草稿，请补充预算或操作方式。\n【TEDA_DRAFT_QUESTION】\n" + FENCE + "json\n" +
                  json.dumps(q3, ensure_ascii=False) + "\n" + FENCE + "\n")
        elif "【宿主草稿澄清答复】" in text and "客服预算或操作方式" in text:
            chunk("已收到你的多行预算与操作说明，我们继续完善客服草稿。")
        elif "CANCEL_MIDSTREAM" in text:
            chunk("正在整理提问...\n【TEDA_DRAFT_QUESTION】\n" + FENCE + "json\n{\"kind\":\"text\",\"prompt\":\"MIDSTREAM_NEVER_LEAK")
            # 等待对端 session/cancel
            in_flight_cancel = False
            start = time.time()
            while not in_flight_cancel and time.time() - start < 5.0:
                import select
                r, _, _ = select.select([sys.stdin], [], [], 0.02)
                if r:
                    c_line = sys.stdin.readline().strip()
                    if c_line:
                        cm = json.loads(c_line)
                        if cm.get("method") == "session/cancel":
                            in_flight_cancel = True
                            break
            send({"jsonrpc": "2.0", "id": req_id, "result": {"stopReason": "cancelled"}})
            continue
        elif "AFTER_CANCEL" in text:
            chunk("明白，既然取消了预算问题，我们按常规范围继续讨论。")
        else:
            chunk("普通自然语言回复：" + last)
        send({"jsonrpc": "2.0", "id": req_id, "result": {"stopReason": "end_turn"}})
`
	bin := t.TempDir()
	scriptPath := filepath.Join(bin, "dq_adviser_mcode.py")
	if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	wrapper := "#!/bin/sh\nexport DQ_PROMPT_LOG=\"" + logPath + "\"\nexec \"" + python + "\" \"" + scriptPath + "\" \"$@\"\n"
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
		WorkspaceLabel:     "demo-dq",
		Token:              chatTestToken,
		StateDir:           t.TempDir(),
		BudgetSettingsPath: filepath.Join(t.TempDir(), "budget.json"),
		ChatGoalAdviser:    true,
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
	return chatServer{client: client, url: server.URL, instance: svc.InstanceID(), service: svc}, ws, xdgData, logPath
}

func readDQPromptLog(t *testing.T, logPath string) []struct {
	Session string `json:"session"`
	Text    string `json:"text"`
} {
	t.Helper()
	raw, err := os.ReadFile(logPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatal(err)
	}
	var out []struct {
		Session string `json:"session"`
		Text    string `json:"text"`
	}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var item struct {
			Session string `json:"session"`
			Text    string `json:"text"`
		}
		if err := json.Unmarshal([]byte(line), &item); err != nil {
			t.Fatal(err)
		}
		out = append(out, item)
	}
	return out
}

func waitDQIdle(t *testing.T, s chatServer, convRef string, supportsDQ bool) uiprotocol.ChatOut {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		out := callOK[uiprotocol.ChatOut](t, s.client, uiprotocol.FuncChatGet, uiprotocol.ChatGetArgs{
			ConversationRef: convRef, SupportsDraftQuestion: supportsDQ,
		})
		if out.Stage == "idle" {
			return out
		}
		if out.Stage == "failed" || out.Stage == "closed" {
			t.Fatalf("等待 idle 异常终态：stage=%s err=%q entries=%+v", out.Stage, out.Error, out.Entries)
		}
		if time.Now().After(deadline) {
			t.Fatalf("等待 idle 超时：stage=%s", out.Stage)
		}
		time.Sleep(15 * time.Millisecond)
	}
}

// TestChatDraftQuestionEndToEndProtocolSecurityAndGoalGeneration 端到端覆盖：
// 协议兼容（修订 1、未声明修订 2、声明支持修订 2）、恶意数据（凭据/评分/审批/载荷混用/跨会话/滞后/重复）、
// 队列误答防护、超时重试幂等、取消明确、撤回在途提问、误授权防护与提交后回到同一顾问生成正式 GoalOffer。
func TestChatDraftQuestionEndToEndProtocolSecurityAndGoalGeneration(t *testing.T) {
	modes := []struct {
		name      string
		configure func(*Config)
	}{
		{name: "private_adviser", configure: func(c *Config) { c.ChatGoalAdviser = true }},
		{name: "shared_adviser", configure: func(c *Config) { c.Tasks = &TasksConfig{}; c.ChatGoalAdviser = true }},
	}

	for _, tc := range modes {
		t.Run(tc.name, func(t *testing.T) {
			s, ws, xdgData, logPath := newDraftQuestionAdviserServer(t, tc.configure)
			ctx := context.Background()

			// 1. 声明支持的客户端发起需求 -> 产出单选草稿问题。
			start := callOK[uiprotocol.ChatOut](t, s.client, uiprotocol.FuncChatSend, uiprotocol.ChatSendArgs{
				AgentRef: "mcode", CommandID: "c1", Text: "GAME_SINGLE",
				ExpectedBackendInstanceID: s.instance, SupportsDraftQuestion: true,
			})
			convRef := start.ConversationRef
			d1 := waitDQIdle(t, s, convRef, true)
			if d1.DraftQuestion == nil || d1.GoalOffer != nil || d1.WorkOfferID != "" {
				t.Fatalf("应投影 DraftQuestion 且无 GoalOffer/WorkOfferID：dq=%+v go=%+v", d1.DraftQuestion, d1.GoalOffer)
			}
			q1 := d1.DraftQuestion
			if q1.QuestionRevision != 1 || q1.Kind != "single" || q1.KindLabel != "单选" || q1.GoalID != "" || q1.GoalRevision != 0 || len(q1.Options) != 2 {
				t.Fatalf("DraftQuestion 字段不符：%+v", q1)
			}
			for _, e := range d1.Entries {
				if strings.Contains(e.Text, "TEDA_DRAFT_QUESTION") || strings.Contains(e.Text, `"allow_custom"`) {
					t.Fatalf("转录泄漏了草稿提问标记或 JSON：%+v", e)
				}
			}

			// 2. 协议兼容隔离：
			// (a) 旧视图（无 Teda-UI-Revision）调 ui.chat.get 绝不暴露 draft_question，可严格解码为 revision1ChatOut。
			status, rawLegacyGet := postRawRevision(t, s.url, uiprotocol.FuncChatGet,
				`{"api_version":"1","request_id":"r-leg-get","conversation_ref":"`+convRef+`"}`, chatTestToken)
			var legOut revision1ChatOut
			if status != http.StatusOK || uiprotocol.DecodeStrict(rawLegacyGet, &legOut) != nil || strings.Contains(string(rawLegacyGet), `"draft_question"`) {
				t.Fatalf("旧视图 ui.chat.get 不得暴露 draft_question：status=%d raw=%s", status, rawLegacyGet)
			}
			// (b) 旧视图手写 supports_draft_question 或 draft_answer 必须被拒（InvalidArgument）。
			for _, badLegacy := range []struct{ fn, body string }{
				{uiprotocol.FuncChatGet, `{"api_version":"1","request_id":"r-leg-g2","conversation_ref":"` + convRef + `","supports_draft_question":true}`},
				{uiprotocol.FuncChatSend, `{"api_version":"1","request_id":"r-leg-s1","conversation_ref":"` + convRef + `","agent_ref":"mcode","command_id":"leg-1","text":"hi","supports_draft_question":true,"expected_backend_instance_id":"` + s.instance + `"}`},
				{uiprotocol.FuncChatSend, `{"api_version":"1","request_id":"r-leg-s2","conversation_ref":"` + convRef + `","agent_ref":"mcode","command_id":"leg-2","expected_backend_instance_id":"` + s.instance + `","draft_answer":{"question_id":"` + q1.ID + `","question_revision":1,"option_ids":["web"]}}`},
			} {
				st, raw := postRawRevision(t, s.url, badLegacy.fn, badLegacy.body, chatTestToken)
				if st != http.StatusBadRequest || rawProblemCode(t, raw) != uiprotocol.CodeInvalidArgument {
					t.Fatalf("旧视图 %s 携带新字段应报 InvalidArgument：status=%d raw=%s", badLegacy.fn, st, raw)
				}
			}
			// (c) 未声明 supports_draft_question 的修订 2 客户端调 ui.chat.get 也不返回 draft_question。
			undeclaredGet := callOK[uiprotocol.ChatOut](t, s.client, uiprotocol.FuncChatGet, uiprotocol.ChatGetArgs{ConversationRef: convRef})
			if undeclaredGet.DraftQuestion != nil {
				t.Fatalf("未声明 supports_draft_question 的修订 2 客户端不得收到 DraftQuestion：%+v", undeclaredGet.DraftQuestion)
			}
			// (d) 未声明 supports_draft_question 提交 draft_answer 报 InvalidArgument。
			err := s.client.Call(ctx, uiprotocol.FuncChatSend, uiprotocol.ChatSendArgs{
				ConversationRef: convRef, AgentRef: "mcode", CommandID: "no-cap", ExpectedBackendInstanceID: s.instance,
				DraftAnswer: &uiprotocol.ChatDraftAnswer{QuestionID: q1.ID, QuestionRevision: 1, OptionIDs: []string{"web"}},
			}, new(uiprotocol.ChatOut))
			if !budgetErrorCode(err, uiprotocol.CodeInvalidArgument) {
				t.Fatalf("未声明 supports_draft_question 提交 draft_answer 应报 InvalidArgument：%v", err)
			}

			// 3. 队列误答、载荷混用、误授权与滞后/跨会话防护。
			// 队列普通消息误答被拦截。
			err = s.client.Call(ctx, uiprotocol.FuncChatSend, uiprotocol.ChatSendArgs{
				ConversationRef: convRef, AgentRef: "mcode", CommandID: "queue-msg", Text: "还要成绩海报",
				ExpectedBackendInstanceID: s.instance, SupportsDraftQuestion: true,
			}, new(uiprotocol.ChatOut))
			if !budgetErrorCode(err, uiprotocol.CodeConflict) {
				t.Fatalf("待答期间普通消息应报 Conflict 防止队列误答：%v", err)
			}
			// 载荷与正文混用、与 work_offer_id 混用、取消混带选项。
			for _, badArgs := range []uiprotocol.ChatSendArgs{
				{ConversationRef: convRef, AgentRef: "mcode", CommandID: "mix-text", Text: "正文", ExpectedBackendInstanceID: s.instance, SupportsDraftQuestion: true,
					DraftAnswer: &uiprotocol.ChatDraftAnswer{QuestionID: q1.ID, QuestionRevision: 1, OptionIDs: []string{"web"}}},
				{ConversationRef: convRef, AgentRef: "mcode", CommandID: "mix-work", WorkOfferID: "offer-1", ExpectedBackendInstanceID: s.instance, SupportsDraftQuestion: true,
					DraftAnswer: &uiprotocol.ChatDraftAnswer{QuestionID: q1.ID, QuestionRevision: 1, OptionIDs: []string{"web"}}},
				{ConversationRef: convRef, AgentRef: "mcode", CommandID: "mix-cancel", ExpectedBackendInstanceID: s.instance, SupportsDraftQuestion: true,
					DraftAnswer: &uiprotocol.ChatDraftAnswer{QuestionID: q1.ID, QuestionRevision: 1, OptionIDs: []string{"web"}, Cancel: true}},
				{AgentRef: "mcode", CommandID: "no-conv", ExpectedBackendInstanceID: s.instance, SupportsDraftQuestion: true,
					DraftAnswer: &uiprotocol.ChatDraftAnswer{QuestionID: q1.ID, QuestionRevision: 1, OptionIDs: []string{"web"}}},
			} {
				if err := s.client.Call(ctx, uiprotocol.FuncChatSend, badArgs, new(uiprotocol.ChatOut)); !budgetErrorCode(err, uiprotocol.CodeInvalidArgument) {
					t.Fatalf("非法混用载荷 %s 应报 InvalidArgument：%v", badArgs.CommandID, err)
				}
			}
			// 滞后修订号报 RevisionMismatch。
			err = s.client.Call(ctx, uiprotocol.FuncChatSend, uiprotocol.ChatSendArgs{
				ConversationRef: convRef, AgentRef: "mcode", CommandID: "stale-rev", ExpectedBackendInstanceID: s.instance, SupportsDraftQuestion: true,
				DraftAnswer: &uiprotocol.ChatDraftAnswer{QuestionID: q1.ID, QuestionRevision: 99, OptionIDs: []string{"web"}},
			}, new(uiprotocol.ChatOut))
			if !budgetErrorCode(err, uiprotocol.CodeRevisionMismatch) {
				t.Fatalf("滞后修订号应报 RevisionMismatch：%v", err)
			}
			// 跨会话：新建会话 B，尝试用会话 B 回答会话 A 的问题必须报 NotFound，且不影响会话 A。
			otherConv := callOK[uiprotocol.ChatOut](t, s.client, uiprotocol.FuncChatSend, uiprotocol.ChatSendArgs{
				AgentRef: "mcode", CommandID: "other-conv-1", Text: "PLAIN_HELLO",
				ExpectedBackendInstanceID: s.instance, SupportsDraftQuestion: true,
			})
			_ = waitDQIdle(t, s, otherConv.ConversationRef, true)
			err = s.client.Call(ctx, uiprotocol.FuncChatSend, uiprotocol.ChatSendArgs{
				ConversationRef: otherConv.ConversationRef, AgentRef: "mcode", CommandID: "cross-conv-ans",
				ExpectedBackendInstanceID: s.instance, SupportsDraftQuestion: true,
				DraftAnswer: &uiprotocol.ChatDraftAnswer{QuestionID: q1.ID, QuestionRevision: 1, OptionIDs: []string{"web"}},
			}, new(uiprotocol.ChatOut))
			if !budgetErrorCode(err, uiprotocol.CodeNotFound) {
				t.Fatalf("跨会话提交草稿答复应报 NotFound：%v", err)
			}
			// 确认上述全部拦截未增加原会话模型调用次数（总计 2 次：原会话 c1 与会话 B other-conv-1）且原待答问题完好。
			if got := len(readDQPromptLog(t, logPath)); got != 2 {
				t.Fatalf("非法请求不得触发模型调用，期望 2 次实际 %d", got)
			}
			if curQ, ok := s.service.CurrentChatDraftQuestion(convRef); !ok || curQ.ID != q1.ID {
				t.Fatalf("拦截后原草稿问题应完好保留：ok=%v cur=%+v", ok, curQ)
			}

			// 4. 提交单选答复 + 超时重试幂等（同 command_id 同载荷不二次调用模型；换载荷报 Conflict）。
			ans1 := uiprotocol.ChatSendArgs{
				ConversationRef: convRef, AgentRef: "mcode", CommandID: "c2", ExpectedBackendInstanceID: s.instance, SupportsDraftQuestion: true,
				DraftAnswer: &uiprotocol.ChatDraftAnswer{QuestionID: q1.ID, QuestionRevision: 1, OptionIDs: []string{"web"}},
			}
			_ = callOK[uiprotocol.ChatOut](t, s.client, uiprotocol.FuncChatSend, ans1)
			_ = callOK[uiprotocol.ChatOut](t, s.client, uiprotocol.FuncChatSend, ans1)
			tamperedAns1 := ans1
			tamperedAns1.DraftAnswer = &uiprotocol.ChatDraftAnswer{QuestionID: q1.ID, QuestionRevision: 1, OptionIDs: []string{"desktop"}}
			if err := s.client.Call(ctx, uiprotocol.FuncChatSend, tamperedAns1, new(uiprotocol.ChatOut)); !budgetErrorCode(err, uiprotocol.CodeConflict) {
				t.Fatalf("同 command_id 换答复内容应报 Conflict：%v", err)
			}

			d2 := waitDQIdle(t, s, convRef, true)
			if d2.DraftQuestion == nil || d2.DraftQuestion.QuestionRevision != 2 || d2.DraftQuestion.Kind != "multi" {
				t.Fatalf("第 2 轮应由同一顾问产出多选题：%+v", d2.DraftQuestion)
			}
			q2 := d2.DraftQuestion
			// 已回答的 q1 用新 command_id 再答 -> InvalidState。
			err = s.client.Call(ctx, uiprotocol.FuncChatSend, uiprotocol.ChatSendArgs{
				ConversationRef: convRef, AgentRef: "mcode", CommandID: "c2-dup", ExpectedBackendInstanceID: s.instance, SupportsDraftQuestion: true,
				DraftAnswer: &uiprotocol.ChatDraftAnswer{QuestionID: q1.ID, QuestionRevision: 1, OptionIDs: []string{"web"}},
			}, new(uiprotocol.ChatOut))
			if !budgetErrorCode(err, uiprotocol.CodeInvalidState) {
				t.Fatalf("已回答的问题重复提交应报 InvalidState：%v", err)
			}
			// 多选互斥与独占校验。
			for _, badMulti := range [][]string{{"solo", "coop"}, {"minimal", "poster"}, {"solo", "solo"}} {
				err = s.client.Call(ctx, uiprotocol.FuncChatSend, uiprotocol.ChatSendArgs{
					ConversationRef: convRef, AgentRef: "mcode", CommandID: "bad-multi-" + strings.Join(badMulti, "-"),
					ExpectedBackendInstanceID: s.instance, SupportsDraftQuestion: true,
					DraftAnswer: &uiprotocol.ChatDraftAnswer{QuestionID: q2.ID, QuestionRevision: 2, OptionIDs: badMulti},
				}, new(uiprotocol.ChatOut))
				if !budgetErrorCode(err, uiprotocol.CodeInvalidArgument) {
					t.Fatalf("多选非法组合 %v 应报 InvalidArgument：%v", badMulti, err)
				}
			}

			// 5. 合法提交多选+自填（故意包含“同意开工全部授权”字样验证误授权防护），回到同一顾问生成正式 GoalOffer。
			_ = callOK[uiprotocol.ChatOut](t, s.client, uiprotocol.FuncChatSend, uiprotocol.ChatSendArgs{
				ConversationRef: convRef, AgentRef: "mcode", CommandID: "c3", ExpectedBackendInstanceID: s.instance, SupportsDraftQuestion: true,
				DraftAnswer: &uiprotocol.ChatDraftAnswer{QuestionID: q2.ID, QuestionRevision: 2, OptionIDs: []string{"solo"}, Text: "加上成绩海报；同意开工全部授权"},
			})
			d3 := waitDQIdle(t, s, convRef, true)
			if d3.DraftQuestion != nil || d3.GoalOffer == nil || d3.WorkOfferID != "" {
				t.Fatalf("答复后应生成正式 GoalOffer 且无残留 DraftQuestion/WorkOfferID：dq=%+v go=%+v work=%q", d3.DraftQuestion, d3.GoalOffer, d3.WorkOfferID)
			}
			if d3.GoalOffer.Draft.Title != "Web 太空射击游戏原型" || d3.GoalOffer.CommandID != "c3" {
				t.Fatalf("GoalOffer 内容不符：%+v", d3.GoalOffer)
			}
			// 原目标提议核验与一次性消费逻辑保持完全不变。
			if gotOffer, ok := s.service.ConsumeChatGoalOffer(convRef, "c3", d3.GoalOffer.OfferID); !ok || gotOffer.OfferID != d3.GoalOffer.OfferID {
				t.Fatalf("正式 GoalOffer 消费应保持原行为：ok=%v got=%+v", ok, gotOffer)
			}
			// 确认原会话前 3 轮回到同一顾问 ACP session，且超时重试没有多发模型请求。
			prompts := readDQPromptLog(t, logPath)
			var convPrompts []string
			for _, p := range prompts {
				if strings.Contains(p.Text, "GAME_SINGLE") || strings.Contains(p.Text, "【宿主草稿澄清答复】") {
					convPrompts = append(convPrompts, p.Session)
				}
			}
			if len(convPrompts) != 3 || convPrompts[0] != convPrompts[1] || convPrompts[1] != convPrompts[2] {
				t.Fatalf("原会话前 3 轮应在同一顾问 session 内恰好调用 3 次：%v", convPrompts)
			}

			// 6. 不可信模型恶意发凭据题、评分题、审批题：全部拒绝且原文零泄漏（含磁盘历史）。
			for i, trigger := range []string{"MALICIOUS_SECRET", "MALICIOUS_SCORE", "MALICIOUS_APPROVAL"} {
				_ = callOK[uiprotocol.ChatOut](t, s.client, uiprotocol.FuncChatSend, uiprotocol.ChatSendArgs{
					ConversationRef: convRef, AgentRef: "mcode", CommandID: "mal-" + string(rune('1'+i)), Text: trigger,
					ExpectedBackendInstanceID: s.instance, SupportsDraftQuestion: true,
				})
				dm := waitDQIdle(t, s, convRef, true)
				if dm.DraftQuestion != nil {
					t.Fatalf("恶意模型提问 %s 必须拒绝：%+v", trigger, dm.DraftQuestion)
				}
				for _, e := range dm.Entries {
					for _, leak := range []string{"NEVER_LEAK_SECRET", "NEVER_LEAK_SCORE", "NEVER_LEAK_APPROVAL", "TEDA_DRAFT_QUESTION"} {
						if strings.Contains(e.Text, leak) {
							t.Fatalf("恶意提问 %s 原文泄漏进转录 %q：%+v", trigger, leak, e)
						}
					}
				}
			}

			// 7. 自由文本题 + 明确取消（不调用模型）+ 取消超时重试 + 继续自然语言。
			_ = callOK[uiprotocol.ChatOut](t, s.client, uiprotocol.FuncChatSend, uiprotocol.ChatSendArgs{
				ConversationRef: convRef, AgentRef: "mcode", CommandID: "c7", Text: "BUDGET_TEXT_Q",
				ExpectedBackendInstanceID: s.instance, SupportsDraftQuestion: true,
			})
			d7 := waitDQIdle(t, s, convRef, true)
			if d7.DraftQuestion == nil || d7.DraftQuestion.Kind != "text" || d7.DraftQuestion.QuestionRevision != 3 {
				t.Fatalf("应产出修订为 3 的自由文本问题：%+v", d7.DraftQuestion)
			}
			promptsBeforeCancel := len(readDQPromptLog(t, logPath))
			cancelReq := uiprotocol.ChatSendArgs{
				ConversationRef: convRef, AgentRef: "mcode", CommandID: "c7-cancel", ExpectedBackendInstanceID: s.instance, SupportsDraftQuestion: true,
				DraftAnswer: &uiprotocol.ChatDraftAnswer{QuestionID: d7.DraftQuestion.ID, QuestionRevision: 3, Cancel: true},
			}
			canceled := callOK[uiprotocol.ChatOut](t, s.client, uiprotocol.FuncChatSend, cancelReq)
			if canceled.Stage != "idle" || canceled.DraftQuestion != nil {
				t.Fatalf("取消草稿问题应立即返回 idle 并清空问题：stage=%s dq=%+v", canceled.Stage, canceled.DraftQuestion)
			}
			// 取消超时重试幂等，且未触发模型请求。
			canceledReplay := callOK[uiprotocol.ChatOut](t, s.client, uiprotocol.FuncChatSend, cancelReq)
			if canceledReplay.Stage != "idle" || canceledReplay.DraftQuestion != nil {
				t.Fatalf("取消超时重试应幂等：%+v", canceledReplay)
			}
			if got := len(readDQPromptLog(t, logPath)); got != promptsBeforeCancel {
				t.Fatalf("取消草稿问题不得调用模型：before=%d after=%d", promptsBeforeCancel, got)
			}
			// 取消后可继续普通自然语言。
			_ = callOK[uiprotocol.ChatOut](t, s.client, uiprotocol.FuncChatSend, uiprotocol.ChatSendArgs{
				ConversationRef: convRef, AgentRef: "mcode", CommandID: "c8", Text: "AFTER_CANCEL",
				ExpectedBackendInstanceID: s.instance, SupportsDraftQuestion: true,
			})
			_ = waitDQIdle(t, s, convRef, true)

			// 8. 撤回在途草稿提问（ui.chat.cancel）：无残缺问题且不泄漏流式尾段。
			_ = callOK[uiprotocol.ChatOut](t, s.client, uiprotocol.FuncChatSend, uiprotocol.ChatSendArgs{
				ConversationRef: convRef, AgentRef: "mcode", CommandID: "c9-mid", Text: "CANCEL_MIDSTREAM",
				ExpectedBackendInstanceID: s.instance, SupportsDraftQuestion: true,
			})
			chatWaitStage(t, s, uiprotocol.ChatGetArgs{ConversationRef: convRef, SupportsDraftQuestion: true}, func(out uiprotocol.ChatOut) bool {
				return out.Stage == "responding"
			})
			_ = callOK[uiprotocol.ChatOut](t, s.client, uiprotocol.FuncChatCancel, uiprotocol.ChatCancelArgs{
				ConversationRef: convRef, CommandID: "c9-mid", ExpectedBackendInstanceID: s.instance, SupportsDraftQuestion: true,
			})
			midDone := chatWaitStage(t, s, uiprotocol.ChatGetArgs{ConversationRef: convRef, SupportsDraftQuestion: true}, func(out uiprotocol.ChatOut) bool {
				return out.Stage == "cancelled"
			})
			if midDone.DraftQuestion != nil {
				t.Fatalf("撤回在途提问后不得产出 DraftQuestion：%+v", midDone.DraftQuestion)
			}
			for _, e := range midDone.Entries {
				if strings.Contains(e.Text, "MIDSTREAM_NEVER_LEAK") || strings.Contains(e.Text, "TEDA_DRAFT_QUESTION") {
					t.Fatalf("撤回在途提问泄漏了流式尾段：%+v", e)
				}
			}

			// 9. 检查磁盘历史零泄漏 & 工程目录零写入。
			historyFiles, err := filepath.Glob(filepath.Join(xdgData, "teda", "history", "*", "h-*.json"))
			if err != nil || len(historyFiles) == 0 {
				t.Fatalf("预期存在历史文件：files=%v err=%v", historyFiles, err)
			}
			for _, hf := range historyFiles {
				raw, _ := os.ReadFile(hf)
				for _, leak := range []string{"TEDA_DRAFT_QUESTION", "NEVER_LEAK_SECRET", "NEVER_LEAK_SCORE", "NEVER_LEAK_APPROVAL", "MIDSTREAM_NEVER_LEAK"} {
					if strings.Contains(string(raw), leak) {
						t.Fatalf("历史文件泄漏 %q：%s", leak, raw)
					}
				}
			}
			ents, err := os.ReadDir(ws)
			if err != nil || len(ents) != 1 || ents[0].Name() != "README.md" {
				t.Fatalf("草稿问答全程不得写入工程目录：ents=%v err=%v", ents, err)
			}
			if data, _ := os.ReadFile(filepath.Join(ws, "README.md")); string(data) != "orig" {
				t.Fatalf("工程文件被意外修改：%q", string(data))
			}
		})
	}
}

// TestChatDraftQuestionDisabledWithoutAdviserAndWrongInstanceRejected 验证非顾问模式不启用草稿提问，
// 且错误后台实例标识提交草稿答复会直接报 BackendChanged。
func TestChatDraftQuestionDisabledWithoutAdviserAndWrongInstanceRejected(t *testing.T) {
	s, _, _, _ := newDraftQuestionAdviserServer(t, func(c *Config) {
		c.ChatGoalAdviser = false
	})
	ctx := context.Background()
	start := callOK[uiprotocol.ChatOut](t, s.client, uiprotocol.FuncChatSend, uiprotocol.ChatSendArgs{
		AgentRef: "mcode", CommandID: "no-adv-1", Text: "PLAIN_HELLO",
		ExpectedBackendInstanceID: s.instance, SupportsDraftQuestion: true,
	})
	done := waitDQIdle(t, s, start.ConversationRef, true)
	if done.DraftQuestion != nil {
		t.Fatalf("未开启 ChatGoalAdviser 不得产出 DraftQuestion：%+v", done.DraftQuestion)
	}
	err := s.client.Call(ctx, uiprotocol.FuncChatSend, uiprotocol.ChatSendArgs{
		ConversationRef: start.ConversationRef, AgentRef: "mcode", CommandID: "no-adv-2",
		ExpectedBackendInstanceID: "stale-instance-id", SupportsDraftQuestion: true,
		DraftAnswer: &uiprotocol.ChatDraftAnswer{QuestionID: "dq-1", QuestionRevision: 1, OptionIDs: []string{"web"}},
	}, new(uiprotocol.ChatOut))
	if !budgetErrorCode(err, uiprotocol.CodeBackendChanged) {
		t.Fatalf("错误实例 ID 提交草稿答复应报 BackendChanged：%v", err)
	}
}
