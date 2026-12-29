package backend

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"teda/internal/l3model"
	"teda/internal/uiprotocol"
)

func TestPresalesOpeningMaterialLifetime(t *testing.T) {
	const words = "身高 165，体重 55 公斤，D17 想买一条上班穿，300 元以内，白色没有就选红色。我穿多大？"
	const draft = "仅凭身高体重还不能选码，方便量一下净胸围和净腰围，告诉我厘米数吗？"
	const rest = `"fit":{"styles":["D17"],"primary_color":"白","fallback_colors":["红"],"quantity":1},"budget_fen":30000,"evidence":{"styles":"D17","primary_color":"白色","fallback_colors":"白色没有就选红色","quantity":"买一条","budget_fen":"300 元以内"}}`
	prefix := fmt.Sprintf(`{"operation":"recommend","store_target":"local","opening":{"purpose":"fit","quote":"我穿多大","ask":"measurements","draft":%q},`, draft)

	for _, tc := range []struct {
		name, change, terminalCode string
	}{
		{name: "team-revoke", change: "revoke", terminalCode: uiprotocol.CodeRevisionMismatch},
		{name: "store-revoke", change: "revoke-store", terminalCode: uiprotocol.CodeRevisionMismatch},
		{name: "replace", change: "replace", terminalCode: uiprotocol.CodeRevisionMismatch},
		{name: "other-store-revoke", change: "other-store"},
		{name: "other-team-revoke", change: "other-team"},
		{name: "same-version-publish", change: "publish"},
		{name: "cancel", change: "cancel"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			allowTail, stopModel := make(chan struct{}), make(chan struct{})
			modelCanceled := make(chan struct{})
			var calls atomic.Int32
			model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) != 1 {
					t.Error("同一咨询重复请求模型")
					return
				}
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%q}}]}\n\n", prefix)
				w.(http.Flusher).Flush()
				select {
				case <-allowTail:
				case <-stopModel:
					return
				case <-r.Context().Done():
					close(modelCanceled)
					return
				}
				fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%q},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", rest)
			}))
			t.Cleanup(model.Close)
			defer close(stopModel)

			now := time.Date(2026, 12, 14, 20, 0, 0, 0, time.UTC)
			ws := t.TempDir()
			l3Path := filepath.Join(t.TempDir(), "l3.json")
			if err := os.WriteFile(l3Path, mustJSON(t, l3model.Config{Mode: l3model.ModeIndependent,
				Model: l3model.ModelConfig{BaseURL: model.URL + "/v1", Model: "opening-lifetime"},
			}), 0o600); err != nil {
				t.Fatal(err)
			}
			srv := startPresalesDualServer(t, Config{Workspace: ws, WorkspaceID: "ws-opening-lifetime", StateDir: t.TempDir(),
				Presales: &PresalesConfig{Now: func() time.Time { return now }}, L3ConfigPath: l3Path,
			})
			fixture := readWomenswearFixture(t)
			spec := fixture.store(t, now, "W07", "P", "甲")
			ver := publishT62Store(t, srv.svc, ws, filepath.Join(ws, "v1"), spec, true)
			revoke := uiprotocol.PresalesRevokeArgs{
				CommandID: "revoke", ExpectedBackendInstanceID: srv.svc.InstanceID(), ExpectedWorkspaceID: srv.svc.boardWorkspaceID(),
				ExpectedSubject: srv.svc.presalesSubject(), Confirmed: true, Store: ver.Store, Team: ver.Team,
				ExpectedRevision: ver.Revision, ExpectedSourceDigest: ver.SourceDigest,
			}
			if tc.change == "other-store" {
				other := publishT62Store(t, srv.svc, ws, filepath.Join(ws, "other"), t62CatalogS1Spring(now, 1), false)
				revoke.Store, revoke.Team = other.Store, other.Team
				revoke.ExpectedRevision, revoke.ExpectedSourceDigest = other.Revision, other.SourceDigest
			}
			if tc.change == "other-team" {
				revoke.Team = "T2"
			}
			revoke.RevokeStoreWide = tc.change == "revoke-store"

			interpret := true
			args := uiprotocol.GoalsStartArgs{
				CommandID: "lifetime", ExpectedBackendInstanceID: srv.svc.InstanceID(), ExpectedWorkspaceID: srv.svc.boardWorkspaceID(),
				Confirmed: true, TopicTitle: "单店咨询", SuiteID: uiprotocol.SuiteCustomerServiceID, SuiteRevision: uiprotocol.SuiteCustomerServiceRev,
				Draft:    uiprotocol.GoalStartDraft{Title: "尺码咨询", Objective: words},
				Presales: &uiprotocol.PresalesDemandArgs{InterpretObjective: &interpret},
			}
			ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
			defer cancel()
			resp := requestPresalesOpening(t, srv, ctx, args)
			dec := json.NewDecoder(resp.Body)
			var opening uiprotocol.GoalsStartOpeningEvent
			if resp.Header.Get("Content-Type") != uiprotocol.GoalsStartStreamMediaType ||
				dec.Decode(&opening) != nil || opening.Type != uiprotocol.GoalsStartEventOpening || opening.Draft != draft {
				t.Fatal("模型终态暂扣时未收到完整首句")
			}

			switch tc.change {
			case "revoke", "revoke-store", "other-store":
				out, _ := callPresalesWebOK[uiprotocol.PresalesRevokeOut](t, srv, uiprotocol.FuncPresalesRevoke, revoke)
				if !out.Revoked || out.ActiveAffected != (tc.change != "other-store") {
					t.Fatalf("撤权确认范围错误，active_affected=%v", out.ActiveAffected)
				}
			case "other-team":
				if status, _ := srv.callWebRaw(uiprotocol.FuncPresalesRevoke, revoke); status != http.StatusForbidden {
					t.Fatalf("未获授权团队的同店撤权应被拒绝，status=%d", status)
				}
			case "replace", "publish":
				dir := "v1"
				if tc.change == "replace" {
					dir = "v2"
					spec.Revision++
					writeT62StoreDir(t, filepath.Join(ws, dir), spec)
				}
				pf, _ := callPresalesWebOK[uiprotocol.PresalesPreflightOut](t, srv, uiprotocol.FuncPresalesPreflight, uiprotocol.PresalesPreflightArgs{
					ExpectedBackendInstanceID: revoke.ExpectedBackendInstanceID, ExpectedWorkspaceID: revoke.ExpectedWorkspaceID,
					ExpectedSubject: revoke.ExpectedSubject, RootRef: "workspace", SubDir: dir, Store: spec.Store, Team: spec.Team, Brands: spec.Brands, Revision: spec.Revision,
				})
				out, _ := callPresalesWebOK[uiprotocol.PresalesPublishOut](t, srv, uiprotocol.FuncPresalesPublish, uiprotocol.PresalesPublishArgs{
					CommandID: "publish", ExpectedBackendInstanceID: revoke.ExpectedBackendInstanceID,
					ExpectedWorkspaceID: revoke.ExpectedWorkspaceID, ExpectedSubject: revoke.ExpectedSubject,
					Confirmed: true, RootRef: "workspace", SubDir: dir, Store: spec.Store, Team: spec.Team, Brands: spec.Brands,
					Revision: spec.Revision, SourceDigest: pf.Preflight.SourceDigest, PreflightDigest: pf.Preflight.PreflightDigest,
				})
				if out.Version.Revision != spec.Revision {
					t.Fatalf("未发布指定修订，revision=%d", out.Version.Revision)
				}
			case "cancel":
				cancel()
			}

			if tc.terminalCode != "" || tc.change == "cancel" {
				deadline := time.AfterFunc(2*time.Second, cancel)
				defer deadline.Stop()
				select {
				case <-modelCanceled:
				case <-time.After(time.Second):
					t.Fatal("模型终态仍暂扣，上游请求未及时取消")
				}
				if tc.change == "cancel" {
					readArgs := uiprotocol.PresalesStartReadArgs{
						ExpectedBackendInstanceID: args.ExpectedBackendInstanceID,
						ExpectedWorkspaceID:       args.ExpectedWorkspaceID,
						CommandID:                 args.CommandID,
						GoalID:                    opening.GoalID,
					}
					end := time.Now().Add(time.Second)
					for {
						out, raw := callPresalesWebOK[uiprotocol.PresalesStartReadOut](t, srv, uiprotocol.FuncPresalesStartRead, readArgs)
						if out.State == uiprotocol.PresalesStartStateCanceled && out.ResultID == "" && calls.Load() == 1 {
							break
						}
						if out.State != uiprotocol.PresalesStartStateInFlight || time.Now().After(end) {
							t.Fatalf("用户取消应按原命令查到 canceled，且没有结果或第二笔模型调用: calls=%d body=%s", calls.Load(), raw)
						}
						time.Sleep(10 * time.Millisecond)
					}
					return
				}
				var terminal uiprotocol.GoalsStartErrorEvent
				if err := dec.Decode(&terminal); err != nil || terminal.Type != uiprotocol.GoalsStartEventError ||
					terminal.Error.Error.Code != tc.terminalCode || terminal.Error.RequestID != "opening-test" {
					t.Fatalf("未收到唯一失效终末，type=%q code=%q err=%v", terminal.Type, terminal.Error.Error.Code, err)
				}
				t.Log("模型尾段仍暂扣，收到 opening → error，模型连接已取消")
			} else {
				select {
				case <-modelCanceled:
					t.Fatal("有效授权的模型请求被无关资料操作取消")
				case <-time.After(100 * time.Millisecond):
				}
				close(allowTail)
				var terminal uiprotocol.GoalsStartResultEvent
				var result uiprotocol.GoalsStartOut
				if err := dec.Decode(&terminal); err != nil || terminal.Type != uiprotocol.GoalsStartEventResult ||
					json.Unmarshal(terminal.Result, &result) != nil || result.Presales == nil ||
					result.Presales.Status != uiprotocol.GoalsStartPresalesStatusAskUser || result.GoalID != opening.GoalID {
					t.Fatalf("有效咨询未沿原流程收口，type=%q err=%v", terminal.Type, err)
				}
			}
			if err := dec.Decode(new(json.RawMessage)); err != io.EOF {
				t.Fatalf("终末后仍有事件或流未关闭，err=%v", err)
			}
			if calls.Load() != 1 {
				t.Fatalf("模型调用次数=%d，预期 1", calls.Load())
			}
			if tc.terminalCode != "" {
				board, prob := srv.svc.openBoardStore()
				if prob != nil {
					t.Fatal(prob)
				}
				goal, err := board.GetGoal(opening.GoalID)
				if err != nil || len(goal.Deliveries) != 0 || len(goal.Runs) != 0 {
					t.Fatalf("已失效咨询仍进入正式查证或生成交付，runs=%d deliveries=%d err=%v",
						len(goal.Runs), len(goal.Deliveries), err)
				}
				receipt, found, prob := srv.svc.loadGoalStartReceipt(args.CommandID)
				if prob != nil || !found || receipt.GoalID != opening.GoalID || receipt.Completed {
					t.Fatal("撤下首句后，启动回执应仍指向原目标且未完成")
				}
			}
		})
	}
}
