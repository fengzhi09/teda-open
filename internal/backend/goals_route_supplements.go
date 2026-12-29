package backend

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"teda/internal/goalbook"
	"teda/internal/uiprotocol"
)

const goalRouteSupplementsMaxBytes = 32 << 10

type goalRouteSupplement struct {
	CommandID     string `json:"command_id"`
	Text          string `json:"text"`
	GoalRevision  uint64 `json:"goal_revision"`
	SpecRevision  uint64 `json:"spec_revision"`
	Authorization string `json:"authorization"`
}

var goalRouteSupplementLocks = newKeyedLockTable()

func (s *Service) goalRouteSupplementLocation(owner goalRouteOwner, goalID string, specRevision uint64) (string, string) {
	dir := filepath.Join(s.boardStateBaseDir(), s.boardWorkspaceID(), "goal-route-supplements")
	// A Web session remains the same across refresh. Window and L4 attribution bind
	// admission to one command but are not the user principal of the target facts.
	scope := strings.Join([]string{s.instanceID, s.interactionSubject(), owner.channel, owner.session, owner.generation, goalID, strconv.FormatUint(specRevision, 10)}, "\x00")
	return dir, shortHash("goal-", scope, 32) + ".json"
}

func readGoalRouteSupplements(path string) ([]goalRouteSupplement, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > goalRouteSupplementsMaxBytes {
		return nil, errors.New("invalid goal supplement file")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var records []goalRouteSupplement
	if err := json.Unmarshal(raw, &records); err != nil {
		return nil, err
	}
	for _, record := range records {
		if !validGoalTurnCommandID(record.CommandID) || record.SpecRevision == 0 ||
			record.GoalRevision == 0 || strings.TrimSpace(record.Text) == "" || record.Authorization == "" {
			return nil, errors.New("invalid goal supplement record")
		}
	}
	return records, nil
}

func (s *Service) saveGoalRouteSupplement(batch []goalRouteSupplement, dir, name string, fact goalRouteSupplement) *uiprotocol.Problem {
	for _, record := range batch {
		if record.CommandID == fact.CommandID {
			if record != fact {
				return goalRoutingAccessDenied()
			}
			return nil
		}
	}
	raw, err := json.Marshal(append(batch, fact))
	if err != nil {
		return goalTurnStorageProblem()
	}
	if len(raw) > goalRouteSupplementsMaxBytes {
		return problem(uiprotocol.CodeBudgetExceeded, "目标待核对的补充超过保存上限。请先核对现有补充。", false)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil || writeChatHistoryAtomic(dir, name, raw) != nil {
		return goalTurnStorageProblem()
	}
	return nil
}

func (s *Service) carryGoalRouteSupplements(ctx context.Context, g goalbook.Goal, agent string, owner goalRouteOwner, items []goalContextItem) ([]goalContextItem, *uiprotocol.Problem) {
	if g.Status != goalbook.GoalActive || g.DraftActivationRevision == 0 ||
		(owner.channel == "web" && (owner.session == "" || owner.generation == "")) {
		return items, nil
	}
	dir, name := s.goalRouteSupplementLocation(owner, g.ID, g.SpecRevision)
	records, err := readGoalRouteSupplements(filepath.Join(dir, name))
	if err != nil {
		return nil, goalTurnStorageProblem()
	}
	if len(records) == 0 {
		return items, nil
	}
	authorization, err := s.chatGoalScope(ctx, g, agent, false)
	if err != nil {
		return nil, goalTurnStorageProblem()
	}
	for _, record := range records {
		if record.SpecRevision != g.SpecRevision || record.GoalRevision >= g.DraftActivationRevision ||
			record.Authorization != authorization {
			continue
		}
		items = append(items, goalContextItem{
			GoalConversationSource: uiprotocol.GoalConversationSource{
				Kind: "confirmed_user_input", Source: "goal_route", Ref: record.CommandID,
				Revision: record.SpecRevision, Reason: "accepted_under_current_scope",
			},
			Text: record.Text,
		})
	}
	return items, nil
}

func (s *Service) routedDraftSupplement(ctx context.Context, a uiprotocol.ChatSendArgs, g goalbook.Goal,
	record *goalRouteRecord) (*goalRouteSupplement, *uiprotocol.Problem) {
	if record.out.Action != uiprotocol.GoalRouteExisting || g.Status != goalbook.GoalDraft {
		return nil, nil
	}
	text := sanitizeChatHistoryText(a.Text)
	if strings.TrimSpace(text) == "" || text == g.Objective {
		return nil, nil
	}
	authorization, err := s.chatGoalScope(ctx, g, a.AgentRef, false)
	if err != nil {
		return nil, goalTurnStorageProblem()
	}
	return &goalRouteSupplement{
		CommandID: a.CommandID, Text: text, GoalRevision: g.Revision, SpecRevision: g.SpecRevision,
		Authorization: authorization,
	}, nil
}

func (s *Service) sendAndRememberRoutedDraft(ctx context.Context, a uiprotocol.ChatSendArgs,
	g goalbook.Goal, record *goalRouteRecord, send func() (uiprotocol.ChatOut, *uiprotocol.Problem)) (uiprotocol.ChatOut, *uiprotocol.Problem) {
	fact, p := s.routedDraftSupplement(ctx, a, g, record)
	if p != nil {
		return uiprotocol.ChatOut{}, p
	}
	if fact == nil {
		return send()
	}
	dir, name := s.goalRouteSupplementLocation(record.owner, g.ID, g.SpecRevision)
	unlock := goalRouteSupplementLocks.lock(filepath.Join(dir, name))
	defer unlock()

	records, err := readGoalRouteSupplements(filepath.Join(dir, name))
	if err != nil {
		return uiprotocol.ChatOut{}, goalTurnStorageProblem()
	}
	// Check capacity before queueing the conversation to avoid admitting a supplement
	// that cannot be offered again at review. Actual persistence follows admission.
	if raw, err := json.Marshal(append(slices.Clone(records), *fact)); err != nil || len(raw) > goalRouteSupplementsMaxBytes {
		return uiprotocol.ChatOut{}, problem(uiprotocol.CodeBudgetExceeded, "目标补充超过保存上限。", false)
	}
	out, p := send()
	if p != nil {
		return out, p
	}
	record.pendingSupplement = fact
	if p := s.saveGoalRouteSupplement(records, dir, name, *fact); p != nil {
		return out, p
	}
	record.pendingSupplement = nil
	return out, nil
}

func (s *Service) retryRoutedSupplement(record *goalRouteRecord) *uiprotocol.Problem {
	if record.pendingSupplement == nil {
		return nil
	}
	dir, name := s.goalRouteSupplementLocation(record.owner, record.out.GoalID, record.pendingSupplement.SpecRevision)
	unlock := goalRouteSupplementLocks.lock(filepath.Join(dir, name))
	defer unlock()
	records, err := readGoalRouteSupplements(filepath.Join(dir, name))
	if err != nil {
		return goalTurnStorageProblem()
	}
	if p := s.saveGoalRouteSupplement(records, dir, name, *record.pendingSupplement); p != nil {
		return p
	}
	record.pendingSupplement = nil
	return nil
}
