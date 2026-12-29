package conversation

import (
	"context"
	"errors"
	"strings"
	"testing"

	"teda/internal/boxlite"
)

func TestBoxLiteAdviserSeparatesRejectedDispatchFromUnconfirmedStop(t *testing.T) {
	owner := NewOwner(t.Context())
	t.Cleanup(owner.Close)
	var launches int
	empty := false
	owner.ConfigureAdviserSandbox(AdviserSandboxConfig{
		Required: true,
		BoxLiteAgents: map[string]BoxLiteAdviser{
			"mcode": {
				Agent: "mcode", Model: "adviser-only",
				Forward: func(context.Context, boxlite.Call) (boxlite.Reply, error) { return boxlite.Reply{}, nil },
				Run: func(_ context.Context, turn boxlite.Turn) (boxlite.Report, error) {
					launches++
					// The first run never reached allocation. The second reached allocation without returning a stop receipt.
					return boxlite.Report{NotDispatched: launches == 1}, errors.New("/private/model/key")
				},
				CheckNoGuest: func(context.Context) (bool, error) { return empty, nil },
			},
		},
	})
	send := func(ref, id string) Snapshot {
		t.Helper()
		snap, err := owner.Send("mcode", ref, id, id)
		if err != nil {
			t.Fatal(err)
		}
		return waitStage(t, owner, snap.ConversationRef, StageFailed)
	}
	rejected := send("", "rejected")
	ref := rejected.ConversationRef
	if !rejected.Process.StopConfirmed || rejected.Process.State != ProcessStateTerminated ||
		!strings.Contains(rejected.Error, "未派发") || strings.Contains(rejected.Error, "/private") {
		t.Fatalf("已确认未派发的运行应当可重试：%+v", rejected)
	}
	unknown := send(ref, "unknown")
	id := unknown.Process.Handle
	if unknown.Process.StopConfirmed || unknown.Process.State != ProcessStateStopUnconfirmed ||
		id == rejected.Process.Handle || !strings.Contains(unknown.Error, id) || strings.Contains(unknown.Error, "/private") {
		t.Fatalf("应保留脱敏回收状态及运行标识：%+v", unknown)
	}
	if replay, _, err := owner.PreflightSend("mcode", ref, "unknown", "unknown", SendOptions{}); err != nil || !replay {
		t.Fatalf("未知回收状态仍能重放原收据：%v, %v", replay, err)
	}
	for _, candidate := range []string{ref, ""} {
		if _, _, err := owner.PreflightSend("mcode", candidate, "next", "next", SendOptions{}); !errors.Is(err, ErrStopUnconfirmed) {
			t.Fatalf("预检不得透过未知回收状态：%v", err)
		}
		if _, err := owner.Send("mcode", candidate, "next", "next"); !errors.Is(err, ErrStopUnconfirmed) {
			t.Fatalf("发送不得透过未知回收状态：%v", err)
		}
	}
	after, err := owner.GetAndCheckReclamation(t.Context(), ref)
	if err != nil || after.Process.StopConfirmed || launches != 2 || len(after.Entries) != len(unknown.Entries) {
		t.Fatalf("刷新不能重复派发或在缺少回执时清除锁定：%+v %v", after, err)
	}
	empty = true
	after, err = owner.GetAndCheckReclamation(t.Context(), ref)
	if err != nil || !after.Process.StopConfirmed || after.Stage != StageFailed || after.Process.Handle != id || len(owner.UnconfirmedStops()) != 0 {
		t.Fatalf("原轮仍应为失败，且回收应已确认：%+v %v", after, err)
	}
	if _, _, err := owner.PreflightSend("mcode", ref, "next", "next", SendOptions{}); err != nil {
		t.Fatalf("核实回收后可重新发送：%v", err)
	}
	empty = false
	unknown = send(ref, "close-unknown")
	if err := owner.CloseConversation(ref); !errors.Is(err, ErrStopUnconfirmed) {
		t.Fatalf("关闭应报告仍未确认的回收：%v", err)
	}
	closed, err := owner.Get(ref)
	if err != nil || closed.Stage != StageClosed || !strings.Contains(closed.Error, unknown.Process.Handle) {
		t.Fatalf("关闭后仍可核对原运行：%+v %v", closed, err)
	}
	empty = true
	if records := owner.ReconcileProcesses(t.Context()); len(records) != 0 {
		t.Fatalf("来宾清单为空时应核实关闭：%+v", records)
	}

}
