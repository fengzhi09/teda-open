package backend

import (
	"context"
	"errors"
	"fmt"
	"time"

	"teda/internal/datadisplay"
	"teda/internal/goalbook"
	"teda/internal/uiprotocol"
)

type webProjectReadBindingKey struct{}

type webProjectReadBinding struct {
	scope       string
	workspaceID string
	instanceID  string
	active      func() bool
}

var errDataDisplaySessionChanged = errors.New("展示会话已变更")

func guardDataDisplayBinding(args uiprotocol.DataDisplayReadArgs, workspaceID, instanceID string) *uiprotocol.Problem {
	if workspaceID == "" || args.WorkspaceID != workspaceID {
		return problem(uiprotocol.CodeAccessDenied, "展示请求所属工程与当前会话不匹配。", false)
	}
	return guardInstance(instanceID, args.InstanceID)
}

func decodeDataDisplayRead(raw []byte) (uiprotocol.DataDisplayReadArgs, *uiprotocol.Problem) {
	args, err := uiprotocol.DecodeDataDisplayReadArgs(raw)
	if err != nil {
		return args, problem(uiprotocol.CodeInvalidArgument, "展示请求须包含有效的工程、实例与查询。", false)
	}
	if args.APIVersion != uiprotocol.APIVersion {
		return args, problem(uiprotocol.CodeVersionUnsupported, "不支持的 api_version。", false)
	}
	return args, nil
}

func dataDisplayReadRoute(ctx context.Context, s *Service, raw []byte, base baseArgsView) (any, *uiprotocol.Problem) {
	binding, ok := ctx.Value(webProjectReadBindingKey{}).(webProjectReadBinding)
	if !ok {
		return nil, problem(uiprotocol.CodeAccessDenied, "数据展示需要有效的网页会话。", false)
	}
	args, prob := decodeDataDisplayRead(raw)
	if prob != nil {
		return nil, prob
	}
	if prob := guardDataDisplayBinding(args, binding.workspaceID, binding.instanceID); prob != nil {
		return nil, prob
	}
	if !binding.active() {
		return nil, problem(uiprotocol.CodeBackendChanged, "展示会话已变更。请重新选择工程。", false)
	}

	display, err := datadisplay.Render(ctx, args.Query, func(ctx context.Context) (*datadisplay.Dataset, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !binding.active() {
			return nil, errDataDisplaySessionChanged
		}
		return s.projectProgress(binding.workspaceID)
	})
	if !binding.active() || errors.Is(err, errDataDisplaySessionChanged) {
		return nil, problem(uiprotocol.CodeBackendChanged, "展示会话已变更。请重新选择工程。", false)
	}
	if errors.Is(err, datadisplay.ErrInvalid) {
		return nil, problem(uiprotocol.CodeInvalidArgument, "数据展示查询无效或包含不支持的字段。", false)
	}
	if err != nil {
		return nil, mapError(ctx, err, "当前工程的数据展示暂不可用。")
	}
	return withBase(uiprotocol.DataDisplayReadOut{
		WorkspaceID: binding.workspaceID, TemplateURI: display.TemplateURI,
		TemplateSHA256: display.TemplateSHA256, Messages: display.Messages, Text: display.Text,
	}, base, binding.instanceID), nil
}

func (s *Service) projectProgress(workspaceID string) (*datadisplay.Dataset, error) {
	if s.cfg.WorkspaceMode == WorkspaceModeLegacyMultiProject || len(s.cfg.LegacyWorkspaceProbes) > 0 {
		return nil, errors.New("工程未绑定独立目标簿")
	}
	counts, err := goalbook.ReadWorkspaceGoalCounts(s.boardStateBaseDir(), workspaceID, s.cfg.BoardOptions...)
	if err != nil {
		return nil, err
	}
	statuses := []struct {
		status goalbook.GoalStatus
		label  string
	}{
		{goalbook.GoalDraft, "草稿"},
		{goalbook.GoalActive, "进行中"},
		{goalbook.GoalPaused, "已暂停"},
		{goalbook.GoalCompleted, "已完成"},
		{goalbook.GoalCanceled, "已取消"},
	}
	total := 0
	rows := make([][]any, 0, len(statuses))
	for _, status := range statuses {
		count := counts[status.status]
		total += count
		rows = append(rows, []any{status.label, count})
	}
	return &datadisplay.Dataset{
		Title:       "项目进度",
		Summary:     fmt.Sprintf("当前工程共有 %d 个目标，含已完成和已取消。", total),
		SourceLabel: fmt.Sprintf("工程 %s 的目标簿", s.label),
		AsOf:        stamp(time.Now().UTC()),
		Columns: []datadisplay.Column{
			{Label: "状态", Type: "text"},
			{Label: "目标数量", Type: "number", Unit: "个"},
		},
		Rows: rows,
	}, nil
}
