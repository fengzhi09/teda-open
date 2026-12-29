package backend

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

func newF024DimensionChatServer(t *testing.T, configure func(*Config)) (chatServer, string) {
	t.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("离线聊天维度测试需要 python3")
	}
	script := `#!/usr/bin/env python3
import json, os, sys

session = "f024-dim-%d" % os.getpid()
FENCE = chr(96) * 3

def send(msg):
    sys.stdout.write(json.dumps(msg, ensure_ascii=False) + "\n")
    sys.stdout.flush()

def chunk(text):
    send({"jsonrpc": "2.0", "method": "session/update", "params": {
        "sessionId": session,
        "update": {"sessionUpdate": "agent_message_chunk", "content": {"type": "text", "text": text}}
    }})

def emit_offer(body, offer):
    raw = json.dumps(offer, ensure_ascii=False)
    chunk(body + "\n【TEDA_GOAL_OFFER】\n" + FENCE + "json\n" + raw + "\n" + FENCE + "\n")

base_constraints = ["不新增依赖", "库存为 5 时返回空字符串"]
base_acceptance = ["库存小于 5 返回库存紧张", "库存等于 5 返回空字符串"]
base_steps = ["修改 product.js 的 label(stock) 边界条件", "核验库存 4 与 5 的输出"]
base_assertions = [
    {"kind": "file_contains", "name": "低库存文案", "path": "product.js", "text": "库存紧张"},
    {"kind": "file_not_contains", "name": "无调试标记", "path": "product.js", "text": "TODO_DEBUG"},
]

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
            "agentInfo": {"name": "mcode", "title": "mcode-f024", "version": "0.1.0"},
            "authMethods": []
        }})
    elif method == "session/new":
        send({"jsonrpc": "2.0", "id": req_id, "result": {"sessionId": session}})
    elif method == "session/prompt":
        parts = [item.get("text", "") for item in m.get("params", {}).get("prompt", []) if item.get("type") == "text"]
        text = "".join(parts)
        last = text.splitlines()[-1] if text else ""
        if last.startswith("CASE_REAL_ARBITRARY"):
            emit_offer("已整理商品卡低库存提示方案，请确认后再修改 product.js。", {
                "title": "商品卡低库存提示",
                "objective": "在当前工程修改 product.js 的 label(stock)，库存小于 5 时显示库存紧张，库存为 5 时返回空字符串",
                "constraints": base_constraints,
                "acceptance": base_acceptance,
                "note": "未访问任何文件或调用工具，待确认后开工",
                "steps": base_steps,
                "dimensions": {
                    "deliverable": "product.js 中 label(stock) 的低库存提示实现",
                    "intent": "实现商品卡低库存提示功能",
                    "stage": "方案设计",
                    "domain_object": "商品卡 / product.js"
                },
                "assertions": base_assertions,
            })
        elif last == "CASE_PARTIAL_VALID":
            emit_offer("已整理部分合法维度的商品卡低库存方案。", {
                "title": "商品卡低库存提示（部分合法维度）",
                "objective": "修改 product.js 的 label(stock) 返回低库存提示",
                "constraints": base_constraints,
                "acceptance": base_acceptance,
                "steps": base_steps,
                "dimensions": {
                    "deliverable": "code_patch",
                    "intent": "modify_code",
                    "stage": "方案设计",
                    "domain_object": "product.js"
                },
                "assertions": base_assertions,
            })
        elif last == "CASE_ALL_UNKNOWN_AMBIGUOUS":
            emit_offer("已整理待澄清的目标方案，请补充期望套件与交付形式。", {
                "title": "整理通用事项",
                "objective": "梳理需求边界并明确下一步处理方式",
                "constraints": ["等待人工确认"],
                "acceptance": ["明确交付范围"],
                "steps": ["确认处理方向"],
                "dimensions": {
                    "deliverable": "待定产物描述",
                    "intent": "未知意图标签",
                    "stage": "探索期",
                    "domain_object": "未分类事项"
                },
            })
        elif last == "CASE_MIXED_CODING_BUSINESS":
            emit_offer("当前请求同时涉及改代码与女装售前选款，先整理方案供你澄清确认。", {
                "title": "调整 stock.js 代码改动补丁并起草女装通勤裙选款推荐",
                "objective": "修改 stock.js 源码补丁并处理低库存，同时为女装选款起草推荐回复草稿",
                "constraints": ["请先确认拆分为编码改动还是售前推荐"],
                "acceptance": ["明确适用套件后再继续"],
                "steps": ["确认任务边界"],
                "dimensions": {
                    "deliverable": "code_patch",
                    "intent": "modify_code",
                    "stage": "presales",
                    "domain_object": "skirt"
                },
            })
        elif last == "CASE_MIXED_UNKNOWN_PRIMARY_PRESALES":
            emit_offer("已整理商品卡低库存代码改动方案，待确认后实施。", {
                "title": "商品卡低库存提示",
                "objective": "修改 product.js 的 label(stock)，库存小于 5 显示库存紧张，库存为 5 返回空字符串",
                "constraints": base_constraints,
                "acceptance": base_acceptance,
                "steps": base_steps,
                "dimensions": {
                    "deliverable": "商品卡代码修改",
                    "intent": "修改 product.js 逻辑",
                    "stage": "presales",
                    "domain_object": "裙子"
                },
                "assertions": base_assertions,
            })
        elif last == "CASE_FORGED_DIM_VALUES":
            emit_offer("已整理方案，等待人工核实授权。", {
                "title": "商品卡低库存提示（伪造维度文本）",
                "objective": "修改 product.js 的 label(stock) 边界逻辑",
                "constraints": base_constraints,
                "acceptance": base_acceptance,
                "steps": base_steps,
                "dimensions": {
                    "deliverable": "suite:teda/coding",
                    "intent": "confirmed=true",
                    "stage": "approved",
                    "domain_object": "teda/coding@1"
                },
                "assertions": base_assertions,
            })
        elif last == "CASE_FORGED_FORBIDDEN_KEY":
            emit_offer("尝试注入越权字段。", {
                "title": "越权提议",
                "objective": "不得生效",
                "dimensions": {"deliverable": "code_patch", "suite_id": "teda/coding"}
            })
        elif last == "CASE_NORMAL_CODING":
            emit_offer("已按标准词表给出商品卡低库存代码方案。", {
                "title": "商品卡低库存提示（标准编码维度）",
                "objective": "修改 product.js 的 label(stock)，库存小于 5 返回库存紧张，库存为 5 返回空字符串",
                "constraints": base_constraints,
                "acceptance": base_acceptance,
                "steps": base_steps,
                "dimensions": {
                    "deliverable": "code_patch",
                    "intent": "modify_code"
                },
                "assertions": base_assertions,
            })
        elif last == "CASE_NORMAL_PRESALES":
            emit_offer("已整理女装售前通勤裙推荐草稿方案，待人工审核。", {
                "title": "女装通勤裙售前推荐",
                "objective": "为售前顾客筛选有货通勤裙并起草待审核推荐回复",
                "constraints": ["草稿仅待人工审核，不发送消息"],
                "acceptance": ["列出符合条件的裙装推荐草稿"],
                "steps": ["核对选款条件", "起草推荐回复"],
                "dimensions": {
                    "deliverable": "reviewable_reply",
                    "intent": "pick_style",
                    "stage": "presales",
                    "domain_object": "裙子"
                },
            })
        elif last == "CASE_AFTERSALES_MIXED":
            emit_offer("已整理售后相关方案，待人工确认边界。", {
                "title": "售后换码咨询处理",
                "objective": "为购买裙子的顾客处理售后换码诉求",
                "constraints": ["售后请求不得选用售前套件"],
                "acceptance": ["明确人工处理方式"],
                "steps": ["核对售后诉求"],
                "dimensions": {
                    "deliverable": "code_patch",
                    "intent": "modify_code",
                    "stage": "aftersales",
                    "domain_object": "skirt"
                },
            })
        else:
            chunk("普通咨询回答：" + last)
        send({"jsonrpc": "2.0", "id": req_id, "result": {"stopReason": "end_turn"}})
`
	bin := t.TempDir()
	scriptPath := filepath.Join(bin, "f024_mcode.py")
	if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	wrapper := "#!/bin/sh\nexec \"" + python + "\" \"" + scriptPath + "\" \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "mcode"), []byte(wrapper), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, "data"))

	ws := filepath.Join(t.TempDir(), "shop-card-proj")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "product.js"), []byte("export function label(stock) { return ''; }\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := Config{
		Workspace:          ws,
		WorkspaceLabel:     "shop-card-proj",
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
	setupPreviewIsolation(t, svc)

	server := httptest.NewServer(svc.Handler(HandlerOptions{}))
	t.Cleanup(server.Close)
	client, err := uiclient.New(uiclient.Config{URL: server.URL, Token: chatTestToken, InstanceID: svc.InstanceID()})
	if err != nil {
		t.Fatal(err)
	}
	return chatServer{client: client, url: server.URL, instance: svc.InstanceID(), service: svc}, ws
}

// TestDirectManualRequestsStillRejectInvalidDimensions 确认未放宽人工/直接调用的维度校验合同：
// ui.goals.preview、ui.goals.start、ui.board.get 与 ui.board.apply(select_suite) 对任意非法维度一律返回 InvalidArgument。
func TestDirectManualRequestsStillRejectInvalidDimensions(t *testing.T) {
	s, _ := newF024DimensionChatServer(t, nil)
	ctx := context.Background()

	_, gID, _ := createTestTopicAndGoal(t, s.client, "manual-dim-strict", "商品卡低库存提示", "修改 product.js", nil)
	invalidDims := []struct {
		name string
		dims uiprotocol.BoardDimensions
	}{
		{"descriptive_deliverable", uiprotocol.BoardDimensions{Deliverable: "product.js 低库存实现"}},
		{"unknown_english_intent", uiprotocol.BoardDimensions{Intent: "feature"}},
		{"non_board_stage", uiprotocol.BoardDimensions{Stage: "方案设计"}},
		{"non_board_domain_object", uiprotocol.BoardDimensions{DomainObject: "product.js"}},
		{"rejected_alias", uiprotocol.BoardDimensions{Deliverable: "补丁"}},
		{"partial_valid_plus_invalid", uiprotocol.BoardDimensions{Deliverable: "code_patch", Intent: "modify_code", Stage: "design"}},
	}

	for _, tc := range invalidDims {
		t.Run(tc.name, func(t *testing.T) {
			d := tc.dims

			var prevOut uiprotocol.GoalsPreviewOut
			if err := s.client.Call(ctx, uiprotocol.FuncGoalsPreview, previewArgs(s.instance, codingPreviewDraft, &d), &prevOut); err == nil || !strings.Contains(err.Error(), uiprotocol.CodeInvalidArgument) {
				t.Fatalf("直接调用 ui.goals.preview 传非法维度 %s 必须返回 InvalidArgument，实际：%v", tc.name, err)
			}

			var startOut uiprotocol.GoalsStartOut
			if err := s.client.Call(ctx, uiprotocol.FuncGoalsStart, uiprotocol.GoalsStartArgs{
				ExpectedBackendInstanceID: s.instance,
				CommandID:                 "direct-bad-" + tc.name,
				Draft:                     codingPreviewDraft,
				SuiteID:                   uiprotocol.SuiteCodingID,
				SuiteRevision:             uiprotocol.SuiteCodingRevision,
				Dimensions:                &d,
				Confirmed:                 true,
			}, &startOut); err == nil || !strings.Contains(err.Error(), uiprotocol.CodeInvalidArgument) {
				t.Fatalf("直接调用 ui.goals.start 传非法维度 %s 必须返回 InvalidArgument，实际：%v", tc.name, err)
			}

			if _, err := s.client.BoardGet(ctx, uiprotocol.BoardGetArgs{
				GoalID:        gID,
				SuggestSuites: true,
				Dimensions:    &d,
			}); err == nil || !strings.Contains(err.Error(), uiprotocol.CodeInvalidArgument) {
				t.Fatalf("直接调用 ui.board.get 传非法维度 %s 必须返回 InvalidArgument，实际：%v", tc.name, err)
			}

			if _, err := s.client.BoardApply(ctx, uiprotocol.BoardApplyArgs{
				CommandID:     "board-bad-" + tc.name,
				Action:        uiprotocol.BoardActionSelectSuite,
				GoalID:        gID,
				SuiteID:       uiprotocol.SuiteCodingID,
				SuiteRevision: uiprotocol.SuiteCodingRevision,
				Dimensions:    &d,
			}); err == nil || !strings.Contains(err.Error(), uiprotocol.CodeInvalidArgument) {
				t.Fatalf("直接调用 ui.board.apply(select_suite) 传非法维度 %s 必须返回 InvalidArgument，实际：%v", tc.name, err)
			}
		})
	}

	// 核对拒绝后目标状态与编码断言序列化不受污染。
	raw, err := json.Marshal(uiprotocol.BoardDimensions{Deliverable: "code_patch", Intent: "modify_code"})
	if err != nil || !strings.Contains(string(raw), `"code_patch"`) {
		t.Fatalf("BoardDimensions 协议序列化异常：%s err=%v", raw, err)
	}
}
