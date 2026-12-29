package backend

import (
	"context"
	"errors"
	"testing"

	"teda/internal/interaction"
)

// TestInteractionStopMarksHostShutdownCause 固定 backend stopInteraction 的宿主退出标识：
// interactionCtx 必须以 interaction.ErrHostShutdown 作为取消原因，供动作引擎区分真实宿主关闭
// 与普通调用方取消/驱动内部取消；不能只依赖“先取消后 Close”的调用顺序。
func TestInteractionStopMarksHostShutdownCause(t *testing.T) {
	h := newInteractionHarness(t, t.TempDir(), t.TempDir(), "ws-host-cause")
	h.svc.stopInteraction()
	if !errors.Is(context.Cause(h.svc.interactionCtx), interaction.ErrHostShutdown) {
		t.Fatalf("stopInteraction 必须以 ErrHostShutdown 标记宿主退出，实际 %v", context.Cause(h.svc.interactionCtx))
	}
	h.close()
}
