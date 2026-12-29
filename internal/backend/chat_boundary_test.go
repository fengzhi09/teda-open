//go:build unix

package backend

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"teda/internal/conversation"
	"teda/internal/uiprotocol"
)

func TestChatProblemMapsStopUnconfirmedToExplicitUIProblem(t *testing.T) {
	// 验证 ErrStopUnconfirmed 映射到明确的 UI Problem（409 Conflict + 含“停止未确认”文案）。
	prob := chatProblem(context.Canceled)
	if prob.Code != uiprotocol.CodeDependencyUnavailable {
		t.Fatalf("未匹配哨兵应走默认错误码：%+v", prob)
	}
	stopProb := chatProblem(errWrap{err: conversation.ErrStopUnconfirmed})
	if stopProb.Code != uiprotocol.CodeConflict || statusFor(stopProb.Code) != http.StatusConflict || !strings.Contains(stopProb.Message, "停止未确认") {
		t.Fatalf("ErrStopUnconfirmed 必须向 UI 呈现明确停止未确认问题：%+v", stopProb)
	}
}

type errWrap struct{ err error }

func (e errWrap) Error() string { return "wrapped: " + e.err.Error() }
func (e errWrap) Unwrap() error { return e.err }
