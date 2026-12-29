package conversation

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

const displayFence = "```teda-display\n"

func TestACPDataDisplayReassertsCancelledTransitions(t *testing.T) {
	dir := t.TempDir()
	cancelDisable := filepath.Join(dir, "disable-ready")
	cancelEnable := filepath.Join(dir, "enable-ready")
	o, logPath := newScriptTestOwner(t, []scriptFixtureStep{
		{Text: "第一轮"},
		{WaitCancel: true, SignalPromptFile: cancelDisable},
		{Text: "再次启用"},
		{Text: "关闭"},
		{WaitCancel: true, SignalPromptFile: cancelEnable},
		{Text: "保持关闭"},
		{Text: "完成"},
	})
	ref := ""
	for i, step := range []struct {
		supports bool
		cancel   string
		examples int
		withdraw bool
	}{
		{supports: true, examples: 2},
		{cancel: cancelDisable, withdraw: true},
		{supports: true, examples: 2},
		{withdraw: true},
		{supports: true, cancel: cancelEnable, examples: 2},
		{withdraw: true},
		{},
	} {
		id := fmt.Sprintf("display-%d", i+1)
		started, err := o.SendWithOptions("mcode", ref, id, "继续", SendOptions{SupportsDataDisplay: step.supports})
		if err != nil {
			t.Fatal(err)
		}
		ref = started.ConversationRef
		if step.cancel != "" {
			waitFileExists(t, step.cancel)
			if _, err := o.Cancel(ref, id); err != nil {
				t.Fatal(err)
			}
			waitStage(t, o, ref, StageCancelled)
		} else {
			waitStage(t, o, ref, StageIdle)
		}
		prompts := readPromptLog(t, logPath)
		if len(prompts) != i+1 {
			t.Fatalf("第 %d 轮应只提交一个模型请求，得到 %d", i+1, len(prompts))
		}
		got := prompts[i]
		if got.Session != prompts[0].Session || strings.Count(got.Text, displayFence) != step.examples ||
			strings.Contains(got.Text, "宿主已撤回本会话的数据展示能力") != step.withdraw {
			t.Fatalf("第 %d 轮取消前后未按同一 ACP 会话实际状态重申能力：%q", i+1, got.Text)
		}
	}
}

func TestACPDataDisplayRestartsWithNewSession(t *testing.T) {
	o := retryOwner(t, "dropsecond", "ok")
	send := func(ref, id string) Snapshot {
		t.Helper()
		got, err := o.SendWithOptions("mcode", ref, id, id, SendOptions{SupportsDataDisplay: true})
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	ref := send("", "first").ConversationRef
	first := waitStage(t, o, ref, StageIdle)
	oldSession, _, _, prompt := retryEcho(t, retryLast(first, "assistant"))
	if strings.Count(prompt, displayFence) != 2 || !strings.Contains(prompt, "直到宿主明确撤回能力") {
		t.Fatalf("启用时缺少会话级展示指引：%q", prompt)
	}

	send(ref, "dropped")
	waitStage(t, o, ref, StageFailed)
	send(ref, "reconnected")
	last := waitStage(t, o, ref, StageIdle)
	newSession, seq, _, prompt := retryEcho(t, retryLast(last, "assistant"))
	if newSession == oldSession || seq != "n=1" || strings.Count(prompt, displayFence) != 2 {
		t.Fatalf("重建的 ACP 会话必须收到完整指引：%q %q %q", oldSession, newSession, prompt)
	}
}
