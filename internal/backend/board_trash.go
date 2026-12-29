package backend

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"teda/internal/filelock"
	"teda/internal/goalbook"
	"teda/internal/uiprotocol"
)

func isRemovalRequest(req uiprotocol.Request) bool {
	switch req.FuncName {
	case uiprotocol.FuncBoardApply:
		var args struct {
			Action string `json:"action"`
		}
		_ = json.Unmarshal(req.FuncArgs, &args)
		args.Action = strings.TrimSpace(args.Action)
		return args.Action == uiprotocol.BoardActionDeleteGoal || args.Action == uiprotocol.BoardActionRestoreGoal
	case uiprotocol.FuncBoardGet:
		var args struct {
			CheckRemoval bool `json:"check_removal"`
		}
		_ = json.Unmarshal(req.FuncArgs, &args)
		return args.CheckRemoval
	}
	return false
}

func (s *Service) boardGetTrash(ctx context.Context, st *goalbook.Store, ws uiprotocol.WorkspaceIdentityOut, args uiprotocol.BoardGetArgs) (uiprotocol.BoardOut, *uiprotocol.Problem) {
	if args.GoalID != "" || args.TopicID != "" || args.IncludeClosed || args.SuggestSuites ||
		args.Dimensions != nil || args.Docs != nil || args.Intent != "" || args.Deliverable != "" ||
		(args.Trash && args.CheckRemoval) {
		return uiprotocol.BoardOut{}, taskInvalid("回收站与工程移除检查须单独查询。")
	}
	out := trashBoard(ws)
	if args.CheckRemoval {
		if s.hasUnfinishedTask("", nil) || (s.chat != nil && s.chat.HasUnfinishedTurn("")) {
			return uiprotocol.BoardOut{}, removalWorkPending()
		}
		goals, err := st.ListGoals(goalbook.GoalFilter{})
		if err != nil {
			return uiprotocol.BoardOut{}, boardProblem(err)
		}
		for _, g := range goals {
			if g.HasUnresolvedWork(st.Now()) {
				return uiprotocol.BoardOut{}, boardProblem(goalbook.ErrGoalBusy)
			}
		}
		out.Summary.GoalCount = len(goals)
		return out, s.checkInteractionRemoval(ctx, "")
	}

	goals, err := st.ListTrashedGoals()
	if err != nil {
		return uiprotocol.BoardOut{}, boardProblem(err)
	}
	titles := map[string]string{}
	if len(goals) > 0 {
		topics, err := st.ListTopics()
		if err != nil {
			return uiprotocol.BoardOut{}, boardProblem(err)
		}
		for _, topic := range topics {
			titles[topic.ID] = topic.Title
		}
	}
	trashed := make([]uiprotocol.BoardTrashedGoal, 0, len(goals))
	for _, goal := range goals {
		trashed = append(trashed, uiprotocol.BoardTrashedGoal{
			ID: goal.ID, Title: goal.Title, TopicTitle: titles[goal.TopicID], Revision: goal.Revision, DeletedAt: *goal.DeletedAt,
		})
	}
	out.TrashedGoals = &trashed
	return out, nil
}

func (s *Service) boardApplyTrash(ctx context.Context, st *goalbook.Store, args uiprotocol.BoardApplyArgs) (uiprotocol.BoardOut, *uiprotocol.Problem) {
	only := uiprotocol.BoardApplyArgs{
		Base: args.Base, ExpectedBackendInstanceID: args.ExpectedBackendInstanceID, Action: args.Action,
		CommandID: args.CommandID, GoalID: args.GoalID, ExpectedRevision: args.ExpectedRevision, Confirmed: true,
	}
	if !reflect.DeepEqual(args, only) || args.GoalID == "" || args.ExpectedRevision == 0 {
		return uiprotocol.BoardOut{}, taskInvalid("删除或恢复需要确认、目标编号与当前修订。")
	}
	deleted := args.Action == uiprotocol.BoardActionDeleteGoal
	in := goalbook.TransitionInput{
		CommandMeta: goalbook.CommandMeta{CommandID: args.CommandID, ExpectedRevision: args.ExpectedRevision}, GoalID: args.GoalID,
	}
	if _, err := st.GetReceipt(in.CommandID); errors.Is(err, goalbook.ErrNotFound) && deleted {
		g, err := goalbook.ReadWorkspaceGoal(s.boardStateBaseDir(), s.boardWorkspaceID(), in.GoalID, s.cfg.BoardOptions...)
		if errors.Is(err, goalbook.ErrGoalTrashed) {
			return uiprotocol.BoardOut{}, errBoardRevisionMismatch()
		}
		if err != nil {
			return uiprotocol.BoardOut{}, boardProblem(err)
		}
		if g.Revision != in.ExpectedRevision {
			return uiprotocol.BoardOut{}, errBoardRevisionMismatch()
		}
		lease, err := s.reserveLiveGoalTurn(g.ID)
		if errors.Is(err, filelock.ErrWouldBlock) {
			return uiprotocol.BoardOut{}, removalWorkPending()
		}
		if err != nil {
			return uiprotocol.BoardOut{}, goalTurnStorageProblem()
		}
		defer lease.Close()
		taskIDs := make([]string, 0, len(g.TaskLinks))
		for _, link := range g.TaskLinks {
			taskIDs = append(taskIDs, link.TaskID)
		}
		if s.hasUnfinishedTask(g.ID, taskIDs) || (s.chat != nil && s.chat.HasUnfinishedTurn(g.ID)) {
			return uiprotocol.BoardOut{}, removalWorkPending()
		}
		if prob := s.checkInteractionRemoval(ctx, g.ID); prob != nil {
			return uiprotocol.BoardOut{}, prob
		}
	} else if err != nil && !errors.Is(err, goalbook.ErrNotFound) {
		return uiprotocol.BoardOut{}, boardProblem(err)
	}
	rec, err := st.SetGoalDeleted(in, deleted)
	if err != nil {
		return uiprotocol.BoardOut{}, boardProblem(err)
	}
	receipt := &uiprotocol.BoardReceipt{
		CommandID: rec.CommandID, Operation: rec.Operation, TargetID: rec.TargetID,
		Revision: rec.Revision, Replayed: rec.Replayed,
	}
	out := trashBoard(s.workspaceIdentity())
	out.Receipt = receipt
	return out, nil
}

func trashBoard(ws uiprotocol.WorkspaceIdentityOut) uiprotocol.BoardOut {
	return uiprotocol.BoardOut{
		Workspace: &ws, WorkspaceLabel: ws.Label,
		Goals: []uiprotocol.BoardGoal{}, Topics: []uiprotocol.BoardTopic{}, Suites: []uiprotocol.BoardSuiteInfo{},
	}
}

func (s *Service) hasUnfinishedTask(goalID string, taskIDs []string) bool {
	return s.tasks != nil && s.tasks.cfg.Runtime != nil && s.tasks.cfg.Runtime.HasUnfinishedTask(goalID, taskIDs)
}

func (s *Service) guardGoalNotTrashed(goalID string) *uiprotocol.Problem {
	if goalID == "" {
		return nil
	}
	_, err := goalbook.ReadWorkspaceGoal(s.boardStateBaseDir(), s.boardWorkspaceID(), goalID, s.cfg.BoardOptions...)
	if errors.Is(err, goalbook.ErrGoalTrashed) {
		return problem(uiprotocol.CodeNotFound, "此目标已移入回收站。", false)
	}
	if err != nil && !errors.Is(err, goalbook.ErrNotFound) {
		return boardProblem(err)
	}
	return nil
}

func removalWorkPending() *uiprotocol.Problem {
	return problem(uiprotocol.CodeConflict, "任务、对话或真实操作仍未结束。请先处理待办或核对结果，再重试删除。", false)
}

func (s *Service) checkInteractionRemoval(ctx context.Context, goalID string) *uiprotocol.Problem {
	if _, err := os.Lstat(filepath.Join(s.interactionRootDir(), "interaction.db")); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return interactionProblem(ctx, err)
	}
	eng, err := s.openInteractionEngineCore()
	if err != nil {
		return interactionProblem(ctx, err)
	}
	pending, err := eng.HasUnresolvedWork(ctx, goalID)
	if err != nil {
		return interactionProblem(ctx, err)
	}
	if pending {
		return removalWorkPending()
	}
	return nil
}
