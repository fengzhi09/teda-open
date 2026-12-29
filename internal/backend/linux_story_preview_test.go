package backend

import (
	"context"
	"strings"
	"testing"

	"teda/internal/builtins"
	"teda/internal/uiprotocol"
)

func TestLinuxGameStoryPreviewKeepsOriginalScopeAndChecksSuiteAuthorization(t *testing.T) {
	const (
		gameA = "新建项目，我要开发一个蒸汽太空射击游戏，需要支持，鸿蒙，apple,安卓，你先用godot开发"
		gameB = "我还想开发一个赛车游戏，这个是太空飞车的idea"
	)
	ctx := context.Background()
	a := newPreviewCodingEnv(t)
	b := newPreviewCodingEnv(t)
	alpha := a.start(t, a.rtDir)
	bravo := b.start(t, b.rtDir)
	for _, item := range []struct {
		backend   *codingTaskBackend
		objective string
	}{
		{alpha, gameA},
		{bravo, gameB},
	} {
		setupPreviewIsolation(t, item.backend.svc)
		draft := uiprotocol.GoalStartDraft{Title: item.objective, Objective: item.objective}
		raw := callPreview(t, item.backend.cli, previewArgs(item.backend.svc.InstanceID(), draft, nil))
		if raw.Draft.Objective != item.objective || len(raw.Draft.Constraints) != 0 || len(raw.Draft.Acceptance) != 0 {
			t.Fatalf("预览不能改写本项目原始目标或凭空加入已有工程限制: %+v", raw.Draft)
		}
		for _, option := range raw.ManualOptions {
			if option.SuiteID != uiprotocol.SuiteCodingID && option.SuiteID != uiprotocol.SuiteCustomerServiceID {
				t.Fatalf("合成环境没有游戏发行套件，发现未登记候选: %+v", option)
			}
		}
		if raw.Resources != nil {
			for _, tool := range raw.Resources.Tools.Candidates {
				ref := strings.ToLower(tool.Source.Ref)
				for _, unsupported := range []string{"godot", "harmony", "android", "xcode"} {
					if strings.Contains(ref, unsupported) {
						t.Fatalf("原话不得凭空产生未登记的平台工具: %+v", tool)
					}
				}
			}
		}

		explicit := callPreview(t, item.backend.cli, previewArgs(item.backend.svc.InstanceID(), draft, codingDims))
		if explicit.Suggestion == nil || explicit.Suggestion.Recommended != uiprotocol.SuiteCodingID ||
			explicit.Suggestion.RecommendedRev != uiprotocol.SuiteCodingRevision {
			t.Fatalf("明确选择补丁和代码改动应定位现有通用编码套件: %+v", explicit.Suggestion)
		}
		opt := manualOption(raw, uiprotocol.SuiteCodingID)
		if opt == nil {
			t.Fatal("应列出通用编程选项")
		}
		t.Logf("原句预览的通用能力状态=%s, 执行配置缺项=%v", opt.Status, raw.Execution != nil && len(raw.Execution.Gaps) > 0)
		assertPreviewNoPersistence(t, item.backend.svc, item.backend.svc.cfg.StateDir)
	}

	setSuiteEnabled(t, ctx, alpha.svc, builtins.PackageCodingID, false)
	check := func(backend *codingTaskBackend, objective string, available bool) {
		t.Helper()
		out := callPreview(t, backend.cli, previewArgs(backend.svc.InstanceID(), uiprotocol.GoalStartDraft{Title: objective, Objective: objective}, codingDims))
		opt := manualOption(out, uiprotocol.SuiteCodingID)
		if opt == nil || (opt.Status == uiprotocol.GoalsPreviewReady) != available {
			t.Fatalf("撤销另一个工作区不能影响本项目独立套件授权: %+v", opt)
		}
	}
	check(alpha, gameA, false)
	check(bravo, gameB, true)
	assertPreviewReadOnly(t, alpha.svc, alpha.cli, a.exec, alpha.svc.cfg.StateDir)
	assertPreviewReadOnly(t, bravo.svc, bravo.cli, b.exec, bravo.svc.cfg.StateDir)
}
