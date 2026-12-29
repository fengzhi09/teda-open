package backend

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"teda/internal/builtins"
	"teda/internal/conversation"
	"teda/internal/goalbook"
	"teda/internal/goalcheck"
	"teda/internal/resource"
	"teda/internal/uiprotocol"
)

type chatWebAdmissionKey struct{}

func (s *Service) readChatConsultationGoal(goalID string, revision uint64) (goalbook.Goal, *uiprotocol.Problem) {
	var zero goalbook.Goal
	if prob := s.guardInteractionWritable(); prob != nil {
		return zero, prob
	}
	g, err := goalbook.ReadWorkspaceGoal(s.boardStateBaseDir(), s.boardWorkspaceID(), goalID, s.cfg.BoardOptions...)
	if err != nil {
		return zero, boardProblem(err)
	}
	if revision != 0 && g.Revision != revision {
		return zero, errBoardRevisionMismatch()
	}
	if g.PendingQuestion != nil {
		return zero, errBoardPendingQuestion()
	}
	if g.Status != goalbook.GoalActive {
		return zero, problem(uiprotocol.CodeInvalidState, "目标当前无法进入方案审核。", false)
	}
	return g, nil
}

func (s *Service) prepareChatGoalConsultation(ctx context.Context, g goalbook.Goal, agentRef, retestID string, proposal bool) (*conversation.GoalConsultation, *uiprotocol.Problem) {
	workspace := s.boardWorkspaceID()
	owner := goalRoutingOwner(ctx, "")
	readItems := func(ctx context.Context, goal goalbook.Goal) ([]goalContextItem, *uiprotocol.Problem) {
		items := s.goalConsultationItems(ctx, goal)
		if proposal && retestID == "" {
			return s.carryGoalRouteSupplements(ctx, goal, agentRef, owner, items)
		}
		return items, nil
	}
	items, p := readItems(ctx, g)
	if p != nil {
		return nil, p
	}
	var basis goalRetestBasis
	var retestText string
	if retestID != "" {
		var p *uiprotocol.Problem
		basis, p = s.readGoalRetestBasis(ctx, g, retestID)
		if p != nil {
			return nil, p
		}
		spec, err := goalcheck.Spec(basis.assertions)
		if err != nil {
			return nil, goalTurnStorageProblem()
		}
		retestText = spec
	}
	prompt := formatGoalConsultation(items)
	if prompt == "" {
		return nil, problem(uiprotocol.CodeInvalidArgument, "当前目标资料超过顾问上下文上限。", false)
	}
	if retestText != "" {
		prompt += "\n[原授权的公开断言及其文件范围。只提出修正步骤，原名称、路径、检查要求和预期值保持原样。]\n" + retestText
	}
	scope, err := s.chatGoalOfferScope(ctx, g, agentRef)
	if err != nil {
		return nil, goalTurnStorageProblem()
	}
	webAdmission, _ := ctx.Value(chatWebAdmissionKey{}).(func() bool)
	return &conversation.GoalConsultation{
		GoalID: g.ID, Revision: g.Revision, Scope: scope, Prompt: prompt, RetestSelectionID: retestID,
		Coding: g.Suite != nil && g.Suite.SuiteID == builtins.SuiteCodingID,
		Admit: func(turnCtx context.Context) bool {
			if webAdmission != nil && !webAdmission() {
				return false
			}
			turnCtx = withClientChannel(turnCtx, owner.channel)
			current, ok := s.currentChatConsultationGoal(turnCtx, workspace, g.ID, g.Revision, scope, agentRef)
			if !ok {
				return false
			}
			liveItems, p := readItems(turnCtx, current)
			if p != nil || !slices.Equal(liveItems, items) {
				return false
			}
			if retestID == "" {
				return true
			}
			live, p := s.readGoalRetestBasis(turnCtx, current, retestID)
			return p == nil && reflect.DeepEqual(live, basis)
		},
	}, nil
}

func (s *Service) currentChatConsultationGoal(ctx context.Context, workspace, goalID string, revision uint64, scope, agentRef string) (goalbook.Goal, bool) {
	if ctx.Err() != nil || s.isClosed() || workspace != s.boardWorkspaceID() {
		return goalbook.Goal{}, false
	}
	g, prob := s.readChatConsultationGoal(goalID, revision)
	if prob != nil {
		return goalbook.Goal{}, false
	}
	liveScope, err := s.chatGoalOfferScope(ctx, g, agentRef)
	return g, err == nil && liveScope == scope
}

func (s *Service) chatGoalOfferScope(ctx context.Context, g goalbook.Goal, agentRef string) (string, error) {
	return s.chatGoalScope(ctx, g, agentRef, true)
}

func (s *Service) chatGoalScope(ctx context.Context, g goalbook.Goal, agentRef string, pinRevision bool) (string, error) {
	grants, err := s.readLiveActiveGrants(ctx, g.ID, g.Revision)
	if err != nil {
		return "", err
	}
	stamp, err := s.chatGoalSuiteStamp(ctx, g)
	if err != nil {
		return "", err
	}
	cfg := s.chat.L3Config()
	sandbox := s.ChatSandbox()
	box := sandbox.BoxLiteAgents[agentRef]
	revision := ""
	if pinRevision {
		revision = strconv.FormatUint(g.Revision, 10)
	}
	scope := []string{s.boardWorkspaceID(), cleanRealPath(s.cfg.Workspace), s.workspaceIdentity().ConfigRevision, s.interactionSubject(),
		revision, agentRef, cfg.Mode, cfg.Model.Model, cfg.Model.BaseURL, cfg.Adviser.AgentRef, cfg.Adviser.Model,
		string(sandbox.EffectiveMode()), box.Agent, box.Model, box.ScopeRevision, stamp}
	grantHashes := make([]string, 0, len(grants))
	for _, grant := range grants {
		raw, err := json.Marshal(grant)
		if err != nil {
			return "", err
		}
		grantHashes = append(grantHashes, shortHash("", string(raw), 32))
	}
	slices.Sort(grantHashes)
	raw, _ := json.Marshal(append(scope, grantHashes...))
	return shortHash("", string(raw), 32), nil
}

// Absence of a visible suite still permits consultation. Its authorization generation is
// checked so an offer produced with a previous appointment cannot become current again.
func (s *Service) chatGoalSuiteStamp(ctx context.Context, g goalbook.Goal) (string, error) {
	if g.Suite == nil {
		return "", nil
	}
	pkg, known := builtins.PackageID(g.Suite.SuiteID)
	if !known {
		return "unavailable", nil
	}
	dir := s.boardBuiltinsResourceDir()
	if _, err := os.Stat(filepath.Join(dir, "relations.db")); errors.Is(err, os.ErrNotExist) {
		return "unavailable", nil
	} else if err != nil {
		return "", err
	}
	cat, err := resource.OpenReadOnly(ctx, dir)
	if err != nil {
		return "", err
	}
	defer cat.Close()
	caller := resource.Caller{Role: resource.RoleReader, WorkspaceID: s.boardWorkspaceID()}
	items, err := cat.Search(ctx, caller, resource.SearchRequest{Source: builtins.SourceBuiltin, PackageID: pkg})
	if err != nil {
		return "", err
	}
	for _, item := range items {
		if strconv.Itoa(item.Ref.Revision) != g.Suite.SuiteRevision {
			continue
		}
		stamp, err := cat.WorkspaceGrantStamp(ctx, caller, item.Ref)
		if err != nil {
			return "", err
		}
		return string(stamp[:]), nil
	}
	return "unavailable", nil
}

func (s *Service) projectChatGoalOffer(ctx context.Context, snap conversation.Snapshot, goalID string) *uiprotocol.ChatGoalOffer {
	if snap.GoalOffer == nil || !snap.VisibleInScope(managerChatScope(ctx)) {
		return nil
	}
	out := chatGoalOfferOut(snap.GoalOffer, snap.ConversationRef, snap.AgentRef)
	binding := snap.GoalContext
	if binding == nil {
		return out
	}
	if goalID != "" && strings.TrimSpace(goalID) != binding.GoalID {
		return nil
	}
	if !binding.Admit(ctx) {
		return nil
	}
	g, prob := s.readChatConsultationGoal(binding.GoalID, binding.Revision)
	if prob != nil {
		return nil
	}
	bindProposedDraft(out, g)
	if binding.RetestSelectionID != "" {
		basis, p := s.readGoalRetestBasis(ctx, g, binding.RetestSelectionID)
		if p != nil {
			return nil
		}
		out.Draft, p = goalRetestDraft(g)
		if p != nil {
			return nil
		}
		out.RetestSelectionID = binding.RetestSelectionID
		out.Assertions = projectGoalRetestAssertions(basis.assertions)
		out.TargetFiles = goalcheck.AssertionPaths(basis.assertions)
		out.Presales = nil
	}
	return out
}

func bindProposedDraft(out *uiprotocol.ChatGoalOffer, g goalbook.Goal) {
	out.SourceGoalID, out.SourceGoalRevision = g.ID, g.Revision
	out.Draft.Title, out.Draft.Objective = g.Title, g.Objective
	out.Draft.Constraints = appendGoalSuggestions(g.Constraints, out.Draft.Constraints)
	out.Draft.Acceptance = appendGoalSuggestions(g.Acceptance, out.Draft.Acceptance)
	out.Draft.RequiredChecks = protocolRequiredChecks(g.RequiredChecks)
}

func appendGoalSuggestions(confirmed, suggested []string) []string {
	out := slices.Clone(confirmed)
	for _, item := range suggested {
		if !slices.Contains(out, item) {
			out = append(out, item)
		}
	}
	return out
}
