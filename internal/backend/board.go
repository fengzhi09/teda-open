package backend

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"teda/internal/builtins"
	"teda/internal/goalbook"
	"teda/internal/goalcheck"
	"teda/internal/presales"
	"teda/internal/suiterun"
	"teda/internal/taskruntime"
	"teda/internal/uiprotocol"
)

// BoardWorkRequest 是目标内启动业务动作的窄内部衔接请求，供后续 presales/编码/MCP 适配层实现。
type BoardWorkRequest struct {
	CommandID string
	Goal      goalbook.Goal
	WorkKind  string
}

// BoardWorkStarter 是目标内启动业务动作的窄内部衔接点；未注入时不做假启动。
type BoardWorkStarter interface {
	Start(ctx context.Context, req BoardWorkRequest) (summary string, err error)
}

var builtinBoardSuites = []uiprotocol.BoardSuiteInfo{
	{
		SuiteID:       uiprotocol.SuiteCodingID,
		SuiteRevision: uiprotocol.SuiteCodingRevision,
		Name:          "预置编码套件",
		Mode:          "DAG",
		Summary:       "按有向无环图组织编码执行与独立验收，选用后不自动执行。",
		StatusLabel:   "实验样品",
		ArtifactType:  "reviewable_patch@1",
		Effects:       []string{"read_granted_sources", "edit_isolated_copy", "test_isolated_copy"},
	},
	{
		SuiteID:       uiprotocol.SuiteCustomerServiceID,
		SuiteRevision: uiprotocol.SuiteCustomerServiceRev,
		Name:          "女装售前客服套件",
		Mode:          "Markdown",
		Summary:       "按总纲与分篇生成售前回复草稿、选款依据与待核实项，不发送不建单。",
		StatusLabel:   "实验样品",
		ArtifactType:  "recommendation_draft@1",
		Effects:       []string{"read_granted_sources", "draft_for_review"},
	},
}

func bspWorkbenches(enabled bool) []uiprotocol.BSPWorkbench {
	if !enabled {
		return nil
	}
	var out []uiprotocol.BSPWorkbench
	for _, suite := range builtinBoardSuites {
		if entry, ok := builtins.WorkbenchFor(suite.SuiteID); ok {
			out = append(out, uiprotocol.BSPWorkbench{
				SuiteID: suite.SuiteID, SuiteRevision: suite.SuiteRevision, Title: entry.Title,
				Simulation: entry.Simulation, Live: entry.Live,
			})
		}
	}
	return out
}

func cloneBuiltinSuites() []uiprotocol.BoardSuiteInfo {
	return mapSlice(builtinBoardSuites, func(s uiprotocol.BoardSuiteInfo) uiprotocol.BoardSuiteInfo {
		s.Effects = slices.Clone(s.Effects)
		return s
	})
}

func (s *Service) buildManualSuiteBinding(
	ctx context.Context,
	suiteID, suiteRev string,
	rawDims *uiprotocol.BoardDimensions,
) (*goalbook.SuiteBinding, *uiprotocol.Problem) {
	info, ok := lookupBuiltinSuite(suiteID, suiteRev)
	if !ok {
		return nil, problem(uiprotocol.CodeInvalidArgument, "仅支持选用预置套件 teda/coding(1) 或 teda/customer-service(2)。", false)
	}
	var normDims uiprotocol.BoardDimensions
	if rawDims != nil {
		var prob *uiprotocol.Problem
		normDims, prob = validateBoardDimensions(*rawDims)
		if prob != nil {
			return nil, prob
		}
	}
	if prob := s.verifyManualSuiteSelection(ctx, info, normDims); prob != nil {
		return nil, prob
	}
	return &goalbook.SuiteBinding{
		SuiteID:         info.SuiteID,
		SuiteRevision:   info.SuiteRevision,
		Name:            info.Name,
		Dimensions:      toGoalbookDimensions(normDims),
		SelectionReason: formatSuiteSelectionReason(info, normDims),
	}, nil
}

func lookupBuiltinSuite(id, rev string) (uiprotocol.BoardSuiteInfo, bool) {
	id = strings.TrimSpace(id)
	rev = strings.TrimSpace(rev)
	for _, s := range builtinBoardSuites {
		if s.SuiteID == id && (rev == "" || s.SuiteRevision == rev) {
			return s, true
		}
	}
	return uiprotocol.BoardSuiteInfo{}, false
}

func (s *Service) boardCapabilities() uiprotocol.BoardCapabilities {
	return uiprotocol.BoardCapabilities{
		Available:         true,
		Suites:            cloneBuiltinSuites(),
		TrustedSecretHost: s.trustedSecret.capabilities(),
	}
}

// boardStateBaseDir 解析目标簿状态根目录：优先 Config.StateDir，其次 TEDA_STATE_DIR，最后用户本地数据目录。
func (s *Service) boardStateBaseDir() string {
	for _, dir := range []string{s.cfg.StateDir, os.Getenv("TEDA_STATE_DIR")} {
		if d := strings.TrimSpace(dir); d != "" {
			return d
		}
	}
	if xdg := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); xdg != "" {
		return filepath.Join(xdg, "teda", "goalbook")
	}
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		return filepath.Join(home, ".local", "share", "teda", "goalbook")
	}
	if cfgDir, err := os.UserConfigDir(); err == nil && strings.TrimSpace(cfgDir) != "" {
		return filepath.Join(cfgDir, "teda", "goalbook")
	}
	return filepath.Join(os.TempDir(), "teda-goalbook")
}

func shortHash(prefix, text string, n int) string {
	sum := sha256.Sum256([]byte(text))
	return prefix + hex.EncodeToString(sum[:n])
}

// boardWorkspaceID 返回固定的工作空间隔离标识：优先受信配置显式固定的 WorkspaceID，
// 否则按真实工作区根目录生成哈希，保持单工作区旧看板完全兼容。
func (s *Service) boardWorkspaceID() string {
	if id := strings.TrimSpace(s.cfg.WorkspaceID); id != "" {
		return id
	}
	return workspaceIDForPath(s.cfg.Workspace)
}

// openBoardStore 懒打开当前工作区隔离的 goalbook.Store，并在关闭时统一释放。
func (s *Service) openBoardStore() (*goalbook.Store, *uiprotocol.Problem) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, problem(uiprotocol.CodeInvalidState, "后台已关闭。", false)
	}
	if s.board != nil {
		return s.board, nil
	}
	st, err := goalbook.OpenWorkspace(s.boardStateBaseDir(), s.boardWorkspaceID(), s.cfg.BoardOptions...)
	if err != nil {
		return nil, boardProblem(err)
	}
	s.board = st
	return st, nil
}

// RegisterBoardSecretSink 仅由进程内受信宿主登记凭据接收回调，HTTP 不可访问。
func (s *Service) RegisterBoardSecretSink(sinkID string, sink goalbook.SecretSink) error {
	st, prob := s.openBoardStore()
	if prob != nil {
		return errors.New(prob.Message)
	}
	return st.RegisterSecretSink(sinkID, sink)
}

func (s *Service) unregisterBoardSecretSink(sinkID string) {
	s.mu.Lock()
	st := s.board
	s.mu.Unlock()
	if st != nil {
		st.UnregisterSecretSink(sinkID)
	}
}

// AskBoardSecret 仅由进程内受信宿主发起凭据待答问题，HTTP 不可伪造凭据框。
func (s *Service) AskBoardSecret(in goalbook.AskInput) (goalbook.Goal, goalbook.CommandReceipt, error) {
	st, prob := s.openBoardStore()
	if prob != nil {
		return goalbook.Goal{}, goalbook.CommandReceipt{}, errors.New(prob.Message)
	}
	return st.AskSecret(in)
}

// ResolveBoardUncertainSecret 仅供进程内受信宿主按已核实的接收方状态安全结束未确认凭据待答，绝不经 HTTP/Web 暴露。
func (s *Service) ResolveBoardUncertainSecret(in goalbook.ResolveUncertainSecretInput) (goalbook.Goal, goalbook.CommandReceipt, error) {
	st, prob := s.openBoardStore()
	if prob != nil {
		return goalbook.Goal{}, goalbook.CommandReceipt{}, errors.New(prob.Message)
	}
	in.TrustedHost = true
	return st.ResolveUncertainSecret(in)
}

func (s *Service) dispatchBoard(ctx context.Context, funcName string, raw []byte, base baseArgsView) (any, *uiprotocol.Problem) {
	switch funcName {
	case uiprotocol.FuncBoardGet:
		var args uiprotocol.BoardGetArgs
		if prob := decodeArgs(raw, &args); prob != nil {
			return nil, prob
		}
		out, prob := s.boardGet(ctx, args)
		if prob != nil {
			return nil, prob
		}
		return withBase(out, base, s.instanceID), nil
	case uiprotocol.FuncBoardApply:
		var args uiprotocol.BoardApplyArgs
		if prob := decodeArgs(raw, &args); prob != nil {
			return nil, prob
		}
		if prob := guardInstance(s.instanceID, args.ExpectedBackendInstanceID); prob != nil {
			return nil, prob
		}
		if strings.TrimSpace(args.Action) == uiprotocol.BoardActionEnsureMaintenance {
			var maintenance goalMaintenanceBoardArgs
			if prob := decodeArgs(raw, &maintenance); prob != nil {
				return nil, prob
			}
			out, prob := s.ensureGoalMaintenance(ctx, maintenance)
			if prob != nil {
				return nil, prob
			}
			return withBase(out, base, s.instanceID), nil
		}
		if args.Maintenance != nil {
			return nil, taskInvalid("维护批准字段仅用于登记流程维护。")
		}
		out, prob := s.boardApply(ctx, args)
		if prob != nil {
			return nil, prob
		}
		return withBase(out, base, s.instanceID), nil
	}
	return nil, problem(uiprotocol.CodeUnknownFunction, "未知 func_name。", false)
}

func (s *Service) boardGet(ctx context.Context, args uiprotocol.BoardGetArgs) (uiprotocol.BoardOut, *uiprotocol.Problem) {
	var dimOverride *uiprotocol.BoardDimensions
	if args.SuggestSuites || args.Dimensions != nil {
		var prob *uiprotocol.Problem
		dimOverride, prob = resolveBoardGetDimOverride(args)
		if prob != nil {
			return uiprotocol.BoardOut{}, prob
		}
	}
	wsIdentity := s.workspaceIdentity()
	if wsIdentity.ReadOnly {
		if args.Docs != nil {
			return uiprotocol.BoardOut{}, problem(uiprotocol.CodeInvalidState, wsIdentity.Reason, false)
		}
		return uiprotocol.BoardOut{
			WorkspaceLabel: wsIdentity.Label,
			Workspace:      &wsIdentity,
			Summary:        uiprotocol.BoardSummary{},
			Topics:         []uiprotocol.BoardTopic{},
			Goals:          []uiprotocol.BoardGoal{},
			Suites:         cloneBuiltinSuites(),
		}, nil
	}
	st, prob := s.openBoardStore()
	if prob != nil {
		return uiprotocol.BoardOut{}, prob
	}

	if args.Trash || args.CheckRemoval {
		return s.boardGetTrash(ctx, st, wsIdentity, args)
	}
	topicFilter := strings.TrimSpace(args.TopicID)
	goalFilter := strings.TrimSpace(args.GoalID)
	codingSnap := s.reconcileBoardCodingGoals(ctx, st, topicFilter, goalFilter, args.IncludeClosed)
	presalesChecks := s.verifyBoardPresalesDeliveries(ctx, st, topicFilter, goalFilter, args.IncludeClosed)
	out, prob := s.projectBoard(ctx, st, topicFilter, goalFilter, args.IncludeClosed, nil, codingSnap, presalesChecks)
	if prob != nil {
		return uiprotocol.BoardOut{}, prob
	}
	if args.Docs != nil {
		docs, prob := s.boardGetDocs(ctx, st, goalFilter, *args.Docs)
		if prob != nil {
			return uiprotocol.BoardOut{}, prob
		}
		out.Docs = docs
	}
	if !args.SuggestSuites || goalFilter == "" || len(out.Goals) != 1 || out.Goals[0].ID != goalFilter {
		return out, nil
	}
	g, err := st.GetGoal(goalFilter)
	if err != nil {
		if errors.Is(err, goalbook.ErrNotFound) {
			return out, nil
		}
		return uiprotocol.BoardOut{}, boardProblem(err)
	}
	if isClosedGoalStatus(g.Status) {
		return out, nil
	}
	if out.Goals[0].Revision != g.Revision {
		out, prob = s.projectBoard(ctx, st, topicFilter, goalFilter, args.IncludeClosed, nil, codingSnap, presalesChecks)
		if prob != nil {
			return uiprotocol.BoardOut{}, prob
		}
		if len(out.Goals) != 1 || out.Goals[0].ID != goalFilter || out.Goals[0].Revision != g.Revision {
			return uiprotocol.BoardOut{}, errBoardRevisionMismatch()
		}
	}
	effDims := uiprotocol.BoardDimensions{}
	if dimOverride != nil {
		effDims = *dimOverride
	} else if g.Suite != nil && g.Suite.Dimensions != nil {
		if saved := fromGoalbookDimensions(g.Suite.Dimensions); saved != nil {
			normSaved, prob := validateBoardDimensions(*saved)
			if prob != nil {
				return uiprotocol.BoardOut{}, prob
			}
			effDims = normSaved
		}
	}
	sug, prob := s.suggestSuites(ctx, st, g, effDims)
	if prob != nil {
		return uiprotocol.BoardOut{}, prob
	}
	out.Suggestion = sug
	return out, nil
}

func (s *Service) boardApply(ctx context.Context, args uiprotocol.BoardApplyArgs) (uiprotocol.BoardOut, *uiprotocol.Problem) {
	cmdID := strings.TrimSpace(args.CommandID)
	if cmdID == "" || len(cmdID) > 64 {
		return uiprotocol.BoardOut{}, problem(uiprotocol.CodeInvalidArgument, "command_id 必须为 1 到 64 字节的非空字符串。", false)
	}
	if prob := s.guardBoardWritable(); prob != nil {
		return uiprotocol.BoardOut{}, prob
	}
	st, prob := s.openBoardStore()
	if prob != nil {
		return uiprotocol.BoardOut{}, prob
	}

	var (
		rec     goalbook.CommandReceipt
		err     error
		topicID = strings.TrimSpace(args.TopicID)
		goalID  = strings.TrimSpace(args.GoalID)
		meta    = goalbook.CommandMeta{CommandID: cmdID, ExpectedRevision: args.ExpectedRevision}
	)

	action := strings.TrimSpace(args.Action)
	if args.SaveAsDraft && (action != uiprotocol.BoardActionCreateGoal || strings.TrimSpace(args.Objective) == "") {
		return uiprotocol.BoardOut{}, taskInvalid("保存草稿仅适用于带原文的新建目标。")
	}
	if action == uiprotocol.BoardActionDeleteGoal || action == uiprotocol.BoardActionRestoreGoal {
		if action != args.Action || cmdID != args.CommandID {
			return uiprotocol.BoardOut{}, taskInvalid("回收站操作名称和请求号须使用原值。")
		}
		return s.boardApplyTrash(ctx, st, args)
	}
	if args.Confirmed {
		return uiprotocol.BoardOut{}, taskInvalid("confirmed 仅用于删除或恢复目标。")
	}
	if args.RequiredChecks != nil || args.ConfirmRequiredChecks {
		if args.RequiredChecks == nil || !args.ConfirmRequiredChecks ||
			(action != uiprotocol.BoardActionCreateGoal && (action != uiprotocol.BoardActionUpdateGoal || goalID == "" || meta.ExpectedRevision == 0)) {
			return uiprotocol.BoardOut{}, taskInvalid("分项验收要求须明确确认。修订要求须指定原目标和当前修订。")
		}
	}
	isDeliveryReview := action == uiprotocol.BoardActionAcceptDelivery || action == uiprotocol.BoardActionReturnDelivery
	if !isDeliveryReview && (args.DeliveryVersion != 0 || args.ReviewDigest != "" || args.CheckedCriteria != nil) {
		return uiprotocol.BoardOut{}, taskInvalid("交付版本、核对摘要与逐项确认仅用于接受或退回交付。")
	}
	if action != uiprotocol.BoardActionAnswerQuestion && args.SecretValue != "" {
		return uiprotocol.BoardOut{}, problem(uiprotocol.CodeInvalidArgument, "仅 answer_question 动作允许提交 secret_value。", false)
	}
	if action != uiprotocol.BoardActionSelectSuite && args.Dimensions != nil {
		return uiprotocol.BoardOut{}, problem(uiprotocol.CodeInvalidArgument, "仅 select_suite 动作允许提交已确认维度 dimensions。", false)
	}
	if args.Presales != nil && action != uiprotocol.BoardActionStartWork && action != uiprotocol.BoardActionAnswerQuestion && action != uiprotocol.BoardActionReopenGoal {
		return uiprotocol.BoardOut{}, problem(uiprotocol.CodeInvalidArgument, "仅 start_work、answer_question 与 reopen_goal 动作允许提交结构化顾客条件 presales。", false)
	}
	if args.ContinuePresales && action != uiprotocol.BoardActionAnswerQuestion {
		return uiprotocol.BoardOut{}, problem(uiprotocol.CodeInvalidArgument, "仅 answer_question 动作允许设置 continue_presales。", false)
	}
	if (args.ReplaceConstraints || args.WithdrawActiveDraft) && action != uiprotocol.BoardActionReopenGoal {
		return uiprotocol.BoardOut{}, problem(uiprotocol.CodeInvalidArgument, "仅 reopen_goal 动作允许设置 replace_constraints 或 withdraw_active_draft。", false)
	}
	if strings.TrimSpace(args.DeliveryID) != "" && action != uiprotocol.BoardActionVerifyDelivery && !isDeliveryReview {
		return uiprotocol.BoardOut{}, problem(uiprotocol.CodeInvalidArgument, "仅核对交付的动作允许指定 delivery_id。", false)
	}

	switch action {
	case uiprotocol.BoardActionCreateTopic:
		_, rec, err = st.CreateTopic(goalbook.CreateTopicInput{
			CommandID: cmdID,
			Title:     args.Title,
			Summary:   args.Summary,
		})

	case uiprotocol.BoardActionUpdateTopic:
		titlePtr, summaryPtr := nonEmptyPtr(args.Title), nonEmptyPtr(args.Summary)
		if titlePtr == nil && summaryPtr == nil {
			return uiprotocol.BoardOut{}, problem(uiprotocol.CodeInvalidArgument, "编辑议题至少需要提供 title 或 summary。", false)
		}
		_, rec, err = st.UpdateTopic(goalbook.UpdateTopicInput{
			CommandMeta: meta,
			TopicID:     topicID,
			Title:       titlePtr,
			Summary:     summaryPtr,
		})

	case uiprotocol.BoardActionCreateGoal:
		var suite *goalbook.SuiteBinding
		if strings.TrimSpace(args.SuiteID) != "" {
			suite, prob = s.buildManualSuiteBinding(ctx, args.SuiteID, args.SuiteRevision, nil)
			if prob != nil {
				return uiprotocol.BoardOut{}, prob
			}
		}
		var requiredChecks []goalcheck.RequiredCheck
		if args.RequiredChecks != nil {
			requiredChecks = domainRequiredChecks(*args.RequiredChecks)
		}
		var initial goalbook.GoalStatus
		if args.SaveAsDraft {
			initial = goalbook.GoalDraft
		}
		_, rec, err = st.CreateGoal(goalbook.CreateGoalInput{
			Initial:        initial,
			RequiredChecks: requiredChecks,
			CommandID:      cmdID,
			TopicID:        topicID,
			Title:          args.Title,
			Objective:      args.Objective,
			Suite:          suite,
			Constraints:    args.Constraints,
			Acceptance:     args.Acceptance,
			Note:           args.Note,
		})

	case uiprotocol.BoardActionUpdateGoal, uiprotocol.BoardActionAppendGoal:
		in := goalbook.UpdateGoalInput{CommandMeta: meta, GoalID: goalID}
		if strings.TrimSpace(args.Note) != "" {
			in.AppendNote = args.Note
		}
		if action == uiprotocol.BoardActionUpdateGoal {
			if args.RequiredChecks != nil {
				checks := domainRequiredChecks(*args.RequiredChecks)
				in.RequiredChecks = &checks
			}
			in.Title, in.Objective = nonEmptyPtr(args.Title), nonEmptyPtr(args.Objective)
			in.Constraints, in.ReplaceConstraint = args.Constraints, len(args.Constraints) > 0
			in.Acceptance, in.ReplaceAcceptance = args.Acceptance, len(args.Acceptance) > 0
			if in.Title == nil && in.Objective == nil && !in.ReplaceConstraint && !in.ReplaceAcceptance && in.RequiredChecks == nil && in.AppendNote == "" {
				return uiprotocol.BoardOut{}, problem(uiprotocol.CodeInvalidArgument, "编辑目标至少需要提供一项修改内容。", false)
			}
		} else {
			in.AppendConstraints, in.AppendAcceptance = args.Constraints, args.Acceptance
			in.AppendObjective = strings.TrimSpace(args.Objective)
			if len(in.AppendConstraints) == 0 && len(in.AppendAcceptance) == 0 && in.AppendNote == "" && in.AppendObjective == "" {
				return uiprotocol.BoardOut{}, problem(uiprotocol.CodeInvalidArgument, "追加内容至少需要提供 objective、constraints、acceptance 或 note。", false)
			}
			// 只有会改变规格（进而使旧审批失效）的追加才需要运行中任务归属保护；纯备注追加不改正文依据。
			if in.AppendObjective != "" || len(in.AppendConstraints) > 0 || len(in.AppendAcceptance) > 0 {
				if prob := s.guardGoalAppendWhileTaskBusy(ctx, st, goalID); prob != nil {
					return uiprotocol.BoardOut{}, prob
				}
			}
		}
		_, rec, err = st.UpdateGoal(in)

	case uiprotocol.BoardActionPauseGoal, uiprotocol.BoardActionResumeGoal, uiprotocol.BoardActionCancelGoal:
		transitions := map[string]func(goalbook.TransitionInput) (goalbook.Goal, goalbook.CommandReceipt, error){
			uiprotocol.BoardActionPauseGoal:  st.PauseGoal,
			uiprotocol.BoardActionResumeGoal: st.ResumeGoal,
			uiprotocol.BoardActionCancelGoal: st.CancelGoal,
		}
		_, rec, err = transitions[action](goalbook.TransitionInput{
			CommandMeta: meta,
			GoalID:      goalID,
			Reason:      args.Reason,
		})

	case uiprotocol.BoardActionSelectSuite:
		suite, prob := s.buildManualSuiteBinding(ctx, args.SuiteID, args.SuiteRevision, args.Dimensions)
		if prob != nil {
			return uiprotocol.BoardOut{}, prob
		}
		_, rec, err = st.UpdateGoal(goalbook.UpdateGoalInput{
			CommandMeta: meta,
			GoalID:      goalID,
			Suite:       suite,
		})

	case uiprotocol.BoardActionAskQuestion:
		kind := goalbook.QuestionKind(strings.TrimSpace(args.QuestionKind))
		switch {
		case kind == goalbook.QuestionSecret:
			return uiprotocol.BoardOut{}, problem(uiprotocol.CodeAccessDenied, "凭据提问只能由受信宿主服务发起。", false)
		case !kind.Known():
			return uiprotocol.BoardOut{}, problem(uiprotocol.CodeInvalidArgument, "不支持的提问类型，仅允许 single、multi、text、score。", false)
		case kind != goalbook.QuestionScore && args.ScoreSpec != nil:
			return uiprotocol.BoardOut{}, problem(uiprotocol.CodeInvalidArgument, "仅评分题（score）允许提供评分量表 score_spec。", false)
		case kind == goalbook.QuestionScore:
			if prob := validateBoardScoreSpec(args.ScoreSpec); prob != nil {
				return uiprotocol.BoardOut{}, prob
			}
			if _, recErr := st.GetReceipt(cmdID); errors.Is(recErr, goalbook.ErrNotFound) && args.ScoreSpec != nil {
				if g, gErr := st.GetGoal(goalID); gErr == nil {
					if prob := checkDeliveryNotWithdrawn(g, args.ScoreSpec.DeliveryID, args.ScoreSpec.DeliveryVersion); prob != nil {
						return uiprotocol.BoardOut{}, prob
					}
				}
			}
		}
		askIn := goalbook.AskInput{
			CommandMeta: meta,
			GoalID:      goalID,
			TrustedHost: false,
			QuestionSpec: goalbook.QuestionSpec{
				Kind:        kind,
				Prompt:      args.Prompt,
				AllowCustom: args.AllowCustom,
				AllowEmpty:  args.AllowEmpty,
				MinSelect:   args.MinSelect,
				MaxSelect:   args.MaxSelect,
				MinLength:   args.MinLength,
				MaxLength:   args.MaxLength,
				Purpose:     args.Purpose,
				Options: mapSlice(args.Options, func(opt uiprotocol.BoardOption) goalbook.QuestionOption {
					return goalbook.QuestionOption(opt)
				}),
			},
		}
		if args.ScoreSpec != nil {
			askIn.QuestionSpec.Score = &goalbook.ScoreSpec{
				Min:             args.ScoreSpec.Min,
				Max:             args.ScoreSpec.Max,
				Step:            args.ScoreSpec.Step,
				AllowSkip:       args.ScoreSpec.AllowSkip,
				Labels:          args.ScoreSpec.Labels,
				DeliveryID:      args.ScoreSpec.DeliveryID,
				DeliveryVersion: args.ScoreSpec.DeliveryVersion,
				RaterKind:       goalbook.RaterUser,
			}
		}
		_, rec, err = st.Ask(askIn)

	case uiprotocol.BoardActionAnswerQuestion:
		if args.ContinuePresales {
			return s.boardAnswerAndContinuePresales(ctx, st, args, cmdID, goalID)
		}
		if args.Presales != nil {
			return uiprotocol.BoardOut{}, problem(uiprotocol.CodeInvalidArgument, "answer_question 传入 presales 条件时必须开启 continue_presales。", false)
		}
		qID := strings.TrimSpace(args.QuestionID)
		var pendingScoreSpec *goalbook.ScoreSpec
		selectedIDs := args.SelectedIDs
		useCustom := args.UseCustom
		customText := args.CustomText
		text := args.Text
		skipped := args.Skipped
		scoreValue := args.ScoreValue
		scoreComment := args.ScoreComment
		secretValue := args.SecretValue
		if g, gErr := st.GetGoal(goalID); gErr == nil {
			q, isPending := lookupGoalQuestion(g, qID)
			if q != nil && q.Kind == goalbook.QuestionSecret {
				// 凭据题无条件剥离所有非凭据自由文本字段；显式取消时同步丢弃 secret_value。
				selectedIDs = nil
				useCustom = false
				customText = ""
				text = ""
				skipped = false
				scoreValue = nil
				scoreComment = ""
				if args.Canceled {
					secretValue = ""
				}
			} else {
				normalizePresalesAnswerInput(q, &selectedIDs, &useCustom, &customText, &text, args.Canceled)
			}
			if !args.Canceled && isPending {
				if q.Kind == goalbook.QuestionSecret && clientChannelOf(ctx) == "web" {
					return uiprotocol.BoardOut{}, problem(uiprotocol.CodeAccessDenied, "网页通道不支持提交凭据，请在受信宿主终端完成。", false)
				}
				if _, recErr := st.GetReceipt(cmdID); errors.Is(recErr, goalbook.ErrNotFound) {
					if prob := validatePresalesClarifyAnswer(q, selectedIDs, useCustom, customText, text, skipped, args.Canceled); prob != nil {
						return uiprotocol.BoardOut{}, prob
					}
					if q.Kind == goalbook.QuestionScore && q.Score != nil {
						pendingScoreSpec = clonePtr(q.Score)
						if q.Subject == suiterun.PresalesScoreSubject && pendingScoreSpec.DeliveryID != "" &&
							g.Suite != nil && g.Suite.SuiteID == uiprotocol.SuiteCustomerServiceID {
							chk, vProb := s.verifyPresalesGoalDelivery(ctx, st, goalID, pendingScoreSpec.DeliveryID,
								"auto-verify-score:"+goalID+":"+pendingScoreSpec.DeliveryID, 0, false)
							if vProb != nil {
								return uiprotocol.BoardOut{}, vProb
							}
							if refreshed, rErr := st.GetGoal(goalID); rErr == nil {
								g = refreshed
							}
							if chk != nil && (!chk.Valid || chk.Withdrawn) {
								msg := strings.TrimSpace(chk.Summary)
								if msg == "" {
									msg = "该交付草稿已撤回或已失效，不能再进行评分；请重新确认并生成新版草稿。"
								}
								return uiprotocol.BoardOut{}, problem(uiprotocol.CodeInvalidState, msg, false)
							}
						}
						if prob := checkDeliveryNotWithdrawn(g, pendingScoreSpec.DeliveryID, pendingScoreSpec.DeliveryVersion); prob != nil {
							return uiprotocol.BoardOut{}, prob
						}
					}
				}
			}
		}
		// SecretValue 仅在进程内透传给 goalbook.Answer，绝不记录日志或写入状态文件。
		_, rec, err = st.Answer(ctx, goalbook.AnswerInput{
			CommandMeta:      meta,
			GoalID:           goalID,
			QuestionID:       qID,
			QuestionRevision: args.QuestionRevision,
			SelectedIDs:      selectedIDs,
			UseCustom:        useCustom,
			CustomText:       customText,
			Text:             text,
			Skipped:          skipped,
			ScoreValue:       scoreValue,
			ScoreComment:     scoreComment,
			SecretValue:      secretValue,
			Canceled:         args.Canceled,
		})
		if err != nil && pendingScoreSpec != nil && errors.Is(err, goalbook.ErrInvalidInput) {
			return uiprotocol.BoardOut{}, scoreAnswerProblem(pendingScoreSpec, skipped, scoreValue)
		}

	case uiprotocol.BoardActionCancelQuestion:
		qID := strings.TrimSpace(args.QuestionID)
		cancelReason := args.Reason
		if g, gErr := st.GetGoal(goalID); gErr == nil {
			if q, _ := lookupGoalQuestion(g, qID); q != nil && q.Kind == goalbook.QuestionSecret {
				// 凭据题取消/安全结束无条件丢弃用户自由备注，避免误贴密钥进入任何存储或回执路径。
				cancelReason = ""
			}
		}
		_, rec, err = st.CancelQuestion(goalbook.CancelQuestionInput{
			CommandMeta: meta,
			GoalID:      goalID,
			QuestionID:  qID,
			Reason:      cancelReason,
		})

	case uiprotocol.BoardActionStartWork:
		return s.boardStartWork(ctx, st, args, cmdID, goalID)

	case uiprotocol.BoardActionReopenGoal:
		return s.boardReopenGoal(ctx, st, args, cmdID, goalID)

	case uiprotocol.BoardActionVerifyDelivery:
		return s.boardVerifyPresalesDelivery(ctx, st, args, cmdID, goalID)

	case uiprotocol.BoardActionAcceptDelivery, uiprotocol.BoardActionReturnDelivery:
		return s.boardReviewDelivery(ctx, st, args, meta, goalID, action)

	default:
		return uiprotocol.BoardOut{}, problem(uiprotocol.CodeInvalidArgument, "不支持的看板动作。", false)
	}

	if err != nil {
		return uiprotocol.BoardOut{}, boardProblem(err)
	}
	receipt := &uiprotocol.BoardReceipt{
		CommandID: rec.CommandID,
		Operation: rec.Operation,
		TargetID:  rec.TargetID,
		ResultID:  rec.ResultID,
		Revision:  rec.Revision,
		Replayed:  rec.Replayed,
		Summary:   rec.Summary,
	}
	return s.projectBoard(ctx, st, "", "", true, receipt, s.snapshotBoardCodingGoals(ctx, st), nil)
}

func errBoardCmdConflict() *uiprotocol.Problem {
	return problem(uiprotocol.CodeConflict, "同一 command_id 已用于其他看板命令，请更换新的 command_id。", false)
}

func errBoardRevisionMismatch() *uiprotocol.Problem {
	return problem(uiprotocol.CodeRevisionMismatch, "目标修订已变化，请刷新后重试。", false)
}

func errBoardPendingQuestion() *uiprotocol.Problem {
	return problem(uiprotocol.CodeInvalidState, "目标仍有待答问题，请先完成答复或取消。", false)
}

type boardStartTarget struct {
	goal     goalbook.Goal
	rec      goalbook.CommandReceipt
	hasRec   bool
	workKind string
}

// loadBoardStartTarget 统一读取目标与已有收据，并校验目标状态、套件绑定、work_kind 与跨目标命令复用。
func loadBoardStartTarget(st *goalbook.Store, goalID, cmdID, workKindRaw string) (boardStartTarget, *uiprotocol.Problem) {
	rec, err := st.GetReceipt(cmdID)
	hasRec := err == nil
	if err != nil && !errors.Is(err, goalbook.ErrNotFound) {
		return boardStartTarget{}, boardProblem(err)
	}
	g, err := st.GetGoal(goalID)
	if err != nil {
		if hasRec && rec.TargetID != goalID {
			return boardStartTarget{}, errBoardCmdConflict()
		}
		return boardStartTarget{}, boardProblem(err)
	}
	if g.Status == goalbook.GoalPaused || isClosedGoalStatus(g.Status) {
		return boardStartTarget{}, problem(uiprotocol.CodeInvalidState, "当前目标的状态暂不允许执行任务。", false)
	}
	if g.Suite == nil {
		return boardStartTarget{}, problem(uiprotocol.CodeInvalidState, "请先为目标选用预置套件，再确认执行。", false)
	}
	if _, ok := lookupBuiltinSuite(g.Suite.SuiteID, g.Suite.SuiteRevision); !ok {
		return boardStartTarget{}, problem(uiprotocol.CodeInvalidState, "目标绑定的套件或修订不受支持，已拒绝执行。", false)
	}
	workKind := strings.TrimSpace(workKindRaw)
	if workKind == "" {
		workKind = g.Suite.SuiteID
	}
	if g.Suite.SuiteID == uiprotocol.SuiteCustomerServiceID && (workKind == presales.OpSend || strings.EqualFold(workKind, "send")) {
		return boardStartTarget{}, problem(uiprotocol.CodeAccessDenied, "售前客服套件没有发送或交易能力，已拒绝发送操作。", false)
	}
	if workKind != g.Suite.SuiteID {
		return boardStartTarget{}, problem(uiprotocol.CodeInvalidArgument, "work_kind 与目标当前选用的套件不匹配，已拒绝跨套件执行。", false)
	}
	if hasRec && rec.TargetID != goalID {
		return boardStartTarget{}, errBoardCmdConflict()
	}
	return boardStartTarget{goal: g, rec: rec, hasRec: hasRec, workKind: workKind}, nil
}

func guardNewStartWork(g goalbook.Goal, expectedRev uint64) *uiprotocol.Problem {
	if expectedRev > 0 && expectedRev != g.Revision {
		return errBoardRevisionMismatch()
	}
	if g.PendingQuestion != nil {
		return errBoardPendingQuestion()
	}
	return nil
}

func (s *Service) boardStartWork(
	ctx context.Context,
	st *goalbook.Store,
	args uiprotocol.BoardApplyArgs,
	cmdID string,
	goalID string,
) (uiprotocol.BoardOut, *uiprotocol.Problem) {
	if goalID == "" {
		return uiprotocol.BoardOut{}, problem(uiprotocol.CodeInvalidArgument, "请先选择要执行的目标。", false)
	}
	target, prob := loadBoardStartTarget(st, goalID, cmdID, args.WorkKind)
	if prob != nil {
		return uiprotocol.BoardOut{}, prob
	}
	g := target.goal

	if s.cfg.BoardWorkStarter != nil {
		if target.hasRec && target.rec.Operation != "start_run" {
			return uiprotocol.BoardOut{}, errBoardCmdConflict()
		}
		if prob := guardNewStartWork(g, args.ExpectedRevision); prob != nil {
			return uiprotocol.BoardOut{}, prob
		}
		summary, err := s.cfg.BoardWorkStarter.Start(ctx, BoardWorkRequest{
			CommandID: cmdID,
			Goal:      g,
			WorkKind:  target.workKind,
		})
		if err != nil {
			return uiprotocol.BoardOut{}, mapError(ctx, err, "业务执行通道启动失败。")
		}
		receipt := &uiprotocol.BoardReceipt{
			CommandID: cmdID,
			Operation: uiprotocol.BoardActionStartWork,
			TargetID:  g.ID,
			Revision:  g.Revision,
			Summary:   summary,
		}
		return s.projectBoard(ctx, st, "", "", true, receipt, s.snapshotBoardCodingGoals(ctx, st), nil)
	}

	switch g.Suite.SuiteID {
	case uiprotocol.SuiteCustomerServiceID:
		return s.runBuiltinPresales(ctx, st, goalID, args, cmdID)
	case uiprotocol.SuiteCodingID:
		if target.hasRec {
			return uiprotocol.BoardOut{}, errBoardCmdConflict()
		}
		if prob := guardNewStartWork(g, args.ExpectedRevision); prob != nil {
			return uiprotocol.BoardOut{}, prob
		}
		return uiprotocol.BoardOut{}, problem(uiprotocol.CodeCapabilityUnavailable, "预置编码套件需要配置编码任务后台与目标工程后再执行，当前未执行任何编码操作。", false)
	default:
		return uiprotocol.BoardOut{}, problem(uiprotocol.CodeCapabilityUnavailable, "目标内业务执行通道尚未接入，当前仅保留衔接点，未执行任何业务动作。", false)
	}
}

func (s *Service) projectBoard(
	ctx context.Context,
	st *goalbook.Store,
	topicFilter string,
	goalFilter string,
	includeClosed bool,
	receipt *uiprotocol.BoardReceipt,
	codingSnap *boardCodingSnapshot,
	presalesChecks map[string]*uiprotocol.PresalesDeliveryCheckOut,
) (uiprotocol.BoardOut, *uiprotocol.Problem) {
	topics, err := st.ListTopics()
	if err != nil {
		return uiprotocol.BoardOut{}, boardProblem(err)
	}
	allGoals, err := st.ListGoals(goalbook.GoalFilter{})
	if err != nil {
		return uiprotocol.BoardOut{}, boardProblem(err)
	}
	usage, source, err := s.boardSuiteUsage(ctx, allGoals)
	if err != nil {
		return uiprotocol.BoardOut{}, suiteBillingProblem(err)
	}

	goalCountByTopic := make(map[string]int, len(topics))
	for _, g := range allGoals {
		if topicFilter == "" || g.TopicID == topicFilter {
			goalCountByTopic[g.TopicID]++
		}
	}

	outTopics := make([]uiprotocol.BoardTopic, 0, len(topics))
	for _, t := range topics {
		if topicFilter != "" && t.ID != topicFilter {
			continue
		}
		outTopics = append(outTopics, uiprotocol.BoardTopic{
			ID:        t.ID,
			Revision:  t.Revision,
			Title:     t.Title,
			Summary:   t.Summary,
			GoalCount: goalCountByTopic[t.ID],
			UpdatedAt: t.UpdatedAt,
		})
	}

	outGoals := make([]uiprotocol.BoardGoal, 0, len(allGoals))
	summary := uiprotocol.BoardSummary{
		TopicCount:       len(outTopics),
		HeldSuites:       usage.HeldSuites,
		SuccessfulCalls:  usage.SuccessfulCalls,
		SuiteUsageSource: source,
	}
	for _, g := range allGoals {
		if (topicFilter != "" && g.TopicID != topicFilter) || (goalFilter != "" && g.ID != goalFilter) {
			continue
		}
		if !includeClosed && isClosedGoalStatus(g.Status) {
			continue
		}
		summary.GoalCount++
		if g.Status == goalbook.GoalActive {
			summary.ActiveGoalCount++
		}
		if g.PendingQuestion != nil {
			summary.PendingQuestionCount++
		}
		summary.DeliveryCount += len(g.Deliveries)
		projected := s.projectBoardGoal(g, codingSnap)
		if boardReviewProjectionEnabled(ctx) {
			s.projectBoardDeliveryReviews(ctx, g, &projected, codingSnap, goalFilter != "" && receipt == nil)
			s.projectPresalesDeliveryReviews(g, &projected, presalesChecks[g.ID])
		} else {
			projected.RequiredChecks = nil
			projected.RequiredCheckHistory = nil
		}
		outGoals = append(outGoals, projected)
	}

	applyBoardPresalesDeliveryProjection(outGoals, presalesChecks)
	if responseViewOf(ctx) == viewLegacy {
		for i := range outGoals {
			for j := range outGoals[i].Deliveries {
				outGoals[i].Deliveries[j].WithdrawnReason = ""
			}
		}
	}

	wsIdentity := s.workspaceIdentity()
	return uiprotocol.BoardOut{
		WorkspaceLabel: wsIdentity.Label,
		Workspace:      &wsIdentity,
		Summary:        summary,
		Topics:         outTopics,
		Goals:          outGoals,
		Suites:         cloneBuiltinSuites(),
		Receipt:        receipt,
	}, nil
}

func (s *Service) projectBoardGoal(g goalbook.Goal, codingSnap *boardCodingSnapshot) uiprotocol.BoardGoal {
	bg := uiprotocol.BoardGoal{
		ID:             g.ID,
		TopicID:        g.TopicID,
		Revision:       g.Revision,
		SpecRevision:   g.SpecRevision,
		Title:          g.Title,
		Objective:      g.Objective,
		Status:         string(g.Status),
		StatusLabel:    enumLabel(goalStatusLabels, g.Status),
		StatusReason:   g.StatusReason,
		Constraints:    g.Constraints,
		Acceptance:     g.Acceptance,
		RequiredChecks: protocolRequiredChecks(g.RequiredChecks),
		RequiredCheckHistory: mapSlice(g.RequiredCheckHistory, func(rev goalbook.RequiredCheckRevision) uiprotocol.BoardRequiredCheckRevision {
			return uiprotocol.BoardRequiredCheckRevision{
				SpecRevision: rev.SpecRevision, Checks: protocolRequiredChecks(rev.Checks), Title: rev.Title, Objective: rev.Objective,
				Constraints: rev.Constraints, Acceptance: rev.Acceptance,
			}
		}),
		Notes:          mapSlice(g.Notes, func(n goalbook.NoteEntry) string { return n.Text }),
		CurrentTask:    s.projectBoardGoalTask(g, codingSnap),
		PresalesDemand: s.projectBoardGoalPresalesDemand(g),
		Deliveries: mapSlice(g.Deliveries, func(d goalbook.Delivery) uiprotocol.BoardDelivery {
			quoteItems := presalesQuoteItems(d)
			return uiprotocol.BoardDelivery{
				ID:              d.ID,
				Version:         d.Version,
				Kind:            d.Kind,
				Status:          string(d.Status),
				StatusLabel:     enumLabel(deliveryStatusLabels, d.Status),
				RunID:           d.RunID,
				TaskID:          d.TaskID,
				SourceRevision:  d.SourceRevision,
				SourceDigest:    d.SourceDigest,
				Summary:         d.Summary,
				Draft:           d.Draft,
				EvidenceCount:   len(d.Evidence),
				Evidence:        mapSlice(d.Evidence, func(e goalbook.EvidenceItem) uiprotocol.BoardEvidenceItem { return uiprotocol.BoardEvidenceItem(e) }),
				PendingChecks:   d.PendingChecks,
				Conflicts:       slices.Clone(d.Conflicts),
				QuoteItems:      quoteItems,
				SourceNote:      d.SourceNote,
				WithdrawnReason: goalbook.DeliveryWithdrawnReason(d),
				CreatedAt:       d.CreatedAt,

				InteractiveResource: interactiveQuoteRef(d.InteractiveResource, quoteItems),
			}
		}),
		Scores: mapSlice(g.Scores, func(sc goalbook.ScoreRecord) uiprotocol.BoardScore {
			scaleLabel := ""
			if sc.Max > sc.Min && sc.Step > 0 {
				scaleLabel = fmt.Sprintf("%g-%g (步长 %g)", sc.Min, sc.Max, sc.Step)
			}
			return uiprotocol.BoardScore{
				ID:              sc.ID,
				DeliveryID:      sc.DeliveryID,
				DeliveryVersion: sc.DeliveryVersion,
				RaterKind:       string(sc.RaterKind),
				RaterLabel:      enumLabel(raterKindLabels, sc.RaterKind),
				Skipped:         sc.Skipped,
				Value:           clonePtr(sc.Value),
				ScaleLabel:      scaleLabel,
				Comment:         sc.Comment,
				RecordedAt:      sc.RecordedAt,
			}
		}),
		Runs: mapSlice(g.Runs, func(r goalbook.RunRecord) uiprotocol.BoardRun {
			return uiprotocol.BoardRun{
				RunID:         r.RunID,
				TaskID:        r.TaskID,
				InvocationID:  r.InvocationID,
				Agent:         r.Agent,
				Kind:          r.Kind,
				Status:        r.Status,
				SuiteID:       r.SuiteID,
				SuiteRevision: r.SuiteRevision,
				Summary:       r.Summary,
				StartedAt:     r.StartedAt,
				FinishedAt:    clonePtr(r.FinishedAt),
			}
		}),
		UpdatedAt: g.UpdatedAt,
	}
	if g.Suite != nil {
		info, _ := lookupBuiltinSuite(g.Suite.SuiteID, g.Suite.SuiteRevision)
		bg.Suite = &uiprotocol.BoardSuiteBinding{
			SuiteID:         g.Suite.SuiteID,
			SuiteRevision:   g.Suite.SuiteRevision,
			Name:            g.Suite.Name,
			Mode:            info.Mode,
			Dimensions:      fromGoalbookDimensions(g.Suite.Dimensions),
			SelectionReason: g.Suite.SelectionReason,
		}
	}
	if g.PendingQuestion != nil {
		bg.PendingQuestion = projectBoardQuestion(*g.PendingQuestion)
	}
	if q := g.PendingQuestion; q != nil && q.Continuation != nil {
		bg.PlanQuestion = projectBoardPlanQuestion(*q)
	} else if n := len(g.QuestionHistory); n > 0 {
		q := g.QuestionHistory[n-1]
		if q.Continuation != nil {
			if current, ok := g.QuestionAtWait(*q.Continuation, time.Now()); ok {
				bg.PlanQuestion = projectBoardPlanQuestion(current)
			}
		}
	}

	return bg
}

func projectBoardQuestion(q goalbook.Question) *uiprotocol.BoardQuestion {
	bq := &uiprotocol.BoardQuestion{
		ID:               q.ID,
		GoalID:           q.GoalID,
		GoalRevision:     q.GoalRevision,
		QuestionRevision: q.QuestionRevision,
		Kind:             string(q.Kind),
		KindLabel:        enumLabel(questionKindLabels, q.Kind),
		Prompt:           q.Prompt,
		AllowCustom:      q.AllowCustom,
		AllowEmpty:       q.AllowEmpty,
		MinSelect:        q.MinSelect,
		MaxSelect:        q.MaxSelect,
		MinLength:        q.MinLength,
		MaxLength:        q.MaxLength,
		Purpose:          q.Purpose,
		Status:           string(q.Status),
		ExpiresAt:        q.ExpiresAt,
		Options: mapSlice(q.Options, func(o goalbook.QuestionOption) uiprotocol.BoardOption {
			return uiprotocol.BoardOption(o)
		}),
	}
	if q.Score != nil {
		bq.Score = &uiprotocol.BoardScoreSpec{
			Min:             q.Score.Min,
			Max:             q.Score.Max,
			Step:            q.Score.Step,
			AllowSkip:       q.Score.AllowSkip,
			Labels:          q.Score.Labels,
			DeliveryID:      q.Score.DeliveryID,
			DeliveryVersion: q.Score.DeliveryVersion,
		}
	}
	if q.Secret != nil {
		meta := &uiprotocol.BoardSecretMeta{
			Kind:            string(q.Secret.Kind),
			ReceiverService: q.Secret.ReceiverService,
			Purpose:         q.Secret.Purpose,
			TTLSeconds:      q.Secret.TTLSeconds,
		}
		if q.SecretDelivery != nil && q.SecretDelivery.State != "" {
			meta.DeliveryState = string(q.SecretDelivery.State)
			meta.DeliveryID = q.SecretDelivery.DeliveryID
			if !q.SecretDelivery.AttemptedAt.IsZero() {
				t := q.SecretDelivery.AttemptedAt.UTC()
				meta.AttemptedAt = &t
			}
		}
		bq.Secret = meta
	}
	return bq
}

var (
	goalStatusLabels = map[goalbook.GoalStatus]string{
		goalbook.GoalDraft:     "草稿",
		goalbook.GoalActive:    "进行中",
		goalbook.GoalPaused:    "已暂停",
		goalbook.GoalCompleted: "已完成",
		goalbook.GoalCanceled:  "已取消",
	}
	questionKindLabels = map[goalbook.QuestionKind]string{
		goalbook.QuestionSingle: "单选",
		goalbook.QuestionMulti:  "多选",
		goalbook.QuestionText:   "文本",
		goalbook.QuestionScore:  "评分",
		goalbook.QuestionSecret: "凭据",
	}
	deliveryStatusLabels = map[goalbook.DeliveryStatus]string{
		goalbook.DeliveryDraft:      "草稿",
		goalbook.DeliveryReady:      "待复核",
		goalbook.DeliverySuperseded: "已替代",
		goalbook.DeliveryWithdrawn:  "已撤回",
	}
	raterKindLabels = map[goalbook.RaterKind]string{
		goalbook.RaterUser:            "用户",
		goalbook.RaterCustomerService: "客服",
		goalbook.RaterModel:           "模型",
		goalbook.RaterVerifier:        "验收",
	}
)

func enumLabel[T ~string](labels map[T]string, v T) string {
	if label, ok := labels[v]; ok {
		return label
	}
	return string(v)
}

func mapSlice[In, Out any](in []In, fn func(In) Out) []Out {
	if len(in) == 0 {
		return nil
	}
	out := make([]Out, len(in))
	for i, v := range in {
		out[i] = fn(v)
	}
	return out
}

func clonePtr[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func nonEmptyPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func isClosedGoalStatus(s goalbook.GoalStatus) bool {
	return s == goalbook.GoalCanceled || s == goalbook.GoalCompleted
}

func allFiniteFloats(vals ...float64) bool {
	for _, v := range vals {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return false
		}
	}
	return true
}

// validateBoardScoreSpec 校验评分题量表配置并向用户说明量表要求。
func validateBoardScoreSpec(spec *uiprotocol.BoardScoreSpec) *uiprotocol.Problem {
	if spec == nil {
		return problem(uiprotocol.CodeInvalidArgument, "评分量表缺失：请提供有效的 score_spec（如 0-5 步长 0.5 或 1-5 步长 1），要求 min < max、step > 0 且 step 不超过量表跨度。", false)
	}
	if !allFiniteFloats(spec.Min, spec.Max, spec.Step) ||
		spec.Max <= spec.Min || spec.Step <= 0 || spec.Step > spec.Max-spec.Min+1e-9 {
		return problem(uiprotocol.CodeInvalidArgument,
			fmt.Sprintf("评分量表不合法（当前 min=%g, max=%g, step=%g）：请提供有效的 score_spec，要求 min < max、step > 0 且 step 不超过量表跨度。", spec.Min, spec.Max, spec.Step),
			false)
	}
	return nil
}

// scoreAnswerProblem 在评分提交不合法时向用户明确说明当前评分题的量表范围、步长与跳过规则。
func scoreAnswerProblem(spec *goalbook.ScoreSpec, skipped bool, value *float64) *uiprotocol.Problem {
	skipHint := "不可跳过"
	if spec.AllowSkip {
		skipHint = "可跳过"
	}
	scale := fmt.Sprintf("量表要求：%g-%g，步长 %g，%s", spec.Min, spec.Max, spec.Step, skipHint)
	invalid := func(msg string) *uiprotocol.Problem {
		return problem(uiprotocol.CodeInvalidArgument, fmt.Sprintf("%s（%s）。", msg, scale), false)
	}
	switch {
	case skipped && !spec.AllowSkip:
		return invalid("当前评分题不允许跳过")
	case skipped && value != nil:
		return invalid("跳过评分时不能同时填写分值")
	case skipped:
		return invalid("评分提交不合法")
	case value == nil && spec.AllowSkip:
		return invalid("请填写评分分值或显式跳过")
	case value == nil:
		return invalid("请填写评分分值")
	case !allFiniteFloats(*value):
		return invalid("评分分值必须为合法数字")
	case *value < spec.Min-1e-9 || *value > spec.Max+1e-9:
		return invalid(fmt.Sprintf("评分分值 %g 超出范围", *value))
	case math.Abs((*value-spec.Min)/spec.Step-math.Round((*value-spec.Min)/spec.Step)) > 1e-9:
		return invalid(fmt.Sprintf("评分分值 %g 不符合步长要求", *value))
	default:
		return invalid("评分提交不合法")
	}
}

// checkDeliveryNotWithdrawn 拒绝针对已撤回交付物发起或提交评分；其余交付不存在/版本不符仍由 goalbook 校验。
func checkDeliveryNotWithdrawn(g goalbook.Goal, deliveryID string, deliveryVersion int) *uiprotocol.Problem {
	deliveryID = strings.TrimSpace(deliveryID)
	if deliveryID == "" && deliveryVersion <= 0 {
		return nil
	}
	withdrawn := slices.ContainsFunc(g.Deliveries, func(d goalbook.Delivery) bool {
		matched := (deliveryID != "" && d.ID == deliveryID && (deliveryVersion == 0 || d.Version == deliveryVersion)) ||
			(deliveryID == "" && deliveryVersion > 0 && d.Version == deliveryVersion)
		return matched && d.Status == goalbook.DeliveryWithdrawn
	})
	if withdrawn {
		return problem(uiprotocol.CodeInvalidState, "关联交付物已撤回，不能对该版本评分。", false)
	}
	return nil
}

var boardErrMappings = []struct {
	errs      []error
	code, msg string
	retryable bool
}{
	{[]error{goalbook.ErrInvalidInput}, uiprotocol.CodeInvalidArgument, "看板请求参数不合法。", false},
	{[]error{goalbook.ErrNotFound}, uiprotocol.CodeNotFound, "未找到指定的议题、目标或待答问题。", false},
	{[]error{goalbook.ErrConflict, goalbook.ErrStaleQuestion}, uiprotocol.CodeRevisionMismatch, "目标或问题修订已变化，请刷新后重试。", false},
	{[]error{goalbook.ErrIdempotencyMismatch}, uiprotocol.CodeConflict, "同一 command_id 已用于不同请求内容，请更换新的 command_id。", false},
	{[]error{goalbook.ErrGoalBusy}, uiprotocol.CodeConflict, "目标有未结束的运行、待答问题或待审批事项。处理后再删除。", false},
	{[]error{goalbook.ErrQuestionPending}, uiprotocol.CodeConflict, "该目标已有待答问题，请先答复或取消。", false},
	{[]error{
		goalbook.ErrAlreadyAnswered, goalbook.ErrQuestionExpired, goalbook.ErrCrossGoal,
		goalbook.ErrGoalPaused, goalbook.ErrGoalCanceled, goalbook.ErrApprovalClosed, goalbook.ErrClosed,
	}, uiprotocol.CodeInvalidState, "当前目标或待答问题状态不允许该操作。", false},
	{[]error{goalbook.ErrUntrustedSecret}, uiprotocol.CodeAccessDenied, "凭据提问只能由受信宿主服务发起。", false},
	{[]error{goalbook.ErrUnknownSecretSink, goalbook.ErrSecretUnavailable}, uiprotocol.CodeDependencyUnavailable, "受信凭据接收服务当前不可用，本次凭据未发出。", true},
	{[]error{goalbook.ErrSecretRejected}, uiprotocol.CodeSecretRejected, "受信凭据接收方明确拒绝了本次交付，未生效且未自动重发。", false},
	{[]error{goalbook.ErrSecretDeliveryUncertain}, uiprotocol.CodeSecretDeliveryUncertain, "凭据交付回执超时或丢失，已停止且禁止自动重发，请向接收方核对状态。", false},
	{[]error{goalbook.ErrCorrupt}, uiprotocol.CodeInternal, "本地目标状态文件已损坏或版本不兼容，已拒绝加载。", false},
}

func boardKnownProblem(err error) (*uiprotocol.Problem, bool) {
	for _, m := range boardErrMappings {
		if slices.ContainsFunc(m.errs, func(target error) bool { return errors.Is(err, target) }) {
			return problem(m.code, m.msg, m.retryable), true
		}
	}
	return nil, false
}

// boardProblem 把 goalbook 领域错误映射为稳定协议错误，不泄漏文件路径、密钥或底层错误文本。
func boardProblem(err error) *uiprotocol.Problem {
	if p, ok := boardKnownProblem(err); ok {
		return p
	}
	return problem(uiprotocol.CodeInternal, "本地目标看板服务处理失败。", false)
}

// guardGoalAppendWhileTaskBusy 在直接追加目标正文前核对目标的编码任务归属：
// 关联任务仍在运行、待批或待复核时拒绝，要求改走运行中调整，避免静默改写当前审批与工作的依据；
// 已完成（终态）任务仍按原流程追加。该保护只作用于 append_goal，不影响用户有意在看板编辑目标
// 使旧审批失效的既有语义。
//
// 判定必须依靠明确任务与明确归属：任务已不在运行时视为失效关联，不阻塞；明确属于其他目标的
// 任务不阻塞；取不到真状态或归属无法确认时既不放行也不永久锁死，返回可重试错误。
func (s *Service) guardGoalAppendWhileTaskBusy(ctx context.Context, st *goalbook.Store, goalID string) *uiprotocol.Problem {
	if st == nil || s.tasks == nil || s.tasks.cfg.Runtime == nil {
		return nil
	}
	goalID = strings.TrimSpace(goalID)
	if goalID == "" {
		return nil
	}
	g, err := st.GetGoal(goalID)
	if err != nil {
		return nil
	}
	rt := s.tasks.cfg.Runtime
	for _, link := range g.TaskLinks {
		if strings.TrimSpace(link.SuiteID) != "" && strings.TrimSpace(link.SuiteID) != codingSuiteID {
			continue
		}
		taskID := strings.TrimSpace(link.TaskID)
		if taskID == "" {
			continue
		}
		view, getErr := rt.Get(ctx, taskID)
		if getErr != nil {
			if errors.Is(getErr, taskruntime.ErrNotFound) {
				// 任务已不在运行时：这是失效关联，不是仍在运行的任务，不阻塞追加。
				continue
			}
			// 取不到真状态时不能假定任务已结束；返回可重试错误，避免静默绕过运行中保护。
			return problem(uiprotocol.CodeDependencyUnavailable,
				"暂时无法确认目标关联的编码任务状态，请稍后重试；目标未修改。", true)
		}
		if !isCodingTaskView(view) {
			continue
		}
		if !codingTaskOwnedByGoal(view, goalID) {
			if codingTaskGoalID(view) == "" {
				// 编码任务缺少可核验归属：既不能当作已结束放行，也不能凭推测永久锁死，
				// 交由用户先核对任务与目标绑定后重试。
				return problem(uiprotocol.CodeInvalidState,
					"目标关联的编码任务归属无法确认，请先核对任务与目标绑定后重试；目标未修改。", true)
			}
			// 明确属于其他目标的任务不阻塞当前目标，避免把无关任务当成永久锁。
			continue
		}
		if view.Stage.Terminal() {
			// 已终态（含失败、取消、已回退重开前的旧终态）按原流程允许追加。
			continue
		}
		if !view.Stage.Known() {
			return problem(uiprotocol.CodeInvalidState,
				"目标关联的编码任务状态无法确认，请核对任务状态后重试；目标未修改。", true)
		}
		return problem(uiprotocol.CodeInvalidState, "目标关联的编码任务仍在运行或待批，不能直接追加目标正文；请在原对话或看板按 Ctrl+T 提交运行中调整，确认后生效。", false)
	}
	return nil
}
