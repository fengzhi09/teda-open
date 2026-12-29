package backend

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"teda/internal/conversation"
	"teda/internal/uiprotocol"
)

// TestChatEntryDetailProjection 固定独立中文详情只向当前视图投影，旧视图按状态摘要兼容且严格解码不出现新字段。
func TestChatEntryDetailProjection(t *testing.T) {
	snap := conversation.Snapshot{Entries: []conversation.Entry{{
		Seq: 3, Kind: "detail", Text: "模型正文提及换模（未核实）。",
		Detail: &conversation.EntryDetail{
			Kind: conversation.EntryDetailModel, Level: "warning", Title: "模型路由提示（未核实）",
			Summary: "模型正文提及换模（未核实）。", Body: "完整核对信息。",
			RequestedModel: "req-1", ServedModel: "srv-1",
			Boundary: &conversation.BoundaryStatus{Level: conversation.BoundaryUnverifiedHost, CLIToolBoundary: conversation.CLIBoundaryUnverified},
		},
	}}}

	cur := chatOutForViewWithCaps(withResponseView(context.Background(), viewCurrent), snap, false)
	if len(cur.Entries) != 1 || cur.Entries[0].Kind != "detail" || cur.Entries[0].Detail == nil {
		t.Fatalf("当前视图应投影独立详情：%+v", cur.Entries)
	}
	if cur.Entries[0].Detail.Boundary == nil || cur.Entries[0].Detail.Boundary.CLIToolBoundary != conversation.CLIBoundaryUnverified {
		t.Fatalf("当前视图应保留真实边界字段：%+v", cur.Entries[0].Detail)
	}
	rawCur, err := json.Marshal(cur)
	if err != nil {
		t.Fatal(err)
	}
	var strictCur uiprotocol.ChatOut
	if err := uiprotocol.DecodeStrict(rawCur, &strictCur); err != nil {
		t.Fatalf("当前视图 ChatOut 严格解码失败：%v\n%s", err, rawCur)
	}

	legacy := chatOutForViewWithCaps(withResponseView(context.Background(), viewLegacy), snap, false)
	if len(legacy.Entries) != 1 || legacy.Entries[0].Kind != "status" || legacy.Entries[0].Detail != nil {
		t.Fatalf("旧视图应把 detail 按状态摘要兼容并隐藏结构字段：%+v", legacy.Entries)
	}
	rawLegacy, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawLegacy), `"detail"`) || strings.Contains(string(rawLegacy), `"requested_model"`) {
		t.Fatalf("旧视图不得泄漏修订 2+ 的详情字段：%s", rawLegacy)
	}
	var strictLegacy uiprotocol.ChatOut
	if err := uiprotocol.DecodeStrict(rawLegacy, &strictLegacy); err != nil {
		t.Fatalf("旧视图 ChatOut 严格解码失败：%v\n%s", err, rawLegacy)
	}
}
