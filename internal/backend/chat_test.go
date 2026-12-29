package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"teda/internal/conversation"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

const chatTestToken = "token-0123456789"

// chatServer 是没有任务配置、没有历史会话的后台，PATH 最前面放着离线假 mcode；不启动真实模型。
type chatServer struct {
	client   *uiclient.Client
	url      string
	instance string
	service  *Service
}

func newChatServer(t *testing.T) chatServer {
	t.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("离线聊天夹具需要 python3")
	}
	script, err := filepath.Abs(filepath.Join("testdata", "fake_mcode", "mcode.py"))
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	wrapper := "#!/bin/sh\nexec \"" + python + "\" \"" + script + "\" \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "mcode"), []byte(wrapper), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, "data"))

	svc, err := New(Config{Workspace: t.TempDir(), Token: chatTestToken, StateDir: t.TempDir(), BudgetSettingsPath: filepath.Join(t.TempDir(), "budget.json")})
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
	return chatServer{client: client, url: server.URL, instance: svc.InstanceID(), service: svc}
}

// postChatRaw 模拟不带协商头的修订 1 旧客户端：绕过客户端的入参结构，直接发原始 JSON，
// 用于验证聊天函数的严格解码与鉴权。
func postChatRaw(t *testing.T, url, funcName, args, token string) (int, map[string]any) {
	t.Helper()
	return postChatRevision(t, url, "", funcName, args, token)
}

// postChatRevision 同 postChatRaw，并带上给定的 Teda-UI-Revision；为空时不带该头。
func postChatRevision(t *testing.T, url, revision, funcName, args, token string) (int, map[string]any) {
	t.Helper()
	var revisions []string
	if revision != "" {
		revisions = append(revisions, revision)
	}
	status, raw := postRawRevision(t, url, funcName, args, token, revisions...)
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return status, out
}

// postRawRevision 以原始 HTTP 发出一次三字段请求并返回响应体；每个 revision 对应一个 Teda-UI-Revision 头。
func postRawRevision(t *testing.T, url, funcName, args, token string, revisions ...string) (int, []byte) {
	t.Helper()
	body, err := json.Marshal(uiprotocol.Request{FuncName: funcName, FuncAuth: token, FuncArgs: json.RawMessage(args)})
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, url+"/api/func_routes", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	for _, revision := range revisions {
		req.Header.Add(uiprotocol.UIRevisionHeader, revision)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, raw
}

func codeOf(out map[string]any) string {
	raw, _ := json.Marshal(out["error"])
	var prob uiprotocol.Problem
	_ = json.Unmarshal(raw, &prob)
	return prob.Code
}

func TestChatOutOmitsLegacyWorkOfferID(t *testing.T) {
	out := chatOut(conversation.Snapshot{
		ConversationRef: "chat-1",
		AgentRef:        "mcode",
		Stage:           "idle",
		LastCommandID:   "cmd-1",
	})
	if out.WorkOfferID != "" {
		t.Fatalf("chatOut 不得再产出旧 WorkOfferID：%+v", out)
	}
}

func TestChatOutForViewProjectsActivityAndOmitsInLegacyView(t *testing.T) {
	since := int64(420)
	snap := conversation.Snapshot{
		ConversationRef: "chat-act",
		Entries:         []conversation.Entry{{Seq: 1, Kind: "user", Text: "你好", CreatedAt: "2026-01-03T13:00:00Z"}},
		AgentRef:        "mcode",
		Stage:           conversation.StageResponding,
		LastCommandID:   "cmd-1",
		Activity: &conversation.Activity{
			Phase:            conversation.ActivityPhaseWaitingModel,
			AgentRef:         "mcode",
			AgentName:        "mcode-real",
			Step:             2,
			MaxSteps:         16,
			ElapsedMS:        1500,
			SinceLastEventMS: &since,
			ResponseBytes:    0,
			LastAction: &conversation.ActivityAction{
				Step:    1,
				Op:      conversation.ActivityOpList,
				Target:  ".",
				Outcome: conversation.ActivityOutcomeOK,
			},
		},
	}

	cur := chatOutForView(withResponseView(context.Background(), viewCurrent), snap)
	if cur.Activity == nil || cur.Activity.Phase != uiprotocol.ChatActivityWaitingModel ||
		cur.Activity.AgentName != "mcode-real" || cur.Activity.Step != 2 || cur.Activity.MaxSteps != 16 ||
		cur.Activity.SinceLastEventMS == nil || *cur.Activity.SinceLastEventMS != 420 ||
		cur.Activity.LastAction == nil || cur.Activity.LastAction.Op != uiprotocol.ChatActivityOpList {
		t.Fatalf("当前视图应完整投影 Activity：%+v", cur.Activity)
	}

	legacy := chatOutForView(withResponseView(context.Background(), viewLegacy), snap)
	native := chatOutForView(context.WithValue(context.Background(), nativeMessageTimeKey{}, false), snap)
	web := chatOutForView(withClientChannel(context.Background(), "web"), snap)
	if cur.Entries[0].CreatedAt != snap.Entries[0].CreatedAt || legacy.Entries[0].CreatedAt != "" || native.Entries[0].CreatedAt != "" || web.Entries[0].CreatedAt != snap.Entries[0].CreatedAt {
		t.Fatal("消息时间只应在当前视图投影")
	}
	if legacy.Activity != nil {
		t.Fatalf("旧视图不得暴露 Activity：%+v", legacy.Activity)
	}
	if base := chatOut(snap); base.Activity != nil {
		t.Fatalf("基础 chatOut 不得向旧视图泄漏 Activity：%+v", base.Activity)
	}
}
