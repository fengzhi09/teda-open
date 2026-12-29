package backend

import (
	"context"
	"errors"
	"slices"

	"teda/internal/feedback"
	"teda/internal/uiprotocol"
)

// collabReview 是 ui.collab.review 的只读入口：只经可信 native 频道，不写入、不统计、不创建账本。
func (s *Service) collabReview(ctx context.Context, _ uiprotocol.CollabReviewArgs) (uiprotocol.CollabReviewOut, *uiprotocol.Problem) {
	var zero uiprotocol.CollabReviewOut
	if clientChannelOf(ctx) != "native" {
		return zero, problem(uiprotocol.CodeAccessDenied, "协作复核只接受可信本地调用。", false)
	}
	cfg, project, prob := s.collabReadBinding(ctx)
	if prob != nil {
		return zero, prob
	}
	roots := slices.Clone(s.roots)
	for _, workspace := range s.tasks.cfg.Workspaces {
		roots = append(roots, workspace.Root)
		for _, readable := range workspace.ReadOnly {
			roots = append(roots, readable.Path)
		}
	}
	identity := feedback.HostIdentity{WorkspaceID: cfg.WorkspaceID, ProjectID: project.Ref, ProjectRoot: cleanRealPath(project.Root), ReadRoots: roots}
	// 首读只验证反馈读授权；ErrNotReady 出现在该检查之后，仅记为缺口，此时 binding 留空。
	binding := ""
	page, err := feedback.PageHostWindow(ctx, identity, "", 0, nil, 0)
	if prob := collabReviewFeedbackProblem(err); prob != nil {
		return zero, prob
	}
	if err == nil {
		binding = page.Binding
	}
	// 末次反馈读沿用首读绑定：已绑定后绑定消失或变化、首读未就绪而末读已就绪，均不下发结果；首末都未就绪才计入反馈缺口，但仍须通过末次核权。
	last, err := feedback.PageHostWindow(ctx, identity, binding, 0, nil, 0)
	if prob := collabReviewFeedbackProblem(err); prob != nil {
		return zero, prob
	}
	notReady, bound := errors.Is(err, feedback.ErrNotReady), binding != ""
	var gaps []string
	switch {
	case notReady && !bound:
		gaps = []string{uiprotocol.CollabReviewGapDailySealsUnavailable, uiprotocol.CollabReviewGapFeedbackNotReady}
	case notReady, !bound, last.Binding != binding:
		return zero, problem(uiprotocol.CodeConflict, "反馈绑定状态已变化，请重新查询。", true)
	default:
		gaps = []string{uiprotocol.CollabReviewGapDailySealsUnavailable}
	}
	// 末读协作只读授权紧邻成功返回，任一字段变化即不下发结果；它与反馈读取分属两个存储，只收窄窗口，不保证原子。
	latest, latestProject, prob := s.collabReadBinding(ctx)
	if prob != nil {
		return zero, prob
	}
	if latest.WorkspaceID != cfg.WorkspaceID || latest.SpaceID != cfg.SpaceID || latest.HostID != cfg.HostID ||
		latest.Generation != cfg.Generation || !latest.ExpiresAt.Equal(cfg.ExpiresAt) ||
		latestProject.Ref != project.Ref || cleanRealPath(latestProject.Root) != identity.ProjectRoot {
		return zero, problem(uiprotocol.CodeConflict, "协作只读授权已变化，未返回结果。", true)
	}
	return uiprotocol.CollabReviewOut{Status: uiprotocol.CollabReviewStatusNotReady, Gaps: gaps}, nil
}

// collabReviewFeedbackProblem 映射 bind-only 反馈检查的错误；nil 与 ErrNotReady 交由调用方按是否已绑定处理。
func collabReviewFeedbackProblem(err error) *uiprotocol.Problem {
	switch {
	case err == nil, errors.Is(err, feedback.ErrNotReady):
		return nil
	case errors.Is(err, feedback.ErrDenied), errors.Is(err, feedback.ErrDisabled):
		return problem(uiprotocol.CodeAccessDenied, "此工程未获准读取反馈。", false)
	case errors.Is(err, feedback.ErrSourceChanged):
		return problem(uiprotocol.CodeConflict, "反馈授权或来源已变化，未返回结果。", true)
	}
	return problem(uiprotocol.CodeDependencyUnavailable, "反馈来源暂不可读。", true)
}
