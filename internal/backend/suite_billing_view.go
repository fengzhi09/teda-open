package backend

import (
	"context"
	"errors"
	"strconv"
	"strings"

	"teda/internal/goalbook"
	"teda/internal/suitebilling"
	"teda/internal/uiprotocol"
)

func suiteBillingCallNotFound() *uiprotocol.Problem {
	return problem(uiprotocol.CodeNotFound, "当前目标没有可核对的该笔套件调用。", false)
}

func (s *Service) suiteBillingGet(ctx context.Context, args uiprotocol.SuiteBillingGetArgs) (out uiprotocol.SuiteBillingGetOut, prob *uiprotocol.Problem) {
	channel := clientChannelOf(ctx)
	if (channel != "native" && channel != "web") || len(s.cfg.AllowFiles) > 0 {
		return out, problem(uiprotocol.CodeAccessDenied, "当前访问范围不能查看套件账单。", false)
	}
	if s.cfg.SuiteBilling == nil || s.workspaceIdentity().ReadOnly {
		return out, problem(uiprotocol.CodeDependencyUnavailable, "当前工作区没有可查询的套件账本。", false)
	}
	if strings.TrimSpace(args.GoalID) == "" || strings.TrimSpace(args.InvocationID) == "" {
		return out, problem(uiprotocol.CodeInvalidArgument, "请指定目标和原业务调用编号。", false)
	}
	workspace := s.boardWorkspaceID()
	goal, err := goalbook.ReadWorkspaceGoal(s.boardStateBaseDir(), workspace, args.GoalID, s.cfg.BoardOptions...)
	if errors.Is(err, goalbook.ErrNotFound) {
		return out, suiteBillingCallNotFound()
	}
	if err != nil {
		return out, boardProblem(err)
	}
	for _, run := range goal.Runs {
		if run.InvocationID == args.InvocationID {
			return s.suiteBillingForGoalRun(ctx, workspace, goal.ID, run)
		}
	}
	return out, suiteBillingCallNotFound()
}

func (s *Service) suiteBillingForGoalRun(
	ctx context.Context, workspace, goalID string, run goalbook.RunRecord,
) (out uiprotocol.SuiteBillingGetOut, prob *uiprotocol.Problem) {
	detail, err := s.cfg.SuiteBilling.CallDetail(ctx, workspace, run.InvocationID)
	if errors.Is(err, suitebilling.ErrNotFound) {
		return out, suiteBillingCallNotFound()
	}
	if err != nil {
		return out, suiteBillingProblem(err)
	}
	request := detail.Original.Request
	if request.Selection != run.SuiteTarget {
		return out, suiteBillingCallNotFound()
	}
	if run.Kind == uiprotocol.SuiteCustomerServiceID {
		state, issue := s.loadPresalesStateReadOnly()
		if issue != nil || state.Mode != uiprotocol.PresalesModeFormal || state.ActiveStore == "" || state.ActiveTeam == "" {
			return out, suiteBillingCallNotFound()
		}
		scope := suitebilling.Digest([]byte(state.ActiveStore + "\x00" + state.ActiveTeam))
		if request.Authorization != "presales:"+goalID+":"+scope ||
			(run.ContextDigest != "" && run.ContextDigest != request.InputDigest) {
			return out, suiteBillingCallNotFound()
		}
	} else {
		if run.TaskID == "" || s.tasks == nil || s.tasks.cfg.Runtime == nil {
			return out, suiteBillingCallNotFound()
		}
		task, err := s.tasks.cfg.Runtime.Get(ctx, run.TaskID)
		if err != nil || !s.taskBelongsToWorkspace(task) || codingTaskGoalID(task) != goalID ||
			task.CodingInvocationID != run.InvocationID || request.Selection != task.CodingSuiteTarget {
			return out, suiteBillingCallNotFound()
		}
	}
	return projectSuiteBillingCall(detail, goalID, s.cfg.Workspace), nil
}

func projectSuiteBillingCall(detail suitebilling.CallDetail, goalID, workspaceRoot string) uiprotocol.SuiteBillingGetOut {
	original := detail.Original
	target := original.Request.Target
	out := uiprotocol.SuiteBillingGetOut{
		GoalID: goalID, InvocationID: original.Request.InvocationID,
		ReceiptID: original.ID, Status: string(original.Status),
		PublisherID: target.PublisherID, SuiteID: target.SuiteID, SuiteRevision: target.Revision, Entry: target.Entry,
		PriceRevision: original.Price.Revision, Currency: original.Price.Currency,
		OriginalMinor: strconv.FormatInt(detail.OriginalMinor, 10), NetMinor: strconv.FormatInt(detail.NetMinor, 10),
		Revision: detail.Revision, Lines: make([]uiprotocol.SuiteBillingLineOut, 0, len(detail.Lines)),
	}
	for _, line := range detail.Lines {
		item := uiprotocol.SuiteBillingLineOut{
			At: stamp(line.At), Kind: line.Kind, Minor: strconv.FormatInt(line.Minor, 10),
			Reference: sanitizeUsageText(line.Reference, "", workspaceRoot),
		}
		if adjustment := line.Adjustment; adjustment != nil {
			item.Reason = sanitizeUsageText(adjustment.Reason, "", workspaceRoot)
			item.Evidence = sanitizeUsageText(adjustment.Evidence, "", workspaceRoot)
		}
		out.Lines = append(out.Lines, item)
	}
	for _, basis := range detail.Basis {
		out.Basis = append(out.Basis, uiprotocol.SuiteBillingBasisOut{
			At: stamp(basis.At), Kind: basis.Kind, Feature: sanitizeUsageText(basis.Feature, "", workspaceRoot),
			PriceRevision: sanitizeUsageText(basis.PriceRevision, "", workspaceRoot),
			Currency:      basis.Currency, Minor: strconv.FormatInt(basis.Minor, 10),
		})
	}
	return out
}
