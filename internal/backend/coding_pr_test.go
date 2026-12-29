package backend

import (
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"teda/internal/codingforge"
	"teda/internal/uiprotocol"
)

// 从真实 Web 入口核对冻结前后像、工程与会话隔离。无托管配置也不能改用可编辑工程充当交付。
func TestCodingPRFrozenDeliveryWeb(t *testing.T) {
	t.Setenv("TEDA_CODING_FORGE", "")
	fx := newBoardReviewFixture(t)
	board, task := startBoardReviewFixture(t, fx)
	fx.web.open()
	cookie, session, _, _ := fx.web.session(nil)
	call := func(name string, args map[string]any, status int) uiprotocol.CodingPROut {
		t.Helper()
		resp, raw := fx.web.callWebAPI(cookie, session.CSRF, name, args, nil)
		if resp.StatusCode != status {
			t.Fatalf("%s %d: %.350s", name, resp.StatusCode, raw)
		}
		var out uiprotocol.CodingPROut
		if status == http.StatusOK {
			if err := uiprotocol.DecodeStrict(raw, &out); err != nil {
				t.Fatal(err)
			}
		}
		return out
	}
	args := map[string]any{"expected_workspace_id": fx.svc.boardWorkspaceID(), "expected_backend_instance_id": session.InstanceID, "goal_id": board.ID}
	loaded := call(uiprotocol.FuncCodingPRRead, args, http.StatusOK)
	if loaded.Forge != nil || loaded.Binding != "" || loaded.Delivery == nil || loaded.Delivery.RunID != task.Runs[0].Run || loaded.Delivery.Verdict != "verified" ||
		len(loaded.Files) != 1 || loaded.Files[0].Before != reviewSource || !strings.Contains(loaded.Files[0].After, "n < 5") || !strings.Contains(loaded.Diff, "stock.js") {
		t.Fatalf("应返回同版独验的文件和补丁，不应虚报托管。%+v", loaded)
	}
	args["role"] = "merger"
	call(uiprotocol.FuncCodingPRRead, args, http.StatusBadRequest)
	delete(args, "role")
	args["expected_workspace_id"] = "ws-foreign"
	call(uiprotocol.FuncCodingPRRead, args, http.StatusForbidden)
	args["expected_workspace_id"] = fx.svc.boardWorkspaceID()
	call(uiprotocol.FuncCodingPRApply, args, http.StatusBadRequest)
	if slices.Contains(fx.svc.capabilities(false).Functions, uiprotocol.FuncCodingPRApply) {
		t.Fatal("不得从原生工具获得 Web 托管写权限")
	}
	if _, err := fx.cli.BoardApply(t.Context(), boardReviewArgs(board, "accept-before-pr")); err != nil {
		t.Fatal(err)
	}
	accepted := call(uiprotocol.FuncCodingPRRead, args, http.StatusOK)
	if accepted.Delivery == nil || accepted.Delivery.CandidateID != loaded.Delivery.CandidateID {
		t.Fatalf("同版签收后未保留托管入口。%+v", accepted)
	}
	frozen := filepath.Join(fx.vroot, "tasks", task.TaskID, task.Runs[0].Run, "candidate", "stock.js")
	if err := os.WriteFile(frozen, []byte("unverified"), 0600); err != nil {
		t.Fatal(err)
	}
	stale := call(uiprotocol.FuncCodingPRRead, args, http.StatusOK)
	if stale.Delivery != nil || stale.Reason == "" || len(stale.Files) != 0 || stale.Diff != "" || stale.Binding != "" {
		t.Fatalf("冻结内容被篡改仍可用。%+v", stale)
	}
}

// 请求必须与同会话所见工程、交付及审批一致。重复提交仅能读取同一命令的最新状态。
func TestCodingPRBoundCommand(t *testing.T) {
	s := newBoardReviewFixture(t).svc
	out := uiprotocol.CodingPROut{WorkspaceID: "ws-a", GoalID: "one", GoalRevision: 4, Delivery: &uiprotocol.CodingPRDelivery{Version: 1}}
	f := codingforge.State{Status: "approved", Actor: "merger", Author: "author", Repository: "local/r", HeadSHA: "old", Actions: []string{"merge"}}
	s.bindCodingPR(&out, "session", "digest", f)
	a := uiprotocol.CodingPRArgs{GoalID: "one", CommandID: "merge-demo", Action: "merge", Binding: out.Binding, Confirmed: true}
	deny := func(code string) {
		t.Helper()
		if replayed, p := s.claimCodingPRCommand("session", a, out); replayed || p == nil || p.Code != code {
			t.Fatalf("拒绝预期 %s，实际 %v", code, p)
		}
	}
	s.bindCodingPR(&out, "other", "digest", f)
	deny(uiprotocol.CodeRevisionMismatch)
	f.HeadSHA = "new"
	s.bindCodingPR(&out, "session", "digest", f)
	deny(uiprotocol.CodeRevisionMismatch)
	f.Status = "open"
	s.bindCodingPR(&out, "session", "digest", f)
	a.Binding = out.Binding
	deny(uiprotocol.CodeAccessDenied)
	f.Status = "approved"
	s.bindCodingPR(&out, "session", "digest", f)
	a.Binding = out.Binding
	if replayed, p := s.claimCodingPRCommand("session", a, out); replayed || p != nil {
		t.Fatalf("首次确认被拒绝。%v", p)
	}
	deny(uiprotocol.CodeConflict)
	rec := s.codingPRCommands[a.CommandID]
	rec.done = true
	s.codingPRCommands[a.CommandID] = rec
	f.Status = "merged"
	f.Actions = nil
	s.bindCodingPR(&out, "session", "digest", f)
	if replayed, p := s.claimCodingPRCommand("session", a, out); !replayed || p != nil {
		t.Fatalf("重试未复用原回执。%v", p)
	}
	a.Action = "approve"
	deny(uiprotocol.CodeConflict)
}
