package backend

import (
	"strconv"
	"strings"
	"time"

	"teda/internal/uiprotocol"
)

const (
	observationSnapshotTTL       = 5 * time.Minute
	observationSnapshotCacheSize = 8
	observationSnapshotTaskLimit = 20000
)

type observationSnapshot struct {
	events     []uiprotocol.ObservationEvent
	through    uint64
	historyGap bool
	expires    time.Time
}

func (s *Service) observationSnapshot(out uiprotocol.ObservationListOut, args uiprotocol.ObservationListArgs, root string, limit int) (uiprotocol.ObservationListOut, *uiprotocol.Problem) {
	if args.Source != uiprotocol.ObservationTaskRuntime || args.Advance || args.AfterSeq != 0 || args.ThroughSeq != nil {
		return out, taskInvalid("在途快照需要任务运行时来源，且仅接受快照游标。")
	}
	if args.Cursor != "" {
		id, offset, snapshot, ok := s.loadObservationSnapshot(args)
		if !ok {
			return out, problem(uiprotocol.CodeSnapshotExpired, "在途快照已失效，请重新获取。", false)
		}
		return s.observationSnapshotPage(out, args, snapshot, id, offset, limit), nil
	}
	snapshot, err := s.tasks.cfg.Runtime.LifecycleSnapshot(root)
	if err != nil {
		return out, problem(uiprotocol.CodeDependencyUnavailable, "任务快照暂不可读。", true)
	}
	if len(snapshot.Tasks) > observationSnapshotTaskLimit {
		return out, problem(uiprotocol.CodeBudgetExceeded, "在途任务数超过单份观察快照上限。", false)
	}
	for _, task := range snapshot.Tasks {
		appendTaskObservation(&out, task)
	}
	stored := observationSnapshot{
		events: out.Events, through: snapshot.ThroughSeq, historyGap: out.HistoryGap, expires: time.Now().Add(observationSnapshotTTL),
	}
	id := ""
	if len(stored.events) > limit {
		id = randomHex(16)
		if !s.storeObservationSnapshot(id, stored) {
			return out, problem(uiprotocol.CodeInvalidState, "后台已关闭。", false)
		}
	}
	return s.observationSnapshotPage(out, args, stored, id, 0, limit), nil
}

func (s *Service) observationSnapshotPage(out uiprotocol.ObservationListOut, args uiprotocol.ObservationListArgs, snapshot observationSnapshot, id string, offset, limit int) uiprotocol.ObservationListOut {
	end := min(offset+limit, len(snapshot.events))
	out.Events = snapshot.events[offset:end:end]
	out.NextSeq, out.ThroughSeq, out.HistoryGap = snapshot.through, snapshot.through, snapshot.historyGap
	out.HasMore = end < len(snapshot.events)
	if out.HasMore {
		payload := "snapshot:" + id + ":" + strconv.Itoa(end)
		out.NextCursor = payload + "." + s.signObservationCursor(args, payload)
	} else {
		out.NextCursor = s.encodeObservationCursor(args, observationCursor{snapshot.through, snapshot.through})
	}
	return out
}

func (s *Service) loadObservationSnapshot(args uiprotocol.ObservationListArgs) (string, int, observationSnapshot, bool) {
	var snapshot observationSnapshot
	payload, sig, ok := strings.Cut(args.Cursor, ".")
	if !ok || len(args.Cursor) > 256 || !constantTimeEqual(sig, s.signObservationCursor(args, payload)) {
		return "", 0, snapshot, false
	}
	fields := strings.Split(payload, ":")
	if len(fields) != 3 || fields[0] != "snapshot" {
		return "", 0, snapshot, false
	}
	id := fields[1]
	offset, err := strconv.Atoi(fields[2])
	s.mu.Lock()
	defer s.mu.Unlock()
	snapshot, ok = s.observationSnapshots[id]
	if !ok || s.closed || !time.Now().Before(snapshot.expires) || err != nil || offset < 1 || offset >= len(snapshot.events) {
		return "", 0, observationSnapshot{}, false
	}
	return id, offset, snapshot, true
}

func (s *Service) storeObservationSnapshot(id string, snapshot observationSnapshot) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for id, item := range s.observationSnapshots {
		if !now.Before(item.expires) {
			delete(s.observationSnapshots, id)
		}
	}
	if s.closed {
		return false
	}
	if len(s.observationSnapshots) >= observationSnapshotCacheSize {
		var oldestID string
		var oldest time.Time
		for id, item := range s.observationSnapshots {
			if oldestID == "" || item.expires.Before(oldest) {
				oldestID, oldest = id, item.expires
			}
		}
		delete(s.observationSnapshots, oldestID)
	}
	if s.observationSnapshots == nil {
		s.observationSnapshots = make(map[string]observationSnapshot)
	}
	s.observationSnapshots[id] = snapshot
	return true
}
