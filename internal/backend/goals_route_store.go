package backend

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"teda/internal/uiprotocol"
)

type goalRouteJournalEntry struct {
	Instance     string   `json:"instance"`
	TextDigest   [32]byte `json:"text_digest"`
	Action       string   `json:"action,omitempty"`
	GoalID       string   `json:"goal_id,omitempty"`
	GoalRevision uint64   `json:"goal_revision,omitempty"`
}

func (s *Service) goalRouteJournalLocation(command string) (string, string) {
	dir := filepath.Join(s.boardStateBaseDir(), s.boardWorkspaceID(), "goal-route-receipts")
	return dir, shortHash("command-", command, 32) + ".json"
}

func (s *Service) goalRouteRecorded(command string) (bool, *uiprotocol.Problem) {
	if !validGoalTurnCommandID(command) {
		return false, nil
	}
	dir, name := s.goalRouteJournalLocation(command)
	_, err := os.Lstat(filepath.Join(dir, name))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, goalTurnStorageProblem()
	}
	return true, nil
}

func (s *Service) reserveGoalRoute(command string, text [32]byte) *uiprotocol.Problem {
	dir, name := s.goalRouteJournalLocation(command)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return goalTurnStorageProblem()
	}
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, os.ErrExist) {
		return problem(uiprotocol.CodeConflict, "此提交仍有旧归属记录。请刷新后使用新的命令号。", false)
	}
	if err != nil {
		return goalTurnStorageProblem()
	}
	writeErr := json.NewEncoder(f).Encode(goalRouteJournalEntry{Instance: s.instanceID, TextDigest: text})
	syncErr, closeErr := f.Sync(), f.Close()
	if writeErr != nil || syncErr != nil || closeErr != nil {
		return goalTurnStorageProblem()
	}
	d, err := os.Open(dir)
	if err != nil {
		return goalTurnStorageProblem()
	}
	defer d.Close()
	if d.Sync() != nil {
		return goalTurnStorageProblem()
	}
	return nil
}

func (s *Service) finishGoalRoute(out uiprotocol.GoalsRouteOut, text [32]byte) *uiprotocol.Problem {
	dir, name := s.goalRouteJournalLocation(out.CommandID)
	entry := goalRouteJournalEntry{
		Instance: s.instanceID, TextDigest: text, Action: out.Action,
		GoalID: out.GoalID, GoalRevision: out.GoalRevision,
	}
	raw, err := json.Marshal(entry)
	if err != nil || writeChatHistoryAtomic(dir, name, raw) != nil {
		return goalTurnStorageProblem()
	}
	return nil
}
