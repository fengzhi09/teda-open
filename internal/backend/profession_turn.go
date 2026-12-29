package backend

import (
	"context"

	"teda/internal/conversation"
	"teda/internal/uiprotocol"
)

// Both direct goal chat and web-routed follow-ups pass here after the standard
// goal and budget checks. An implicit goal or another adviser cannot opt in.
func (s *Service) professionTurn(ctx context.Context, a uiprotocol.ChatSendArgs, opts conversation.SendOptions) (*conversation.ProfessionTurn, *uiprotocol.Problem) {
	if a.AgentRef != conversation.AgentRefL3Model || a.GoalID == "" || clientChannelOf(ctx) != "web" || responseViewOf(ctx) == viewLegacy ||
		opts.GoalContext == nil || opts.GoalContext.GoalID != a.GoalID || (a.DraftAnswer != nil && a.DraftAnswer.Cancel) {
		return nil, nil
	}
	webActive, _ := ctx.Value(chatWebAdmissionKey{}).(func() bool)
	if webActive == nil || !webActive() {
		return nil, nil
	}
	model, ok := s.professionModel()
	if !ok {
		return nil, nil
	}
	dir, err := s.professionDirectory(false)
	// A workspace with no usable private state root cannot opt in. Do not block
	// an existing chat merely because its host cannot install private roles.
	if err != nil {
		return nil, nil
	}
	c, err := readProfessionCatalog(dir)
	if err != nil {
		return nil, professionStoreProblem()
	}
	binding, ok := c.Bindings[a.GoalID]
	if !ok {
		return nil, nil
	}
	if !s.matchesImportScope(c, a.GoalID, binding.Version) {
		return nil, problem(uiprotocol.CodeAccessDenied, "目标套件与当前指引不符，请先在职业包中停用旧指引。", false)
	}
	if binding.Model != professionModelID(model) {
		return nil, problem(uiprotocol.CodeInvalidState, "本机模型已变更，请重新核对或停用当前职业包。", false)
	}
	load := func(turnCtx context.Context) (string, bool) {
		lock, p := lockProfessionCatalog(turnCtx, dir)
		if p != nil {
			return "", false
		}
		defer lock.Close()
		live, err := readProfessionCatalog(dir)
		if err != nil || live.Bindings[a.GoalID] != binding || !webActive() || !s.matchesImportScope(live, a.GoalID, binding.Version) {
			return "", false
		}
		text, err := readProfessionText(dir, binding.Version)
		if err != nil {
			return "", false
		}
		if live.LastUsed[a.GoalID] != binding.Version {
			live.LastUsed[a.GoalID] = binding.Version
			if writeProfessionCatalog(dir, live) != nil {
				return "", false
			}
		}
		return text, true
	}
	return &conversation.ProfessionTurn{Version: binding.Version, Generation: binding.Generation, Model: model.Model, BaseURL: model.BaseURL, Load: load}, nil
}
