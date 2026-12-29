package backend

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"teda/internal/goalbook"
	"teda/internal/presales"
	"teda/internal/uiprotocol"
)

type t67RevokeFixture struct {
	srv     *presalesDualHTTPServer
	st      *goalbook.Store
	ver     *presales.StoreVersion
	topicID string
	clk     *presalesTestClock
	wsDir   string
}

func newT67RevokeFixture(t *testing.T) *t67RevokeFixture {
	t.Helper()
	now := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	clk := newPresalesTestClock(now)
	wsDir := t.TempDir()
	stateDir := t.TempDir()
	srv := startPresalesDualServer(t, Config{
		Workspace:   wsDir,
		WorkspaceID: "ws-t67-revoke",
		StateDir:    stateDir,
		Presales:    &PresalesConfig{Now: clk.Now},
		BoardOptions: []goalbook.Option{
			goalbook.WithClock(clk.Now),
		},
	})
	ver := publishT62Store(t, srv.svc, wsDir, filepath.Join(wsDir, "stores", "s1-v1"), t62CatalogS1Spring(now, 1), true)
	st, prob := srv.svc.openBoardStore()
	if prob != nil {
		t.Fatalf("openBoardStore: %+v", prob)
	}
	topic, _, err := st.CreateTopic(goalbook.CreateTopicInput{
		CommandID: "cmd-t67-topic",
		Title:     "T67 撤权不可变来源隔离",
	})
	if err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}
	return &t67RevokeFixture{srv: srv, st: st, ver: ver, topicID: topic.ID, clk: clk, wsDir: wsDir}
}

func (f *t67RevokeFixture) createGoal(t *testing.T, id, title string, suite *goalbook.SuiteBinding) goalbook.Goal {
	t.Helper()
	g, _, err := f.st.CreateGoal(goalbook.CreateGoalInput{
		CommandID: "cmd-create-" + id,
		ID:        id,
		TopicID:   f.topicID,
		Title:     title,
		Objective: "验证撤权撤回只依据交付不可变来源",
		Initial:   goalbook.GoalActive,
		Suite:     suite,
	})
	if err != nil {
		t.Fatalf("CreateGoal %s: %v", id, err)
	}
	return g
}

func (f *t67RevokeFixture) recordPresalesDelivery(
	t *testing.T,
	goalID, cmdID, deliveryID, store, team string,
	withManifest bool,
) goalbook.Delivery {
	t.Helper()
	return f.recordPresalesDeliveryFromVersion(t, goalID, cmdID, deliveryID, store, team, f.ver, withManifest)
}

func (f *t67RevokeFixture) recordPresalesDeliveryFromVersion(
	t *testing.T,
	goalID, cmdID, deliveryID, store, team string,
	ver *presales.StoreVersion,
	withManifest bool,
) goalbook.Delivery {
	t.Helper()
	d := goalbook.Delivery{
		ID:             deliveryID,
		Kind:           "presales_draft",
		Status:         goalbook.DeliveryReady,
		Summary:        "T67 合成客服草稿 " + deliveryID,
		Draft:          "仅用于撤权回归的合成草稿正文",
		SourceRevision: fmt.Sprintf("%d", ver.Revision),
		SourceDigest:   ver.SourceDigest,
		SourceNote:     "数据源: 本店目录 | 资料修订: " + fmt.Sprintf("%d", ver.Revision),
	}
	if withManifest {
		raw, err := json.Marshal(presalesDeliveryManifestView{
			Store:          store,
			Team:           team,
			Source:         "pos-S1-v" + fmt.Sprintf("%d", ver.Revision),
			SourceRevision: fmt.Sprintf("%d", ver.Revision),
			SourceDigest:   ver.SourceDigest,
		})
		if err != nil {
			t.Fatalf("marshal manifest: %v", err)
		}
		d.Artifacts = []goalbook.ArtifactRef{{Kind: presalesManifestArtifactKind, Summary: string(raw)}}
	}
	g, _, err := f.st.RecordDelivery(goalbook.RecordDeliveryInput{
		CommandMeta: goalbook.CommandMeta{CommandID: cmdID},
		GoalID:      goalID,
		Delivery:    d,
	})
	if err != nil {
		t.Fatalf("RecordDelivery %s: %v", deliveryID, err)
	}
	for _, got := range g.Deliveries {
		if got.ID == deliveryID {
			return got
		}
	}
	t.Fatalf("recorded delivery %s not found", deliveryID)
	return goalbook.Delivery{}
}

func (f *t67RevokeFixture) recordCodingDelivery(t *testing.T, goalID, cmdID, deliveryID string) goalbook.Delivery {
	t.Helper()
	g, _, err := f.st.RecordDelivery(goalbook.RecordDeliveryInput{
		CommandMeta: goalbook.CommandMeta{CommandID: cmdID},
		GoalID:      goalID,
		Delivery: goalbook.Delivery{
			ID:         deliveryID,
			Kind:       "coding_patch",
			Status:     goalbook.DeliveryReady,
			Summary:    "T67 合成编码补丁",
			SourceNote: "数据源: 任务产物 | 修订: 2",
		},
	})
	if err != nil {
		t.Fatalf("RecordDelivery coding %s: %v", deliveryID, err)
	}
	for _, got := range g.Deliveries {
		if got.ID == deliveryID {
			return got
		}
	}
	t.Fatalf("recorded coding delivery %s not found", deliveryID)
	return goalbook.Delivery{}
}

func (f *t67RevokeFixture) revokeArgs(cmdID string, storeWide bool) uiprotocol.PresalesRevokeArgs {
	return uiprotocol.PresalesRevokeArgs{
		CommandID:            cmdID,
		ExpectedWorkspaceID:  "ws-t67-revoke",
		ExpectedSubject:      f.srv.svc.interactionSubject(),
		Confirmed:            true,
		Store:                "S1",
		Team:                 "T1",
		ExpectedRevision:     f.ver.Revision,
		ExpectedSourceDigest: f.ver.SourceDigest,
		RevokeStoreWide:      storeWide,
	}
}

func (f *t67RevokeFixture) deliveryByID(t *testing.T, goalID, deliveryID string) goalbook.Delivery {
	t.Helper()
	g, err := f.st.GetGoal(goalID)
	if err != nil {
		t.Fatalf("GetGoal %s: %v", goalID, err)
	}
	for _, d := range g.Deliveries {
		if d.ID == deliveryID {
			return d
		}
	}
	t.Fatalf("delivery %s not found in goal %s", deliveryID, goalID)
	return goalbook.Delivery{}
}

// TestPresalesRevokeStoreWideWithdrawalScope 覆盖店铺级撤权：同店其他团队一并撤回，
// 其他店铺保持 ready；旧版本仍不得误撤。
func TestPresalesRevokeStoreWideWithdrawalScope(t *testing.T) {
	ctx := context.Background()
	f := newT67RevokeFixture(t)

	sameStoreOtherTeam := f.createGoal(t, "goal-wide-s1-t2", "同店跨组店铺级撤回", nil)
	f.recordPresalesDelivery(t, sameStoreOtherTeam.ID, "cmd-dlv-wide-s1-t2", "dlv-wide-s1-t2-v1", "S1", "T2", true)
	otherStore := f.createGoal(t, "goal-wide-s2-t1", "他店不撤", nil)
	f.recordPresalesDelivery(t, otherStore.ID, "cmd-dlv-wide-s2-t1", "dlv-wide-s2-t1-v1", "S2", "T1", true)
	older := f.createGoal(t, "goal-wide-older", "店铺级旧版本不撤", nil)
	f.recordPresalesDelivery(t, older.ID, "cmd-dlv-wide-older-v1", "dlv-wide-older-v1", "S1", "T1", true)
	f.recordPresalesDelivery(t, older.ID, "cmd-dlv-wide-older-v2", "dlv-wide-older-v2", "S2", "T1", true)

	out, err := f.srv.cli.PresalesRevoke(ctx, f.revokeArgs("cmd-t67-revoke-wide", true))
	if err != nil || !out.Revoked || !out.RevokeStoreWide {
		t.Fatalf("store-wide revoke: out=%+v err=%v", out, err)
	}
	if d := f.deliveryByID(t, sameStoreOtherTeam.ID, "dlv-wide-s1-t2-v1"); d.Status != goalbook.DeliveryWithdrawn {
		t.Fatalf("店铺级撤权应撤回同店其他团队最新草稿: %+v", d)
	}
	if d := f.deliveryByID(t, otherStore.ID, "dlv-wide-s2-t1-v1"); d.Status != goalbook.DeliveryReady {
		t.Fatalf("店铺级撤权不得撤回其他店铺草稿: %+v", d)
	}
	if d := f.deliveryByID(t, older.ID, "dlv-wide-older-v1"); d.Status != goalbook.DeliveryReady {
		t.Fatalf("最新交付不属于撤权范围时不得回退撤回旧版本: %+v", d)
	}
}

// TestPresalesRevokeRejectsStaleGoalStart 覆盖撤权后旧修订开工拒绝与时序竞态：
// 撤权已推进目标修订后，旧修订开工必须被后端拒绝，且不得恢复已撤回草稿或改写目标。
func TestPresalesRevokeRejectsStaleGoalStart(t *testing.T) {
	ctx := context.Background()
	f := newT67RevokeFixture(t)
	goal := f.createGoal(t, "goal-stale-start", "撤权后旧修订开工", &goalbook.SuiteBinding{
		SuiteID: uiprotocol.SuiteCustomerServiceID, SuiteRevision: uiprotocol.SuiteCustomerServiceRev,
	})
	f.recordPresalesDelivery(t, goal.ID, "cmd-dlv-stale-start", "dlv-stale-start-v1", "S1", "T1", true)
	goalBeforeRevoke, _ := f.st.GetGoal(goal.ID)

	out, err := f.srv.cli.PresalesRevoke(ctx, f.revokeArgs("cmd-t67-stale-start-revoke", false))
	if err != nil || !out.Revoked {
		t.Fatalf("PresalesRevoke: out=%+v err=%v", out, err)
	}
	goalAfterRevoke, _ := f.st.GetGoal(goal.ID)
	if goalAfterRevoke.Revision <= goalBeforeRevoke.Revision {
		t.Fatalf("撤权撤回应推进目标修订: before=%d after=%d", goalBeforeRevoke.Revision, goalAfterRevoke.Revision)
	}

	staleArgs := presalesStartArgs(f.srv.svc.InstanceID(), "cmd-t67-stale-goal-start")
	staleArgs.TopicID = f.topicID
	staleArgs.GoalID = goal.ID
	staleArgs.ExpectedGoalRevision = goalBeforeRevoke.Revision
	if ue := callErr(t, f.srv.cli, uiprotocol.FuncGoalsStart, staleArgs); ue == nil {
		t.Fatalf("撤权后旧修订开工必须被拒绝")
	}
	goalAfterStaleStart, _ := f.st.GetGoal(goal.ID)
	if goalAfterStaleStart.Revision != goalAfterRevoke.Revision {
		t.Fatalf("旧修订开工被拒后不得改写目标: before=%d after=%d", goalAfterRevoke.Revision, goalAfterStaleStart.Revision)
	}
	if d := f.deliveryByID(t, goal.ID, "dlv-stale-start-v1"); d.Status != goalbook.DeliveryWithdrawn {
		t.Fatalf("旧修订开工被拒后不得恢复已撤回草稿: %+v", d)
	}
}
