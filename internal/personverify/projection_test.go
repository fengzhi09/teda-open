package personverify

import (
	"bytes"
	"context"
	"testing"
	"time"
)

func scopeOf(cfg HostConfig) PersonScope {
	b := cfg.Binding
	return PersonScope{PersonID: b.PersonID, GoalID: b.GoalID, GoalRevision: b.GoalRevision, TaskID: b.TaskID}
}

// TestProjectReadOnlyStrictScope 揭示未发布、范围越界或权威变化仍泄露待办字段，以及投影写账本的真实故障。
func TestProjectReadOnlyStrictScope(t *testing.T) {
	ctx := context.Background()
	cfg := testHost()
	now := time.Unix(1000, 0)
	eng, auth, store := newTestEngine(t, cfg)
	cfg = useRef(auth, cfg, "req-proj")
	scope := scopeOf(cfg)

	// 未发布无数据。
	if p, ok := eng.Project(ctx, scope, "req-proj", now); ok || p != (Projection{}) {
		t.Fatalf("unpublished projection must be empty, got %+v %v", p, ok)
	}
	if _, err := eng.PublishOrGet(ctx, "req-proj", now); err != nil {
		t.Fatal(err)
	}
	before, err := store.View(ctx)
	if err != nil {
		t.Fatal(err)
	}
	p, ok := eng.Project(ctx, scope, "req-proj", now)
	if !ok {
		t.Fatal("matching published record must project")
	}
	if p.RequestRef != "req-proj" || p.GoalID != "goal-a" || p.GoalRevision != 3 || p.TaskID != "task-a" ||
		p.Requester != "bot-1" || p.ServiceName != "本机虚构短信服务" || p.Purpose != "order-confirm" ||
		p.Method != MethodSMS || p.Status != StatusPending || !p.ExpiresAt.Equal(now.Add(600*time.Second)) || !p.Cancellable {
		t.Fatalf("projection fields mismatch: %+v", p)
	}
	after, err := store.View(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("projection must not modify ledger")
	}

	// 本人/原目标/修订/任务任一不符均无数据。
	badScopes := []PersonScope{
		{PersonID: "person-2", GoalID: scope.GoalID, GoalRevision: scope.GoalRevision, TaskID: scope.TaskID},
		{PersonID: scope.PersonID, GoalID: "goal-other", GoalRevision: scope.GoalRevision, TaskID: scope.TaskID},
		{PersonID: scope.PersonID, GoalID: scope.GoalID, GoalRevision: scope.GoalRevision + 1, TaskID: scope.TaskID},
		{PersonID: scope.PersonID, GoalID: scope.GoalID, GoalRevision: scope.GoalRevision, TaskID: "task-other"},
		{PersonID: "", GoalID: scope.GoalID, GoalRevision: scope.GoalRevision, TaskID: scope.TaskID},
	}
	for _, bad := range badScopes {
		if p, ok := eng.Project(ctx, bad, "req-proj", now); ok || p != (Projection{}) {
			t.Fatalf("out-of-scope projection must be empty for %+v, got %+v", bad, p)
		}
	}

	// 到期后状态为 expired 且不可取消。
	expiredNow := now.Add(600 * time.Second)
	if p, ok := eng.Project(ctx, scope, "req-proj", expiredNow); !ok || p.Status != StatusExpired || p.Cancellable {
		t.Fatalf("expired projection mismatch: %+v %v", p, ok)
	}

	// 取消由受信宿主调用 Engine.Cancel；随后投影显示 cancelled 且不可取消。
	if v, err := eng.Cancel(ctx, "req-proj", now); err != nil || v.Status != StatusCancelled {
		t.Fatalf("cancel: %v %v", v, err)
	}
	if p, ok := eng.Project(ctx, scope, "req-proj", now); !ok || p.Status != StatusCancelled || p.Cancellable {
		t.Fatalf("cancelled projection mismatch: %+v %v", p, ok)
	}

	// 撤权后无数据。
	revoked := cfg
	revoked.Binding.Revoked = true
	auth.Set(revoked, true)
	if p, ok := eng.Project(ctx, scope, "req-proj", now); ok || p != (Projection{}) {
		t.Fatalf("revoked authority must yield no data, got %+v", p)
	}
}
