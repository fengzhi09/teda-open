package backend

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"unicode"

	"teda/internal/codingforge"
	"teda/internal/goalbook"
	"teda/internal/uiprotocol"
	"teda/internal/verification"
)

func codingPRRoute(write bool) routeHandler {
	return func(ctx context.Context, s *Service, raw []byte, base baseArgsView) (any, *uiprotocol.Problem) {
		keys := []string{"api_version", "request_id", "expected_backend_instance_id", "expected_workspace_id", "goal_id"}
		if write {
			keys = append(keys, "command_id", "binding", "action", "comment", "confirmed")
		}
		var a uiprotocol.CodingPRArgs
		if !validRequestKeys(raw, keys) || decodeArgs(raw, &a) != nil || a.GoalID == "" || validateChatGoalIDArg(a.GoalID) != nil {
			return nil, taskInvalid("请核对编程工作台请求及目标。")
		}
		b, ok := ctx.Value(webProjectReadBindingKey{}).(webProjectReadBinding)
		if !ok || b.scope == "" || b.active == nil || !b.active() || clientChannelOf(ctx) != "web" || len(s.cfg.AllowFiles) != 0 ||
			b.workspaceID == "" || a.ExpectedWorkspaceID != b.workspaceID || b.workspaceID != s.boardWorkspaceID() ||
			b.instanceID != s.instanceID || a.ExpectedBackendInstanceID != s.instanceID {
			return nil, problem(uiprotocol.CodeAccessDenied, "请从当前工程重新打开编程工作台。", false)
		}
		if p := s.guardBoardWritable(); p != nil {
			return nil, p
		}
		if write {
			if p := validateCodingPRAction(a); p != nil {
				return nil, p
			}
			unlock, err := lockCodingGoalContext(ctx, b.workspaceID+":"+a.GoalID)
			if err != nil {
				return nil, mapError(ctx, err, "目标正在处理其他请求，请刷新。")
			}
			defer unlock()
		}
		out, p := s.codingPR(ctx, b, a, write)
		if p != nil {
			return nil, p
		}
		if !b.active() {
			return nil, problem(uiprotocol.CodeBackendChanged, "工程会话已变化，请刷新查看实际托管结果。", false)
		}
		return withBase(out, base, s.instanceID), nil
	}
}

func validateCodingPRAction(a uiprotocol.CodingPRArgs) *uiprotocol.Problem {
	if !a.Confirmed || !validGoalTurnCommandID(a.CommandID) || !verification.IsSHA256Hex(a.Binding) {
		return taskInvalid("请刷新并明确确认本次托管操作。")
	}
	switch a.Action {
	case "create", "merge":
		if a.Comment != "" {
			return taskInvalid("仅审查可附带意见。")
		}
	case "approve", "request_changes":
		if a.Action == "request_changes" && strings.TrimSpace(a.Comment) == "" {
			return taskInvalid("请说明需要修改的内容。")
		}
		if len(a.Comment) > 1024 || redactChatHistoryText(a.Comment) != a.Comment ||
			strings.ContainsFunc(a.Comment, func(r rune) bool {
				return unicode.IsControl(r) && r != '\n' && r != '\t' || r == unicode.ReplacementChar
			}) {
			return taskInvalid("审查意见最多 1024 字节，请勿包含凭据。")
		}
	default:
		return taskInvalid("不支持此托管操作。")
	}
	return nil
}

func (s *Service) codingPR(ctx context.Context, b webProjectReadBinding, a uiprotocol.CodingPRArgs, write bool) (uiprotocol.CodingPROut, *uiprotocol.Problem) {
	var out uiprotocol.CodingPROut
	readGoal := func() (goalbook.Goal, error) {
		return goalbook.ReadWorkspaceGoal(s.boardStateBaseDir(), b.workspaceID, a.GoalID, s.cfg.BoardOptions...)
	}
	g, err := readGoal()
	if err != nil {
		return out, boardProblem(err)
	}
	if !isCodingSuiteBound(g) {
		return out, problem(uiprotocol.CodeAccessDenied, "当前目标未绑定编程套件。", false)
	}
	if p := s.checkCodingSuiteAccess(ctx); p != nil {
		return out, p
	}
	out = uiprotocol.CodingPROut{
		WorkspaceID: b.workspaceID, GoalID: g.ID, GoalRevision: g.Revision, SuiteID: g.Suite.SuiteID,
		Title: g.Title, Objective: g.Objective, Acceptance: g.Acceptance, Constraints: g.Constraints,
	}
	candidate, p := s.codingPRDelivery(ctx, g, &out)
	if p != nil {
		if write || p.Code == uiprotocol.CodeAccessDenied {
			return out, p
		}
		out.Reason = p.Message
		return out, nil
	}
	review := out.Binding
	out.Binding = ""
	client, err := codingforge.Open(b.workspaceID)
	if err == nil && redactChatHistoryText(candidate.Title) != candidate.Title {
		return out, problem(uiprotocol.CodeSecretRejected, "目标标题疑似包含凭据，已停止托管操作。", false)
	}
	var state codingforge.State
	if err == nil {
		state, err = client.Read(ctx, candidate)
	}
	current, readErr := readGoal()
	if readErr != nil || current.Revision != g.Revision || !isCodingSuiteBound(current) || !b.active() {
		return out, problem(uiprotocol.CodeRevisionMismatch, "目标或会话已变化，请重新核对交付。", false)
	}
	if p := s.checkCodingSuiteAccess(ctx); p != nil {
		return out, p
	}
	if err != nil {
		p = forgeProblem(err)
		if write {
			return out, p
		}
		out.Reason = p.Message
		return out, nil
	}
	s.bindCodingPR(&out, b.scope, review, state)
	if !write {
		return out, nil
	}
	out.CommandID = a.CommandID
	replayed, p := s.claimCodingPRCommand(b.scope, a, out)
	if p != nil || replayed {
		return out, p
	}
	result, err := client.Apply(ctx, candidate, codingforge.Action{
		Kind: a.Action, ReviewID: state.ReviewID, BaseSHA: state.BaseSHA, HeadSHA: state.HeadSHA, Number: state.Number, Comment: a.Comment, CommandID: a.CommandID,
	})
	if err != nil {
		return out, forgeProblem(err)
	}
	s.mu.Lock()
	rec := s.codingPRCommands[a.CommandID]
	rec.done = true
	s.codingPRCommands[a.CommandID] = rec
	s.mu.Unlock()
	s.bindCodingPR(&out, b.scope, review, result)
	return out, nil
}

// 会话、原目标与独验版本、操作者、仓库、分支和审查状态必须与读时完全相同。
func (s *Service) bindCodingPR(out *uiprotocol.CodingPROut, scope, review string, state codingforge.State) {
	forge := uiprotocol.CodingPRForge(state)
	if forge.Actions == nil {
		forge.Actions = []string{}
	}
	out.Forge = &forge
	mac := hmac.New(sha256.New, s.codingPRKey[:])
	_ = json.NewEncoder(mac).Encode([]any{scope, review, out.WorkspaceID, out.GoalID, out.GoalRevision, out.Delivery, forge})
	out.Binding = hex.EncodeToString(mac.Sum(nil))
}

// 回执只记本实例请求摘要，不保存代码、评语和凭据。重启后旧会话及签发的绑定一起失效。
type codingPRCommand struct {
	digest [sha256.Size]byte
	done   bool
}

func (s *Service) claimCodingPRCommand(scope string, a uiprotocol.CodingPRArgs, out uiprotocol.CodingPROut) (bool, *uiprotocol.Problem) {
	f := out.Forge
	raw, _ := json.Marshal([]any{scope, a.GoalID, a.Action, a.Binding, a.Comment, out.GoalRevision, out.Delivery, f.Actor, f.Role, f.Repository})
	digest := sha256.Sum256(raw)
	s.mu.Lock()
	defer s.mu.Unlock()
	if prior, exists := s.codingPRCommands[a.CommandID]; exists {
		if prior.digest != digest {
			return false, problem(uiprotocol.CodeConflict, "此指令已对应另一份确认，请重新核对。", false)
		}
		if !prior.done {
			return false, problem(uiprotocol.CodeConflict, "已提交过本次请求，请先刷新确认实际结果。", false)
		}
		return true, nil
	}
	if !hmac.Equal([]byte(a.Binding), []byte(out.Binding)) {
		return false, problem(uiprotocol.CodeRevisionMismatch, "托管分支、审核结果或交付版本已变化，请刷新并重新确认。", false)
	}
	if !slices.Contains(f.Actions, a.Action) || a.Action == "merge" && f.Status != "approved" || (a.Action == "approve" || a.Action == "request_changes") && strings.EqualFold(f.Author, f.Actor) {
		return false, problem(uiprotocol.CodeAccessDenied, "当前身份或审核状态不允许此操作。", false)
	}
	if s.codingPRCommands == nil {
		s.codingPRCommands = make(map[string]codingPRCommand)
	}
	if len(s.codingPRCommands) >= 4096 {
		return false, problem(uiprotocol.CodeBudgetExceeded, "本次后台托管指令已满，请重启后台。", false)
	}
	s.codingPRCommands[a.CommandID] = codingPRCommand{digest: digest}
	return false, nil
}

func forgeProblem(err error) *uiprotocol.Problem {
	switch {
	case errors.Is(err, codingforge.ErrUnconfigured):
		return problem(uiprotocol.CodeCapabilityUnavailable, "当前工程未配置本机托管，可在这里查看已验收的交付。", false)
	case errors.Is(err, codingforge.ErrDenied):
		return problem(uiprotocol.CodeAccessDenied, "当前目标、托管身份或文件范围未获授权。", false)
	case errors.Is(err, codingforge.ErrInvalid):
		return problem(uiprotocol.CodeInvalidArgument, "请核对本机托管配置与交付。基线最多 512 个普通文件，变更仅支持文本，不含可执行文件和流水线配置。", false)
	case errors.Is(err, codingforge.ErrConflict):
		return problem(uiprotocol.CodeConflict, codingforge.ErrConflict.Error(), false)
	default:
		return problem(uiprotocol.CodeDependencyUnavailable, codingforge.ErrUnavailable.Error(), false)
	}
}
