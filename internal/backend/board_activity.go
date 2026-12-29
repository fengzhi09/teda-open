package backend

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"teda/internal/goalbook"
	"teda/internal/uiprotocol"
)

const (
	boardActivityPageSize    = 20
	boardActivityMaxPageSize = 50
	boardActivityCursorTTL   = 2 * time.Minute
)

var boardActivityGoalID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,95}$`)

type boardActivityCursor struct {
	Scope    string `json:"s"`
	Snapshot string `json:"v"`
	Offset   int    `json:"o"`
	EventSeq uint64 `json:"e,omitempty"`
	Expires  int64  `json:"x"`
}

func guardBoardActivityScope(args uiprotocol.BoardActivityArgs, workspaceID, instanceID string) *uiprotocol.Problem {
	if !validWorkspaceID(args.ExpectedWorkspaceID) || args.ExpectedBackendInstanceID == "" {
		return taskInvalid("运行摘要请求需要有效的工作区和后台实例。")
	}
	if args.ExpectedWorkspaceID != workspaceID {
		return problem(uiprotocol.CodeAccessDenied, "运行摘要所属工作区与已授权工程不匹配。", false)
	}
	return guardInstance(instanceID, args.ExpectedBackendInstanceID)
}

func (s *Service) boardActivity(ctx context.Context, args uiprotocol.BoardActivityArgs) (uiprotocol.BoardActivityOut, *uiprotocol.Problem) {
	var out uiprotocol.BoardActivityOut
	if prob := guardBoardActivityScope(args, s.boardWorkspaceID(), s.instanceID); prob != nil {
		return out, prob
	}
	if len(s.cfg.AllowFiles) != 0 {
		return out, problem(uiprotocol.CodeAccessDenied, "当前会话的文件授权不包含工程运行摘要。", false)
	}
	if s.cfg.WorkspaceMode == WorkspaceModeLegacyMultiProject || len(s.cfg.LegacyWorkspaceProbes) != 0 {
		return out, problem(uiprotocol.CodeInvalidState, "请先绑定独立工程再读取运行摘要。", false)
	}
	var sessionScope string
	var active func() bool
	if clientChannelOf(ctx) == "web" {
		binding, ok := ctx.Value(webProjectReadBindingKey{}).(webProjectReadBinding)
		sessionScope = binding.scope
		if !ok || sessionScope == "" {
			return out, problem(uiprotocol.CodeAccessDenied, "运行摘要需要有效的工程网页会话。", false)
		}
		if prob := guardBoardActivityScope(args, binding.workspaceID, binding.instanceID); prob != nil {
			return out, prob
		}
		active = binding.active
	} else {
		sessionScope = "native"
		active = func() bool { return !s.isClosed() }
	}
	if !active() {
		return out, activitySessionChanged()
	}
	if args.Limit < 0 || args.Limit > boardActivityMaxPageSize || len(args.Cursor) > 640 ||
		(args.GoalID == "") != (args.GoalRevision == 0) || (args.GoalID != "" && !boardActivityGoalID.MatchString(args.GoalID)) {
		return out, taskInvalid("请提供有效的目标编号、修订及分页参数。")
	}
	limit := args.Limit
	if limit == 0 {
		limit = boardActivityPageSize
	}

	scope := activityDigest([]any{sessionScope, s.instanceID, args.ExpectedWorkspaceID, args.GoalID, args.GoalRevision, limit})
	cursor, prob := s.parseActivityCursor(args.Cursor, scope)
	if prob != nil {
		return out, prob
	}
	goals, seq, err := goalbook.ReadWorkspaceGoals(s.boardStateBaseDir(), s.boardWorkspaceID(), s.cfg.BoardOptions...)
	if err != nil {
		return out, boardProblem(err)
	}
	reader := newBoardActivityReader(s)
	defer reader.close()

	out = uiprotocol.BoardActivityOut{WorkspaceID: s.boardWorkspaceID(), Goals: []uiprotocol.BoardActivityGoal{}}
	if args.GoalID == "" {
		out, prob = s.boardActivityList(ctx, reader, out, goals, seq, cursor, limit)
	} else {
		pos := slices.IndexFunc(goals, func(g goalbook.Goal) bool { return g.ID == args.GoalID })
		if pos < 0 {
			return out, problem(uiprotocol.CodeNotFound, "当前工作区找不到指定目标。", false)
		}
		goal := goals[pos]
		if goal.Revision != args.GoalRevision {
			return out, errBoardRevisionMismatch()
		}
		out, prob = s.boardActivityDetail(ctx, reader, out, goal, cursor, limit)
	}
	if !active() {
		return uiprotocol.BoardActivityOut{}, activitySessionChanged()
	}
	if prob == nil && !reader.grantsStillCurrent(ctx) {
		return uiprotocol.BoardActivityOut{}, problem(uiprotocol.CodeAccessDenied, "读取期间的套件授权已变化。请重新读取工程摘要。", false)
	}
	return out, prob
}

func (s *Service) boardActivityList(ctx context.Context, reader *boardActivityReader, out uiprotocol.BoardActivityOut, goals []goalbook.Goal, seq uint64, cursor boardActivityCursor, limit int) (uiprotocol.BoardActivityOut, *uiprotocol.Problem) {
	snapshot := fmt.Sprint(seq)
	if (cursor.Snapshot != "" && cursor.Snapshot != snapshot) || cursor.Offset > len(goals) {
		return out, activityPageChanged()
	}
	end := min(cursor.Offset+limit, len(goals))
	for _, g := range goals[cursor.Offset:end] {
		if ctx.Err() != nil {
			return out, mapError(ctx, ctx.Err(), "运行摘要读取已取消。")
		}
		run := reader.currentRun(ctx, g)
		out.Goals = append(out.Goals, reader.summary(ctx, g, run))
	}
	if end < len(goals) {
		cursor.Snapshot, cursor.Offset = snapshot, end
		out.NextCursor = s.signActivityCursor(cursor)
	}
	return out, nil
}

func (s *Service) boardActivityDetail(ctx context.Context, reader *boardActivityReader, out uiprotocol.BoardActivityOut, goal goalbook.Goal, cursor boardActivityCursor, limit int) (uiprotocol.BoardActivityOut, *uiprotocol.Problem) {
	run := reader.currentRun(ctx, goal)
	summary := reader.summary(ctx, goal, run)
	summary.Facts = reader.facts(goal, run)
	evidence := reader.evidence(ctx, goal, run)
	snapshot := activityDigest([]any{goal.Revision, run.version(), run.epoch(), evidence})
	if (cursor.Snapshot != "" && cursor.Snapshot != snapshot) || cursor.Offset > len(evidence) {
		return out, activityPageChanged()
	}
	end := min(cursor.Offset+limit, len(evidence))
	summary.Evidence = evidence[cursor.Offset:end]
	more := end < len(evidence)
	if !more && run.run != nil && limit > len(summary.Evidence) {
		events, nextSeq, hasMore := reader.events(ctx, run, cursor.EventSeq, limit-len(summary.Evidence))
		summary.Evidence = append(summary.Evidence, events...)
		cursor.EventSeq, more = nextSeq, hasMore
	} else if !more && run.run != nil {
		events, _, hasMore := reader.events(ctx, run, cursor.EventSeq, 1)
		more = len(events) > 0 || hasMore
	}
	// Check the target revision again after reading detached runtime evidence.
	current, err := goalbook.ReadWorkspaceGoal(s.boardStateBaseDir(), out.WorkspaceID, goal.ID, s.cfg.BoardOptions...)
	if err != nil {
		return out, boardProblem(err)
	}
	if current.Revision != goal.Revision {
		return out, errBoardRevisionMismatch()
	}
	if !reader.runBindingStillCurrent(ctx, run) {
		return out, activityPageChanged()
	}
	if ctx.Err() != nil {
		return out, mapError(ctx, ctx.Err(), "运行摘要读取已取消。")
	}
	if more {
		cursor.Snapshot, cursor.Offset = snapshot, end
		out.NextCursor = s.signActivityCursor(cursor)
	}
	out.Goals = append(out.Goals, summary)
	return out, nil
}

func activityDigest(v any) string {
	raw, _ := json.Marshal(v)
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:])
}

func activitySessionChanged() *uiprotocol.Problem {
	return problem(uiprotocol.CodeBackendChanged, "运行摘要会话已变更。请重新选择工程。", false)
}

func activityPageChanged() *uiprotocol.Problem {
	return problem(uiprotocol.CodeRevisionMismatch, "运行摘要页已失效。请从第一页重新读取。", false)
}

func (s *Service) parseActivityCursor(token, scope string) (boardActivityCursor, *uiprotocol.Problem) {
	now := time.Now().UTC()
	cursor := boardActivityCursor{Scope: scope, Expires: now.Add(boardActivityCursorTTL).Unix()}
	if token == "" {
		return cursor, nil
	}
	encoded, signature, _ := strings.Cut(token, ".")
	body, bodyErr := base64.RawURLEncoding.DecodeString(encoded)
	mac, macErr := base64.RawURLEncoding.DecodeString(signature)
	if bodyErr != nil || macErr != nil || !hmac.Equal(mac, s.activityCursorMAC(body)) || json.Unmarshal(body, &cursor) != nil {
		return cursor, taskInvalid("运行摘要分页凭据无效。")
	}
	if cursor.Scope != scope {
		return cursor, problem(uiprotocol.CodeAccessDenied, "分页凭据与当前会话、工程或目标不匹配。", false)
	}
	if now.Unix() >= cursor.Expires {
		return cursor, activityPageChanged()
	}
	return cursor, nil
}

func (s *Service) signActivityCursor(cursor boardActivityCursor) string {
	body, _ := json.Marshal(cursor)
	return base64.RawURLEncoding.EncodeToString(body) + "." + base64.RawURLEncoding.EncodeToString(s.activityCursorMAC(body))
}

func (s *Service) activityCursorMAC(body []byte) []byte {
	mac := hmac.New(sha256.New, s.boardActivityKey[:])
	_, _ = mac.Write(body)
	return mac.Sum(nil)
}
