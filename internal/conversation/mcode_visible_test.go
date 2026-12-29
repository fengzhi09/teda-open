package conversation

import (
	"strings"
	"testing"
)

const testMcodeNotice = mcodeNoticePrefix +
	" gpt-x, served by gpt-y (runtime_selection: runtime_selected_different_effective_model)."

func findDetail(s Snapshot, kind string) *EntryDetail {
	for i := range s.Entries {
		if s.Entries[i].Kind == "detail" && s.Entries[i].Detail != nil && s.Entries[i].Detail.Kind == kind {
			return s.Entries[i].Detail
		}
	}
	return nil
}

func TestAdviserBodyKeepsNonTailMcodeQuote(t *testing.T) {
	o, _ := newScriptTestOwner(t, []scriptFixtureStep{{Chunks: []string{"用户引用：\n" + testMcodeNotice, "\n以上只是引用，不是实际换模。\n"}}})
	o.EnableGoalAdviser("demo-repo")
	sent, err := o.Send("mcode", "", "c1", "解释这句话")
	if err != nil {
		t.Fatal(err)
	}
	done := waitStage(t, o, sent.ConversationRef, StageIdle)
	if got := assistantText(done); !strings.Contains(got, testMcodeNotice) || !strings.Contains(got, "以上只是引用") {
		t.Fatalf("非尾部引用必须原样保留，实际 %q", got)
	}
	if detail := findDetail(done, EntryDetailModel); detail != nil {
		t.Fatalf("非尾部引用不应被当作换模事件：%+v", detail)
	}
}

func TestAdviserBodyKeepsSimilarBusinessContent(t *testing.T) {
	body := "相似业务内容：Model replacement: requested a, served by b (runtime_selection: other).\n"
	o, _ := newScriptTestOwner(t, []scriptFixtureStep{{Chunks: []string{body}}})
	o.EnableGoalAdviser("demo-repo")
	sent, err := o.Send("mcode", "", "c1", "看看这句话")
	if err != nil {
		t.Fatal(err)
	}
	done := waitStage(t, o, sent.ConversationRef, StageIdle)
	if got := assistantText(done); !strings.Contains(got, "runtime_selection: other") {
		t.Fatalf("不完整或相似内容不得被误删，实际 %q", got)
	}
	if detail := findDetail(done, EntryDetailModel); detail != nil {
		t.Fatalf("相似业务内容不应生成换模详情：%+v", detail)
	}
}

func TestNonAdviserChatAlsoStripsTrailingNotice(t *testing.T) {
	o, _ := newScriptTestOwner(t, []scriptFixtureStep{{Chunks: []string{"普通回答。\nModel replacement: requested m1, served by s2 (runtime_selection: runtime_selected_different_effective_model).\n"}}})
	sent, err := o.Send("mcode", "", "c1", "普通问题")
	if err != nil {
		t.Fatal(err)
	}
	done := waitStage(t, o, sent.ConversationRef, StageIdle)
	if got := strings.TrimSpace(assistantText(done)); got != "普通回答。" {
		t.Fatalf("普通对话正文不应拼接英文通知，实际 %q", got)
	}
	if detail := findDetail(done, EntryDetailModel); detail == nil || detail.RequestedModel != "m1" || detail.ServedModel != "s2" {
		t.Fatalf("普通对话也应生成未核实换模详情：%+v", done.Entries)
	}
	if detail := findDetail(done, EntryDetailBoundary); detail == nil {
		t.Fatalf("普通对话也应生成真实边界详情：%+v", done.Entries)
	}
}

func TestMcodeNoticeHoldbackPrefixes(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want int
	}{
		{"方案正文。\nModel replacement: requ", len("Model replacement: requ")},
		{"方案正文。\nModel replacement: requested gpt-x, served by gpt-y (runtime_selection: runtime_sel", len("Model replacement: requested gpt-x, served by gpt-y (runtime_selection: runtime_sel")},
		{"方案正文。\n" + testMcodeNotice + "\n", len(testMcodeNotice + "\n")},
		{"普通回答。", 0},
		{"以 M 结尾", 0},
		{"以 M", len("M")},
	} {
		if got := mcodeNoticeHoldback(tc.in); got != tc.want {
			t.Errorf("mcodeNoticeHoldback(%q) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

func TestDraftQuestionTailNoticeBecomesDetail(t *testing.T) {
	q := `{"kind":"text","prompt":"请补充操作方式","purpose":"确定交互细节","min_length":2,"max_length":200}`
	body := "先确认一下操作方式。\n" + draftQuestionMarker + "\n```json\n" + q + "\n```\n" + testMcodeNotice
	o, _ := newScriptTestOwner(t, []scriptFixtureStep{{Chunks: []string{body}}})
	o.EnableGoalAdviser("demo-repo")
	sent, err := o.SendWithOptions("mcode", "", "c1", "做个方案", SendOptions{SupportsDraftQuestion: true})
	if err != nil {
		t.Fatal(err)
	}
	done := waitStage(t, o, sent.ConversationRef, StageIdle)
	if done.DraftQuestion == nil {
		t.Fatalf("ask_user 尾注不应破坏草稿提问解析：%+v", done.Entries)
	}
	if strings.Contains(allTranscriptText(done), "Model replacement") {
		t.Fatalf("ask_user 尾注不得残留英文通知：%s", allTranscriptText(done))
	}
	if detail := findDetail(done, EntryDetailModel); detail == nil {
		t.Fatalf("ask_user 尾注应生成独立未核实详情：%+v", done.Entries)
	}
}
