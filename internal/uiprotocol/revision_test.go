package uiprotocol

import (
	"net/http"
	"testing"
)

// 协商头是跨版本合同：改名或改值都会让旧客户端与后台对响应视图产生分歧。
func TestUIRevisionHeaderFrozen(t *testing.T) {
	if UIRevisionHeader != "Teda-UI-Revision" || UIRevisionCurrent != "2" {
		t.Fatalf("协商头合同被改动：%q=%q", UIRevisionHeader, UIRevisionCurrent)
	}
	if got := http.CanonicalHeaderKey(UIRevisionHeader); got != "Teda-Ui-Revision" {
		t.Fatalf("协商头必须是可规范化的 HTTP 头名：%q", got)
	}
	// 响应视图只经协商头表达，api_version 与入参结构保持修订 1 的合同。
	if APIVersion != "1" {
		t.Fatalf("响应视图协商不得改动 api_version：%q", APIVersion)
	}
}
