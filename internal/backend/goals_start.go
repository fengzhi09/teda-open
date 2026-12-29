package backend

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"teda/internal/filelock"
	"teda/internal/goalbook"
	"teda/internal/goalcheck"
	"teda/internal/runmodel"
	"teda/internal/taskruntime"
	"teda/internal/uiprotocol"
	"teda/internal/verification"
)

const (
	goalStartReceiptSchemaVersion = 1
	goalStartReceiptFileName      = "goal-start-receipts.json"
	goalStartReceiptLockName      = "goal-start-receipts.lock"
	goalStartReceiptMaxBytes      = 4 << 20
)

type goalStartMode uint8

const (
	goalStartModeNewTopic goalStartMode = iota + 1
	goalStartModeExistingTopic
	goalStartModeExistingGoal
)

type goalStartReceiptFile struct {
	SchemaVersion int                         `json:"schema_version"`
	Receipts      map[string]goalStartReceipt `json:"receipts"`
}

type goalStartReceipt struct {
	CommandID      string `json:"command_id"`
	RequestHash    string `json:"request_hash"`
	WorkspaceID    string `json:"workspace_id,omitempty"`
	ConfigRevision string `json:"config_revision,omitempty"`
	TopicID        string `json:"topic_id,omitempty"`
	TopicCreated   bool   `json:"topic_created,omitempty"`
	GoalID         string `json:"goal_id,omitempty"`
	GoalCreated    bool   `json:"goal_created,omitempty"`
	InitialGoalRev uint64 `json:"initial_goal_revision,omitempty"`
	SuiteID        string `json:"suite_id"`
	SuiteRevision  string `json:"suite_revision"`
	TaskID         string `json:"task_id,omitempty"`
	// ResultID 记录客服套件本次命令产生的持久结果（交付物或待答问题）；编码套件仍使用 TaskID。
	ResultID string `json:"result_id,omitempty"`
	// VerifierDigest 记录编码套件本次提交实际绑定的验收摘要；目标断言绑定时为绑定摘要，
	// 旧无断言请求保持为空。重放与恢复据此拒绝复用绑定不一致的旧回执。
	VerifierDigest string             `json:"verifier_digest,omitempty"`
	Completed      bool               `json:"completed,omitempty"`
	Review         *goalReviewReceipt `json:"review,omitempty"`
	// InitialUndispatched 标记新回执在初次执行前明确尚未向售前模型派发；
	// 旧版未完成回执缺少该标记且无派发证据时视为不确定，不得重新启动。
	InitialUndispatched bool                       `json:"initial_undispatched,omitempty"`
	PresalesDispatch    *goalStartPresalesDispatch `json:"presales_dispatch,omitempty"`
}

// goalStartPresalesDispatch 记录 ui.goals.start 售前模型派发前的唯一 CAS 证据与收口状态。
type goalStartPresalesDispatch struct {
	CommandID        string    `json:"command_id"`
	RequestHash      string    `json:"request_hash"`
	OwnerInstanceID  string    `json:"owner_instance_id"`
	Subject          string    `json:"subject"`
	WorkspaceID      string    `json:"workspace_id"`
	Store            string    `json:"store"`
	Team             string    `json:"team"`
	GoalID           string    `json:"goal_id"`
	GoalSpecRevision uint64    `json:"goal_spec_revision"`
	SuiteID          string    `json:"suite_id"`
	SuiteRevision    string    `json:"suite_revision"`
	SourceRevision   string    `json:"source_revision"`
	SourceDigest     string    `json:"source_digest"`
	Deadline         time.Time `json:"deadline,omitempty"`
	Phase            string    `json:"phase"`
	ResultID         string    `json:"result_id,omitempty"`
}

const (
	goalStartPresalesPhaseClaimed   = "claimed"
	goalStartPresalesPhaseCompleted = "completed"
	goalStartPresalesPhaseTimeout   = "timeout"
	goalStartPresalesPhaseCanceled  = "canceled"
	goalStartPresalesPhaseFailed    = "failed"
	goalStartPresalesPhaseUnknown   = "unknown"
)

type goalStartFingerprint struct {
	ReviewedPlan           *uiprotocol.GoalReviewedPlanArgs `json:"reviewed_plan,omitempty"`
	ConfirmedPlanDigest    string                           `json:"confirmed_plan_digest,omitempty"`
	ExpectedWorkspaceID    string                           `json:"expected_workspace_id,omitempty"`
	ExpectedConfigRevision string                           `json:"expected_config_revision,omitempty"`
	TopicID                string                           `json:"topic_id,omitempty"`
	TopicTitle             string                           `json:"topic_title,omitempty"`
	TopicSummary           string                           `json:"topic_summary,omitempty"`
	GoalID                 string                           `json:"goal_id,omitempty"`
	ExpectedGoalRevision   uint64                           `json:"expected_goal_revision,omitempty"`
	Draft                  uiprotocol.GoalStartDraft        `json:"draft"`
	SuiteID                string                           `json:"suite_id"`
	SuiteRevision          string                           `json:"suite_revision"`
	Dimensions             *uiprotocol.BoardDimensions      `json:"dimensions,omitempty"`
	Presales               *uiprotocol.PresalesDemandArgs   `json:"presales,omitempty"`
	ProfileRef             string                           `json:"profile_ref,omitempty"`
	WorkspaceRef           string                           `json:"workspace_ref,omitempty"`
	VerifierRef            string                           `json:"verifier_ref,omitempty"`
	ReadRefs               []string                         `json:"read_refs,omitempty"`
	DeadlineSeconds        int                              `json:"deadline_seconds,omitempty"`
	BudgetPolicy           *uiprotocol.TaskBudgetPolicy     `json:"budget_policy,omitempty"`
	Assertions             []goalcheck.Assertion            `json:"assertions,omitempty"`
}

type preparedGoalStart struct {
	reviewedPlan        *uiprotocol.GoalReviewedPlanArgs
	confirmedPlanDigest string
	cmdID               string
	workspaceID         string
	expectedWorkspaceID string
	configRevision      string
	expectedConfigRev   string
	mode                goalStartMode
	topicID             string
	topicTitle          string
	topicSummary        string
	goalID              string
	expectedGoalRev     uint64
	draft               uiprotocol.GoalStartDraft
	suiteBinding        *goalbook.SuiteBinding
	dimensions          *uiprotocol.BoardDimensions
	presales            *uiprotocol.PresalesDemandArgs
	profileRef          string
	workspaceRef        string
	verifierRef         string
	readRefs            []string
	deadlineSeconds     int
	budgetPolicy        *uiprotocol.TaskBudgetPolicy
	// assertions 是用户本次确认并经 goalcheck 校验、规范化的断言；无断言时为空，保持原行为。
	assertions []goalcheck.Assertion
	// verification 是当次提交实际绑定的验收档位；仅在有断言时由 BindGoalAssertions 生成，
	// 绝不写回全局验收器登记。
	verification runmodel.VerifierProfile
	hash         string
}

func (p *preparedGoalStart) taskGoalText() string {
	if p.draft.Objective != "" {
		return p.draft.Objective
	}
	return p.draft.Title
}

// boundVerification 返回当次提交要绑定的验收档位副本；无断言时返回空，保持原版档位行为。
func (p *preparedGoalStart) boundVerification() *runmodel.VerifierProfile {
	if len(p.assertions) == 0 {
		return nil
	}
	out := p.verification
	return &out
}

// goalStartTestHook 仅用于包内测试在持久化边界之间注入精确的跨请求中断。
type goalStartTestHook struct {
	beforeGoalCreate      func(cmdID, topicID string) error
	beforeTaskSubmit      func(cmdID, topicID, goalID string) error
	beforeReceiptComplete func(cmdID, topicID, goalID, taskID string) error
	beforePresalesRun     func(cmdID, topicID, goalID string) error
}

var (
	testGoalStartHookMu sync.RWMutex
	testGoalStartHook   *goalStartTestHook
)

func setTestGoalStartHook(h *goalStartTestHook) {
	testGoalStartHookMu.Lock()
	testGoalStartHook = h
	testGoalStartHookMu.Unlock()
}

func getTestGoalStartHook() *goalStartTestHook {
	testGoalStartHookMu.RLock()
	h := testGoalStartHook
	testGoalStartHookMu.RUnlock()
	return h
}

type keyedLockEntry struct {
	mu   sync.Mutex
	refs int
}

type keyedLockTable struct {
	mu      sync.Mutex
	entries map[string]*keyedLockEntry
}

func newKeyedLockTable() *keyedLockTable {
	return &keyedLockTable{entries: make(map[string]*keyedLockEntry)}
}

func (t *keyedLockTable) lock(key string) func() {
	t.mu.Lock()
	entry := t.entries[key]
	if entry == nil {
		entry = &keyedLockEntry{}
		t.entries[key] = entry
	}
	entry.refs++
	t.mu.Unlock()

	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		t.mu.Lock()
		entry.refs--
		if entry.refs == 0 {
			delete(t.entries, key)
		}
		t.mu.Unlock()
	}
}

var (
	goalStartWorkspaceLocks = newKeyedLockTable()
	goalStartReceiptLocks   = newKeyedLockTable()
)

func goalStartTopicCmdID(cmdID string) string { return "goal-start-topic:" + cmdID }
func goalStartGoalCmdID(cmdID string) string  { return "goal-start-goal:" + cmdID }

// goalsStart 处理 ui.goals.start：受信前端确认后统一完成前置校验、持久议题/目标落盘（或既有目标核对）
// 并复用 s.submitTask 进入既有编码套件 DAG 严格路径，绝不另开简化执行循环。
func (s *Service) goalsStart(ctx context.Context, args uiprotocol.GoalsStartArgs) (uiprotocol.GoalsStartOut, *uiprotocol.Problem) {
	var out uiprotocol.GoalsStartOut
	if args.LookupOnly && args.ReviewedPlan == nil {
		return out, problem(uiprotocol.CodeInvalidArgument, "只查回执仅支持原已审阅请求。", false)
	}

	req, prob := s.prepareGoalStart(ctx, args)
	if prob != nil {
		return out, prob
	}

	unlock := goalStartWorkspaceLocks.lock(s.boardWorkspaceID())
	defer unlock()

	if err := ctx.Err(); err != nil {
		return out, mapError(ctx, err, "请求已取消。")
	}

	rec, hasRec, prob := s.loadGoalStartReceipt(req.cmdID)
	if prob != nil {
		return out, prob
	}
	if hasRec {
		ctx = context.WithValue(ctx, goalStartOpeningKey{}, goalStartOpeningSink{})
		if rec.WorkspaceID != "" && rec.WorkspaceID != req.workspaceID {
			return out, problem(uiprotocol.CodeConflict, "已记录的启动回执所属工作空间与当前后台不一致，拒绝重放。", false)
		}
		if rec.RequestHash != req.hash {
			return out, problem(uiprotocol.CodeConflict, "同一 command_id 已用于不同的目标内容或执行引用，未执行任何操作，请更换新的 command_id。", false)
		}
		if !rec.Completed && rec.ConfigRevision != "" && rec.ConfigRevision != req.configRevision {
			return out, problem(uiprotocol.CodeRegistrationChanged, "受信配置修订已变化，不能沿未完成回执继续提交，请刷新可选项后使用新的 command_id 重新确认。", false)
		}
	}

	if args.LookupOnly {
		if req.reviewedPlan == nil {
			return out, problem(uiprotocol.CodeInvalidArgument, "只查回执仅支持原已审阅请求。", false)
		}
		wsIdent := s.workspaceIdentity()
		baseOut := uiprotocol.GoalsStartOut{CommandID: req.cmdID, Replayed: false, Workspace: &wsIdent,
			ConfigRevision: req.configRevision, SuiteID: req.suiteBinding.SuiteID, SuiteRevision: req.suiteBinding.SuiteRevision,
			GoalID: req.goalID, TopicID: req.topicID}
		if !hasRec {
			baseOut.LookupPending = true
			return baseOut, nil
		}
		if rec.GoalID != req.goalID && req.goalID != "" {
			return out, problem(uiprotocol.CodeConflict, "原命令回执与本次目标不一致，拒绝复用。", false)
		}
		baseOut.TopicID, baseOut.GoalID = rec.TopicID, rec.GoalID
		if rec.Completed {
			st, prob := s.openBoardStore()
			if prob != nil {
				return out, prob
			}
			if rec.SuiteID == uiprotocol.SuiteCustomerServiceID {
				return s.replayPresalesGoalStart(ctx, st, req, rec)
			}
			if rec.TaskID != "" {
				return s.replayCompletedGoalStart(ctx, st, req, rec)
			}
			baseOut.Replayed = true
			return baseOut, nil
		}
		st, prob := s.openBoardStore()
		if prob != nil {
			return out, prob
		}
		if linkRec, err := st.GetReceipt("coding-link:" + req.cmdID); err == nil &&
			linkRec.Operation == "link_task" && linkRec.TargetID == rec.GoalID && strings.TrimSpace(linkRec.ResultID) != "" {
			linked := rec
			linked.TaskID = linkRec.ResultID
			linked.Completed = true
			// 已链接但尚未记录完成的回执只读对账；可信验收摘要沿用原回执，
			// 只在本次请求确实带有已绑定摘要时交叉核对，不用空的本次摘要覆盖原记录。
			if d := strings.TrimSpace(req.verification.Digest); d != "" && strings.TrimSpace(linked.VerifierDigest) != "" {
				linked.VerifierDigest = d
			}
			if out, prob := s.replayCompletedGoalStart(ctx, st, req, linked); prob == nil {
				return out, nil
			}
		}
		baseOut.LookupPending = true
		return baseOut, nil
	}

	st, prob := s.openBoardStore()
	if prob != nil {
		return out, prob
	}

	if hasRec && rec.Completed {
		// 客服套件的结果是持久交付物或待答问题，不是 L2 任务；按同一 command_id 重放既有终态，
		// 不重复查询商品、不重复创建交付、不覆盖原结果。
		if rec.SuiteID == uiprotocol.SuiteCustomerServiceID {
			return s.replayPresalesGoalStart(ctx, st, req, rec)
		}
		if rec.TaskID != "" {
			return s.replayCompletedGoalStart(ctx, st, req, rec)
		}
	}

	if !hasRec {
		var prefill goalStartReceipt
		prefill, prob = s.preflightFreshGoalStart(ctx, st, req)
		if prob != nil {
			return out, prob
		}
		if err := ctx.Err(); err != nil {
			return out, mapError(ctx, err, "请求已取消。")
		}
		if prob := s.saveGoalStartReceipt(prefill); prob != nil {
			return out, prob
		}
		rec = prefill
	}

	return s.executeGoalStart(ctx, st, req, rec)
}

func validateExpectedWorkspaceID(raw string, identity uiprotocol.WorkspaceIdentityOut) (string, *uiprotocol.Problem) {
	if raw == "" {
		return "", nil
	}
	trimmed := strings.TrimSpace(raw)
	if !validWorkspaceID(trimmed) {
		return "", problem(uiprotocol.CodeInvalidArgument, "expected_workspace_id 不合法。", false)
	}
	if trimmed != identity.WorkspaceID {
		return "", problem(uiprotocol.CodeRegistrationChanged, "请求绑定的工作空间身份与当前后台不一致，未执行任何操作，请刷新后重新确认。", false)
	}
	return trimmed, nil
}

// prepareGoalStart 在触碰目标簿、预置套件目录或任务运行时前完成全部无副作用校验与规范化。
func (s *Service) prepareGoalStart(ctx context.Context, args uiprotocol.GoalsStartArgs) (*preparedGoalStart, *uiprotocol.Problem) {
	if prob := guardInstance(s.instanceID, args.ExpectedBackendInstanceID); prob != nil {
		return nil, prob
	}
	if !args.Confirmed {
		return nil, problem(uiprotocol.CodeConsentRequired, "尚未取得用户明确确认，未创建目标也未启动执行。", false)
	}
	if !taskCommandPattern.MatchString(args.CommandID) {
		return nil, taskInvalid("command_id 必须是 1 到 64 字节的字母、数字、. _ : -，且以字母或数字开头。")
	}

	wsIdentity := s.workspaceIdentity()
	expWSID, prob := validateExpectedWorkspaceID(args.ExpectedWorkspaceID, wsIdentity)
	if prob != nil {
		return nil, prob
	}
	if prob := s.guardBoardWritable(); prob != nil {
		return nil, prob
	}

	expConfigRev := strings.TrimSpace(args.ExpectedConfigRevision)
	if args.ExpectedConfigRevision != "" && expConfigRev == "" {
		return nil, taskInvalid("expected_config_revision 不能为空白。")
	}

	suiteID := strings.TrimSpace(args.SuiteID)
	suiteRev := strings.TrimSpace(args.SuiteRevision)
	if suiteID == "" || suiteRev == "" {
		return nil, problem(uiprotocol.CodeInvalidArgument, "必须显式指定 suite_id 与 suite_revision，不能自动选择默认套件或修订。", false)
	}
	suiteInfo, ok := lookupBuiltinSuite(suiteID, suiteRev)
	if !ok {
		return nil, problem(uiprotocol.CodeInvalidArgument, "仅支持预置套件 teda/coding(1) 或 teda/customer-service(2)，且修订必须精确匹配。", false)
	}
	if args.Dimensions != nil {
		if _, prob := validateBoardDimensions(*args.Dimensions); prob != nil {
			return nil, prob
		}
	}

	isPresales := suiteInfo.SuiteID == uiprotocol.SuiteCustomerServiceID
	var parsedPresales parsedPresalesDemand
	switch suiteInfo.SuiteID {
	case uiprotocol.SuiteCustomerServiceID:
		// 客服草稿套件不依赖 L2 任务运行时、编程工程、执行档位或验收器；
		// 但工作空间与配置修订口径必须与预览、看板完全一致，且绝不接受编程引用。
		if expConfigRev != "" && expConfigRev != wsIdentity.ConfigRevision {
			return nil, problem(uiprotocol.CodeRegistrationChanged, "受信配置修订已变化，请刷新可选项后重新确认。", false)
		}
		if strings.TrimSpace(args.ProfileRef) != "" ||
			strings.TrimSpace(args.WorkspaceRef) != "" ||
			strings.TrimSpace(args.VerifierRef) != "" ||
			len(args.ReadRefs) > 0 ||
			args.DeadlineSeconds != 0 ||
			args.BudgetPolicy != nil ||
			(len(args.Assertions) > 0 || len(args.Draft.RequiredChecks) > 0) {
			return nil, problem(uiprotocol.CodeInvalidArgument, "售前客服套件不接受编程执行引用、期限、任务预算策略或编码验收断言参数。", false)
		}
		if args.Presales != nil {
			var prob *uiprotocol.Problem
			parsedPresales, prob = parsePresalesDemandArgs(args.Presales)
			if prob != nil {
				return nil, prob
			}
		}
	case uiprotocol.SuiteCodingID:
		if args.Presales != nil {
			return nil, problem(uiprotocol.CodeInvalidArgument, "仅售前客服套件接受结构化顾客条件参数（presales）。", false)
		}
		// 继续完成编程套件与 L2 运行时校验。
	default:
		return nil, problem(uiprotocol.CodeInvalidArgument, "不支持的预置套件。", false)
	}

	var (
		assertions        []goalcheck.Assertion
		boundVerification runmodel.VerifierProfile
	)
	if !isPresales {
		if prob := s.tasks.require(); prob != nil {
			return nil, prob
		}
		if expConfigRev != "" && expConfigRev != s.tasks.configRevision {
			if _, _, _, prob := s.tasks.validateSelection(uiprotocol.TasksSubmitArgs{
				ExpectedConfigRevision: expConfigRev,
			}); prob != nil {
				return nil, prob
			}
		}

		if strings.TrimSpace(args.ProfileRef) == "" {
			return nil, taskInvalid("profile_ref 必填，不能自动选择默认执行档位。")
		}
		if strings.TrimSpace(args.WorkspaceRef) == "" {
			return nil, taskInvalid("workspace_ref 必填，不能自动选择默认工程。")
		}
		if strings.TrimSpace(args.VerifierRef) == "" {
			return nil, taskInvalid("verifier_ref 必填，不能自动选择默认验收档位。")
		}
		ws, ver, _, prob := s.tasks.validateSelection(uiprotocol.TasksSubmitArgs{
			ExpectedConfigRevision: expConfigRev,
			WorkspaceRef:           args.WorkspaceRef,
			VerifierRef:            args.VerifierRef,
			ReadRefs:               args.ReadRefs,
		})
		if prob != nil {
			return nil, prob
		}
		if _, prob := requiredEvidencePolicy(ws, ver.Ref, domainRequiredChecks(args.Draft.RequiredChecks)); prob != nil {
			return nil, prob
		}
		profile := s.tasks.profiles[args.ProfileRef]
		if profile == nil {
			return nil, taskInvalid("profile_ref 未登记。")
		}
		if !profile.Available {
			return nil, taskUnavailable(profile.UnavailableReason)
		}
		if _, prob := s.tasks.deadline(args.DeadlineSeconds); prob != nil {
			return nil, prob
		}

		// 目标断言只能在编码套件使用，且必须在创建目标、写回执或提交任务前完成校验与绑定。
		// 绑定只产生当次运行的档位副本，不覆盖全局验收器登记；登记或固定资料漂移立即拒绝。
		if len(args.Assertions) > 0 {
			canonical, prob := normalizeGoalStartAssertions(goalCheckAssertionsFromProtocol(args.Assertions))
			if prob != nil {
				return nil, prob
			}
			assertions = canonical
			// 已受审请求在准备阶段只规范化断言，不在查回执或保护判定前扫描验收根；
			// 实际内容绑定延后到确认新派发时先过投影守卫后执行。旧非受审调用保持原合同。
			if args.ReviewedPlan == nil {
				bound, err := verification.BindGoalAssertionsWithBudget(ver.Profile, canonical, s.tasks.treeBudget())
				if err != nil {
					return nil, goalAssertionProblem(err)
				}
				boundVerification = bound
			}
		}
	}

	var normBudgetPolicy *uiprotocol.TaskBudgetPolicy
	if args.BudgetPolicy != nil {
		converted, prob := taskBudgetPolicyFromProtocol(*args.BudgetPolicy)
		if prob != nil {
			return nil, prob
		}
		normBudgetPolicy = taskBudgetPolicyToProtocol(&converted)
	}

	topicID := strings.TrimSpace(args.TopicID)
	topicTitle := strings.TrimSpace(args.TopicTitle)
	topicSummary := strings.TrimSpace(args.TopicSummary)
	goalID := strings.TrimSpace(args.GoalID)
	expectedGoalRev := args.ExpectedGoalRevision

	hasExistingGoal := goalID != "" || expectedGoalRev > 0
	hasNewTopic := topicTitle != "" || topicSummary != ""

	var mode goalStartMode
	switch {
	case hasExistingGoal:
		if goalID == "" || expectedGoalRev == 0 {
			return nil, problem(uiprotocol.CodeInvalidArgument, "启动已有目标必须同时提供 goal_id 与 expected_goal_revision。", false)
		}
		if hasNewTopic {
			return nil, problem(uiprotocol.CodeInvalidArgument, "启动已有目标时不能同时提供 topic_title 或 topic_summary。", false)
		}
		mode = goalStartModeExistingGoal
	case topicID != "" && hasNewTopic:
		return nil, problem(uiprotocol.CodeInvalidArgument, "新建目标时不能同时指定已有 topic_id 与新建 topic_title。", false)
	case topicID == "" && !hasNewTopic:
		return nil, problem(uiprotocol.CodeInvalidArgument, "必须显式指定已有 goal_id 与修订、已有 topic_id，或新建 topic_title，不能自动选择默认议题。", false)
	case hasNewTopic:
		if topicTitle == "" {
			return nil, problem(uiprotocol.CodeInvalidArgument, "新建议题必须提供非空 topic_title。", false)
		}
		mode = goalStartModeNewTopic
	default:
		mode = goalStartModeExistingTopic
	}

	if args.ReviewedPlan != nil {
		if p := validateReviewedGoalStartArgs(ctx, args, mode, expWSID, expConfigRev, isPresales); p != nil {
			return nil, p
		}
	}
	if args.ConfirmedPlanDigest != "" && (mode != goalStartModeExistingGoal || isPresales) {
		return nil, taskInvalid("confirmed_plan_digest 仅用于启动已有编码目标。")
	}
	draft := uiprotocol.GoalStartDraft{
		Title:          strings.TrimSpace(args.Draft.Title),
		Objective:      strings.TrimSpace(args.Draft.Objective),
		Constraints:    cleanGoalStartStrings(args.Draft.Constraints),
		Acceptance:     cleanGoalStartStrings(args.Draft.Acceptance),
		RequiredChecks: args.Draft.RequiredChecks,
		Note:           strings.TrimSpace(args.Draft.Note),
	}
	if args.ReviewedPlan != nil && len(draft.RequiredChecks) == 0 {
		draft.RequiredChecks = nil
	}
	if draft.Title == "" {
		return nil, problem(uiprotocol.CodeInvalidArgument, "目标草稿缺少题名（draft.title）。", false)
	}
	if mode != goalStartModeExistingGoal {
		if draft.Objective == "" {
			return nil, problem(uiprotocol.CodeInvalidArgument, "新建目标时目标草稿必须包含正文（draft.objective）。", false)
		}
	} else if draft.Note != "" {
		return nil, problem(uiprotocol.CodeInvalidArgument, "启动已有目标时不能在 draft.note 中附带新增备注，请先在看板更新目标后再确认。", false)
	}

	taskGoal := draft.Objective
	if taskGoal == "" {
		taskGoal = draft.Title
	}
	if len(taskGoal) > uiprotocol.TaskGoalMaxBytes {
		return nil, problem(uiprotocol.CodeBudgetExceeded, "目标正文超出长度上限。", false)
	}
	if isPresales {
		// 在创建 Topic/Goal 前核对草稿中的显式店铺要求与受禁操作，越权店铺/发单/售后不得先落盘再被拒绝。
		authStore := s.resolveAuthorizedPresalesStoreForDraft(ctx, goalID)
		if mode != goalStartModeExistingGoal && parsedPresales.demand.Fit == nil {
			if prob := validatePresalesDraftScopeForAuthorized(presalesScopeDraft(draft, parsedPresales), authStore); prob != nil {
				return nil, prob
			}
		}
		if prob := validatePresalesDemandPolicy(parsedPresales, authStore); prob != nil {
			return nil, prob
		}
	}

	suiteBinding, prob := s.buildManualSuiteBinding(ctx, suiteInfo.SuiteID, suiteInfo.SuiteRevision, args.Dimensions)
	if prob != nil {
		return nil, prob
	}
	if isPresales {
		// 客服开工前实时重检同工程已发布正式资料或显式演示选择；缺失、撤权、过期或损坏均在落盘前阻断，绝不回退演示。
		if prob := s.checkPresalesStartMaterials(ctx); prob != nil {
			return nil, prob
		}
	} else {
		if prob := s.verifyCodingSuiteAuthorized(ctx); prob != nil {
			return nil, prob
		}
	}

	var normDims *uiprotocol.BoardDimensions
	if suiteBinding.Dimensions != nil {
		normDims = fromGoalbookDimensions(suiteBinding.Dimensions)
	}
	var readRefs []string
	if len(args.ReadRefs) > 0 {
		readRefs = slices.Clone(args.ReadRefs)
	}

	fp := goalStartFingerprint{
		ReviewedPlan:           args.ReviewedPlan,
		ConfirmedPlanDigest:    args.ConfirmedPlanDigest,
		ExpectedWorkspaceID:    expWSID,
		ExpectedConfigRevision: expConfigRev,
		TopicID:                topicID,
		TopicTitle:             topicTitle,
		TopicSummary:           topicSummary,
		GoalID:                 goalID,
		ExpectedGoalRevision:   expectedGoalRev,
		Draft:                  draft,
		SuiteID:                suiteBinding.SuiteID,
		SuiteRevision:          suiteBinding.SuiteRevision,
		Dimensions:             normDims,
		Presales:               args.Presales,
		ProfileRef:             args.ProfileRef,
		WorkspaceRef:           args.WorkspaceRef,
		VerifierRef:            args.VerifierRef,
		ReadRefs:               readRefs,
		DeadlineSeconds:        args.DeadlineSeconds,
		BudgetPolicy:           normBudgetPolicy,
		Assertions:             assertions,
	}
	hash, err := hashGoalStartFingerprint(fp)
	if err != nil {
		return nil, problem(uiprotocol.CodeInternal, "计算目标启动请求指纹失败。", false)
	}

	return &preparedGoalStart{
		reviewedPlan:        args.ReviewedPlan,
		confirmedPlanDigest: args.ConfirmedPlanDigest,
		cmdID:               args.CommandID,
		workspaceID:         wsIdentity.WorkspaceID,
		expectedWorkspaceID: expWSID,
		configRevision:      wsIdentity.ConfigRevision,
		expectedConfigRev:   expConfigRev,
		mode:                mode,
		topicID:             topicID,
		topicTitle:          topicTitle,
		topicSummary:        topicSummary,
		goalID:              goalID,
		expectedGoalRev:     expectedGoalRev,
		draft:               draft,
		suiteBinding:        suiteBinding,
		dimensions:          normDims,
		presales:            args.Presales,
		profileRef:          args.ProfileRef,
		workspaceRef:        args.WorkspaceRef,
		verifierRef:         args.VerifierRef,
		readRefs:            readRefs,
		deadlineSeconds:     args.DeadlineSeconds,
		budgetPolicy:        normBudgetPolicy,
		assertions:          assertions,
		verification:        boundVerification,
		hash:                hash,
	}, nil
}

// preflightFreshGoalStart 在写入任何回执、创建 Topic/Goal 或提交任务前，完成目标簿与运行时的只读预检。
func (s *Service) preflightFreshGoalStart(
	ctx context.Context,
	st *goalbook.Store,
	req *preparedGoalStart,
) (goalStartReceipt, *uiprotocol.Problem) {
	// 防止复用已在 ui.board.apply、ui.tasks.submit 或孤立派生命令中使用过的 command_id。
	for _, check := range []struct {
		key string
		msg string
	}{
		{req.cmdID, "同一 command_id 已用于其他看板命令，请更换新的 command_id。"},
		{"coding-link:" + req.cmdID, "同一 command_id 已用于其他任务绑定，请更换新的 command_id。"},
		{goalStartTopicCmdID(req.cmdID), "同一 command_id 已有未登记的议题创建回执，请更换新的 command_id。"},
		{goalStartGoalCmdID(req.cmdID), "同一 command_id 已有未登记的目标创建回执，请更换新的 command_id。"},
		{reviewedGoalBindingCommand(req.cmdID), "同一 command_id 已绑定到另一个方案，请核对原回执。"},
	} {
		_, err := st.GetReceipt(check.key)
		if err == nil {
			return goalStartReceipt{}, problem(uiprotocol.CodeConflict, check.msg, false)
		}
		if !errors.Is(err, goalbook.ErrNotFound) {
			return goalStartReceipt{}, boardProblem(err)
		}
	}

	rec := goalStartReceipt{
		CommandID:           req.cmdID,
		RequestHash:         req.hash,
		WorkspaceID:         req.workspaceID,
		ConfigRevision:      req.configRevision,
		SuiteID:             req.suiteBinding.SuiteID,
		SuiteRevision:       req.suiteBinding.SuiteRevision,
		InitialUndispatched: req.suiteBinding.SuiteID == uiprotocol.SuiteCustomerServiceID,
	}

	switch req.mode {
	case goalStartModeExistingTopic:
		if _, err := st.GetTopic(req.topicID); err != nil {
			return goalStartReceipt{}, boardProblem(err)
		}
		rec.TopicID = req.topicID
	case goalStartModeExistingGoal:
		var g goalbook.Goal
		var prob *uiprotocol.Problem
		if req.reviewedPlan != nil {
			g, rec.Review, prob = s.confirmReviewedGoalPlan(ctx, st, req)
		} else {
			g, prob = validateExistingGoalForStart(st, req)
		}
		if prob != nil {
			return goalStartReceipt{}, prob
		}
		if req.suiteBinding.SuiteID == uiprotocol.SuiteCustomerServiceID {
			parsed, prob := parsePresalesDemandArgs(req.presales)
			if prob != nil {
				return goalStartReceipt{}, prob
			}
			effective := s.resolveGoalPresalesDemand(g, parsed)
			authStore := s.resolveAuthorizedPresalesStoreForDraft(ctx, g.ID)
			if prob := validatePresalesDemandPolicy(effective, authStore); prob != nil {
				return goalStartReceipt{}, prob
			}
			if effective.demand.Fit == nil {
				if prob := validatePresalesDraftScopeForAuthorized(presalesScopeDraft(req.draft, effective), authStore); prob != nil {
					return goalStartReceipt{}, prob
				}
			}
		} else if req.suiteBinding.SuiteID == uiprotocol.SuiteCodingID && rec.Review == nil {
			if _, prob := s.confirmGoalPlanningInput(ctx, g, req.confirmedPlanDigest); prob != nil {
				return goalStartReceipt{}, prob
			}
		}
		rec.TopicID = g.TopicID
		rec.GoalID = g.ID
		rec.InitialGoalRev = g.Revision
	}

	// 客服草稿套件不使用 L2 任务运行时；编程套件才需要确认没有活动任务。
	if req.suiteBinding.SuiteID != uiprotocol.SuiteCustomerServiceID {
		if prob := s.checkTaskRuntimeIdle(ctx); prob != nil {
			return goalStartReceipt{}, prob
		}
	}
	return rec, nil
}

func validateExistingGoalForStart(st *goalbook.Store, req *preparedGoalStart) (goalbook.Goal, *uiprotocol.Problem) {
	g, err := st.GetGoal(req.goalID)
	if err != nil {
		return goalbook.Goal{}, boardProblem(err)
	}
	if req.topicID != "" && g.TopicID != req.topicID {
		return goalbook.Goal{}, problem(uiprotocol.CodeInvalidArgument, "topic_id 与已有目标所属议题不一致，已拒绝串目标启动。", false)
	}
	if g.Revision != req.expectedGoalRev {
		return goalbook.Goal{}, problem(uiprotocol.CodeRevisionMismatch, "目标修订已变化，请刷新目标板后重新确认。", false)
	}
	if g.Status != goalbook.GoalActive {
		return goalbook.Goal{}, problem(uiprotocol.CodeInvalidState, "当前目标状态不允许启动该套件。", false)
	}
	if g.PendingQuestion != nil {
		return goalbook.Goal{}, problem(uiprotocol.CodeInvalidState, "目标存在待答复问题，请先答复后再启动该套件。", false)
	}
	if g.Suite == nil || g.Suite.SuiteID != req.suiteBinding.SuiteID || g.Suite.SuiteRevision != req.suiteBinding.SuiteRevision {
		return goalbook.Goal{}, problem(uiprotocol.CodeInvalidState, "已有目标未绑定所请求的套件与修订，请先在看板确认套件绑定。", false)
	}
	if req.dimensions != nil {
		existingDims := fromGoalbookDimensions(g.Suite.Dimensions)
		if existingDims == nil || *existingDims != *req.dimensions {
			return goalbook.Goal{}, problem(uiprotocol.CodeInvalidArgument, "请求维度与已有目标当前绑定的维度不一致，请先在看板更新后再确认。", false)
		}
	}
	if strings.TrimSpace(g.Title) != req.draft.Title {
		return goalbook.Goal{}, problem(uiprotocol.CodeInvalidArgument, "目标草稿题名与既有目标不一致，请刷新后重新确认。", false)
	}
	if strings.TrimSpace(g.Objective) != req.draft.Objective {
		return goalbook.Goal{}, problem(uiprotocol.CodeInvalidArgument, "目标草稿正文与既有目标不一致，请刷新后重新确认。", false)
	}
	if !slices.Equal(cleanGoalStartStrings(g.Constraints), req.draft.Constraints) {
		return goalbook.Goal{}, problem(uiprotocol.CodeInvalidArgument, "目标草稿约束与既有目标不一致，请刷新后重新确认。", false)
	}
	if !slices.Equal(cleanGoalStartStrings(g.Acceptance), req.draft.Acceptance) {
		return goalbook.Goal{}, problem(uiprotocol.CodeInvalidArgument, "目标草稿验收条件与既有目标不一致，请刷新后重新确认。", false)
	}
	if !goalcheck.EqualRequiredChecks(g.RequiredChecks, domainRequiredChecks(req.draft.RequiredChecks)) {
		return goalbook.Goal{}, problem(uiprotocol.CodeInvalidArgument, "目标草稿的独立验收分项与既有目标不一致，请核对分项标识、名称、范围和验收器。", false)
	}
	expectedGoal := codingGoalText(g)
	if expectedGoal == "" {
		return goalbook.Goal{}, taskInvalid("目标正文与标题均为空，无法启动该套件。")
	}
	if len(expectedGoal) > uiprotocol.TaskGoalMaxBytes {
		return goalbook.Goal{}, problem(uiprotocol.CodeBudgetExceeded, "目标正文超出长度上限。", false)
	}
	return g, nil
}

func (s *Service) checkTaskRuntimeIdle(ctx context.Context) *uiprotocol.Problem {
	summaries, err := s.tasks.cfg.Runtime.List(ctx, taskMaxEventPage)
	if err != nil {
		return taskProblem(err)
	}
	for _, item := range summaries {
		if !item.Stage.Terminal() && item.Stage != taskruntime.StagePaused && item.Stage != taskruntime.StagePendingReview {
			return problem(uiprotocol.CodeBusy, "已有运行处于活动状态，请等待或先取消。", true)
		}
	}
	return nil
}

func (s *Service) executeGoalStart(
	ctx context.Context,
	st *goalbook.Store,
	req *preparedGoalStart,
	rec goalStartReceipt,
) (uiprotocol.GoalsStartOut, *uiprotocol.Problem) {
	var out uiprotocol.GoalsStartOut
	hook := getTestGoalStartHook()

	// 1. 新建（或经回执恢复）议题。
	if req.mode == goalStartModeNewTopic && rec.TopicID == "" {
		top, _, err := st.CreateTopic(goalbook.CreateTopicInput{
			CommandID: goalStartTopicCmdID(req.cmdID),
			Title:     req.topicTitle,
			Summary:   req.topicSummary,
		})
		if err != nil {
			return out, boardProblem(err)
		}
		rec.TopicID = top.ID
		rec.TopicCreated = true
		if prob := s.saveGoalStartReceipt(rec); prob != nil {
			return out, prob
		}
	}

	// 2. 新建（或经回执恢复）目标并绑定已授权套件。
	if req.mode != goalStartModeExistingGoal && rec.GoalID == "" {
		if hook != nil && hook.beforeGoalCreate != nil {
			if err := hook.beforeGoalCreate(req.cmdID, rec.TopicID); err != nil {
				return out, mapError(ctx, err, "请求在创建目标前已中断。")
			}
		}
		g, goalRec, err := st.CreateGoal(goalbook.CreateGoalInput{
			CommandID:      goalStartGoalCmdID(req.cmdID),
			TopicID:        rec.TopicID,
			Title:          req.draft.Title,
			Objective:      req.draft.Objective,
			Suite:          req.suiteBinding,
			Constraints:    req.draft.Constraints,
			Acceptance:     req.draft.Acceptance,
			RequiredChecks: domainRequiredChecks(req.draft.RequiredChecks),
			Note:           req.draft.Note,
		})
		if err != nil {
			return out, boardProblem(err)
		}
		rec.GoalID = g.ID
		rec.GoalCreated = true
		rec.InitialGoalRev = goalRec.Revision
		if prob := s.saveGoalStartReceipt(rec); prob != nil {
			return out, prob
		}
	}

	// 客服草稿套件不进入 L2/编程 DAG：复用 runBuiltinPresales 的实时授权、目标锁、命令回执与交付语义。
	if req.suiteBinding.SuiteID == uiprotocol.SuiteCustomerServiceID {
		return s.executePresalesGoalStart(ctx, st, req, rec)
	}

	if hook != nil && hook.beforeTaskSubmit != nil {
		if err := hook.beforeTaskSubmit(req.cmdID, rec.TopicID, rec.GoalID); err != nil {
			return out, mapError(ctx, err, "请求在提交编码任务前已中断。")
		}
	}

	// 3. 若上次中断发生在 s.submitTask 完成 LinkTask 之后、写回 Completed 标记之前，直接恢复原任务回执而不重复派发。
	if linkRec, err := st.GetReceipt("coding-link:" + req.cmdID); err == nil {
		if linkRec.Operation != "link_task" || linkRec.TargetID != rec.GoalID || strings.TrimSpace(linkRec.ResultID) == "" {
			return out, problem(uiprotocol.CodeConflict, "同一 command_id 已绑定到其他目标，拒绝跨目标重绑。", false)
		}
		rec.TaskID = linkRec.ResultID
		if d := strings.TrimSpace(req.verification.Digest); d != "" {
			rec.VerifierDigest = d
		}
		rec.Completed = true
		replayedOut, prob := s.replayCompletedGoalStart(ctx, st, req, rec)
		if prob != nil {
			return out, prob
		}
		if prob := s.saveGoalStartReceipt(rec); prob != nil {
			return out, prob
		}
		return replayedOut, nil
	} else if !errors.Is(err, goalbook.ErrNotFound) {
		return out, boardProblem(err)
	}

	if rec.Review != nil {
		rev, p := s.bindReviewedGoal(ctx, st, req, rec)
		if p != nil {
			return out, p
		}
		rec.InitialGoalRev = rev
	}

	// 4. 复用既有 s.submitTask 走 BoardGoalID / BoardGoalRevision 严格编码套件 DAG 路径。
	// 目标断言只经此内部选项传入，ui.tasks.submit 与 MCP 无法构造，绑定结果只进入当次 spec.Verification。
	detail, prob := s.submitTaskWithOptions(ctx, uiprotocol.TasksSubmitArgs{
		CommandID:                 req.cmdID,
		Goal:                      req.taskGoalText(),
		GoalMode:                  uiprotocol.TaskGoalHost,
		ProfileRef:                req.profileRef,
		WorkspaceRef:              req.workspaceRef,
		ReadRefs:                  slices.Clone(req.readRefs),
		VerifierRef:               req.verifierRef,
		DeadlineSeconds:           req.deadlineSeconds,
		ExpectedBackendInstanceID: s.instanceID,
		ExpectedConfigRevision:    req.expectedConfigRev,
		BoardGoalID:               rec.GoalID,
		BoardGoalRevision:         rec.InitialGoalRev,
		BudgetPolicy:              req.budgetPolicy,
	}, taskSubmitOptions{verification: req.boundVerification(), confirmedPlanDigest: req.confirmedPlanDigest, reviewedGoal: rec.Review})
	if prob != nil {
		return out, prob
	}

	if hook != nil && hook.beforeReceiptComplete != nil {
		if err := hook.beforeReceiptComplete(req.cmdID, rec.TopicID, rec.GoalID, detail.TaskID); err != nil {
			return out, mapError(ctx, err, "请求在落盘启动回执前已中断。")
		}
	}

	rec.TaskID = detail.TaskID
	if len(req.assertions) > 0 {
		rec.VerifierDigest = req.verification.Digest
	}
	rec.Completed = true
	if prob := s.saveGoalStartReceipt(rec); prob != nil {
		return out, prob
	}

	latestGoal, err := st.GetGoal(rec.GoalID)
	if err != nil {
		return out, boardProblem(err)
	}
	return s.buildGoalsStartOut(rec, latestGoal, detail, false), nil
}

func activeOrLastRun(view taskruntime.TaskView) *taskruntime.RunView {
	if view.ActiveRun != nil {
		return view.ActiveRun
	}
	return view.LastRun
}

// codingReceiptTaskMatchesGoal 判定启动回执链接的任务是否确实属于记录的目标。
// CodingSOP 摘要只在首个 DAG 节点开始后生成，重试或续跑时又会被清空，因此归属判定
// 必须以任务规格中稳定的 IsCodingSOP / CodingGoalID 为准；摘要存在时还必须与目标一致，
// 拒绝规格与摘要互相矛盾的关联。
func codingReceiptTaskMatchesGoal(view taskruntime.TaskView, goalID string) bool {
	goalID = strings.TrimSpace(goalID)
	if goalID == "" || !isCodingTaskView(view) {
		return false
	}
	if codingTaskGoalID(view) != goalID {
		return false
	}
	if view.CodingSOP != nil {
		if summaryGoal := strings.TrimSpace(view.CodingSOP.GoalID); summaryGoal != "" && summaryGoal != goalID {
			return false
		}
	}
	return true
}

func (s *Service) replayCompletedGoalStart(
	ctx context.Context,
	st *goalbook.Store,
	req *preparedGoalStart,
	rec goalStartReceipt,
) (uiprotocol.GoalsStartOut, *uiprotocol.Problem) {
	var out uiprotocol.GoalsStartOut
	if rec.WorkspaceID != "" && rec.WorkspaceID != req.workspaceID {
		return out, problem(uiprotocol.CodeConflict, "已记录的任务回执所属工作空间与当前后台不一致，拒绝重放。", false)
	}
	view, prob := s.tasks.loadTask(ctx, rec.TaskID)
	if prob != nil {
		return out, prob
	}
	if !codingReceiptTaskMatchesGoal(view, rec.GoalID) {
		return out, problem(uiprotocol.CodeConflict, "已记录的任务回执与目标归属不一致，拒绝重放。", false)
	}
	if prob := s.tasks.guardRegistration(rec.TaskID); prob != nil {
		return out, prob
	}
	ws := s.tasks.workspaceForRoot(view.SourceRoot)
	if ws == nil || ws.Ref != req.workspaceRef || !s.tasks.isBound(ws.Ref, req.verifierRef) {
		return out, problem(uiprotocol.CodeRegistrationChanged, "任务引用的档位、工程或验收登记已变化，不能按原配置重放。", false)
	}
	expectedDigest := strings.TrimSpace(rec.VerifierDigest)
	if expectedDigest == "" && rec.Review != nil {
		expectedDigest = strings.TrimSpace(rec.Review.Plan.VerifierDigest)
	}
	if rec.VerifierDigest != "" && req.verification.Digest != "" && rec.VerifierDigest != req.verification.Digest {
		return out, problem(uiprotocol.CodeConflict, "已记录的任务回执绑定了不同的验收断言，拒绝复用旧回执。", false)
	}
	if req.verification.Digest != "" && expectedDigest != "" && req.verification.Digest != expectedDigest {
		return out, problem(uiprotocol.CodeConflict, "已记录的任务回执绑定了不同的验收断言，拒绝复用旧回执。", false)
	}
	if run := activeOrLastRun(view); run != nil {
		ver := s.tasks.verifiers[req.verifierRef]
		if ver == nil {
			return out, problem(uiprotocol.CodeRegistrationChanged, "任务引用的档位、工程或验收登记已变化，不能按原配置重放。", false)
		}
		// 工作区归属核对使用稳定的原登记摘要：目标断言运行的 VerifierDigest 是绑定摘要，
		// 不能再拿它与登记摘要直接比较，否则会把合法的目标断言运行误判为登记变化。
		registered := verifierRegisteredDigest(ver.Profile)
		runRegistered := strings.TrimSpace(run.RegisteredVerifierDigest)
		if runRegistered == "" {
			runRegistered = strings.TrimSpace(run.VerifierDigest)
		}
		if registered != "" && runRegistered != "" && registered != runRegistered {
			return out, problem(uiprotocol.CodeRegistrationChanged, "任务引用的档位、工程或验收登记已变化，不能按原配置重放。", false)
		}
		// 已有任务的验收绑定只能来自可信回执记录，不能把空的本次请求摘要当成授权证据。
		if expectedDigest == "" && len(req.assertions) > 0 {
			return out, problem(uiprotocol.CodeConflict, "原任务回执缺少可核对的验收绑定摘要，拒绝复用。", false)
		}
		if expectedDigest != "" {
			if actual := strings.TrimSpace(run.VerifierDigest); actual != expectedDigest {
				return out, problem(uiprotocol.CodeConflict, "任务实际验收摘要与原回执记录的批准绑定不一致，拒绝复用旧回执。", false)
			}
		}
	}
	s.syncCodingTaskToBoard(view)
	g, err := st.GetGoal(rec.GoalID)
	if err != nil {
		return out, boardProblem(err)
	}
	detail := s.enrichTaskDetail(ctx, view, false)
	return s.buildGoalsStartOut(rec, g, detail, true), nil
}

func (s *Service) buildGoalsStartOut(rec goalStartReceipt, g goalbook.Goal, detail uiprotocol.TaskDetailOut, replayed bool) uiprotocol.GoalsStartOut {
	detailCopy := detail
	wsIdentity := s.workspaceIdentity()
	return uiprotocol.GoalsStartOut{
		CommandID:        rec.CommandID,
		Replayed:         replayed,
		Workspace:        &wsIdentity,
		ConfigRevision:   wsIdentity.ConfigRevision,
		TopicID:          g.TopicID,
		TopicCreated:     rec.TopicCreated,
		GoalID:           g.ID,
		GoalRevision:     g.Revision,
		GoalSpecRevision: g.SpecRevision,
		GoalCreated:      rec.GoalCreated,
		SuiteID:          rec.SuiteID,
		SuiteRevision:    rec.SuiteRevision,
		TaskID:           detailCopy.TaskID,
		Task:             &detailCopy,
	}
}

func cleanGoalStartStrings(items []string) []string {
	var out []string
	for _, item := range items {
		if trimmed := strings.TrimSpace(item); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

// goalCheckAssertionsFromProtocol 将协议 DTO 断言显式深拷贝为声明式验收断言。
// 两个字段集与 JSON 标签完全同形，转换只做逐字段复制并克隆 JSONPath 与 Value，不改变用户数据。
func goalCheckAssertionsFromProtocol(in []uiprotocol.ChatGoalAssertion) []goalcheck.Assertion {
	if len(in) == 0 {
		return nil
	}
	out := make([]goalcheck.Assertion, len(in))
	for i, a := range in {
		out[i] = goalcheck.Assertion{
			Kind:     a.Kind,
			Name:     a.Name,
			Path:     a.Path,
			Text:     a.Text,
			JSONPath: slices.Clone(a.JSONPath),
			Value:    slices.Clone(a.Value),
		}
	}
	return out
}

// normalizeGoalStartAssertions 深拷贝并严格校验用户确认的目标断言，再规范化为绑定与指纹共用的副本。
// 这里不接受宿主路径、脚本、argv、运行标记或摘要；任何非法数据都在创建目标或写回执前拒绝。
func normalizeGoalStartAssertions(raw []goalcheck.Assertion) ([]goalcheck.Assertion, *uiprotocol.Problem) {
	cloned := runmodel.CloneGoalAssertions(raw)
	if err := goalcheck.ValidateAssertions(cloned); err != nil {
		return nil, problem(uiprotocol.CodeInvalidArgument, "目标断言不合法："+err.Error(), false)
	}
	canonical, err := goalcheck.CanonicalAssertions(cloned)
	if err != nil {
		return nil, problem(uiprotocol.CodeInvalidArgument, "目标断言不合法："+err.Error(), false)
	}
	return canonical, nil
}

// goalAssertionProblem 把绑定失败映射为不泄露宿主路径的公开错误。
func goalAssertionProblem(err error) *uiprotocol.Problem {
	switch {
	case errors.Is(err, verification.ErrTampered):
		return problem(uiprotocol.CodeRegistrationChanged, "验收档位登记与固定验收资料不一致，未创建目标也未启动执行，请刷新后重新确认。", false)
	case errors.Is(err, runmodel.ErrTreeBudgetExceeded):
		return problem(uiprotocol.CodeBudgetExceeded, "验收树超出单棵树预算，未创建目标也未启动执行，请检查预算配置。", false)
	case errors.Is(err, verification.ErrInvalid):
		return problem(uiprotocol.CodeInvalidArgument, "目标断言与验收档位不匹配，未创建目标也未启动执行。", false)
	default:
		return problem(uiprotocol.CodeInternal, "绑定目标验收断言失败，未创建目标也未启动执行。", false)
	}
}

func hashGoalStartFingerprint(fp goalStartFingerprint) (string, error) {
	raw, err := json.Marshal(fp)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

func (s *Service) goalStartReceiptDir() string {
	return filepath.Join(s.boardStateBaseDir(), s.boardWorkspaceID())
}

// loadGoalStartReceipt 只读查询已持久化的启动回执；文件或目录尚不存在时不产生任何磁盘写入。
func (s *Service) loadGoalStartReceipt(cmdID string) (goalStartReceipt, bool, *uiprotocol.Problem) {
	dir := s.goalStartReceiptDir()
	unlock := goalStartReceiptLocks.lock(dir)
	defer unlock()

	statePath := filepath.Join(dir, goalStartReceiptFileName)
	fi, err := os.Lstat(statePath)
	if errors.Is(err, fs.ErrNotExist) {
		return goalStartReceipt{}, false, nil
	}
	if err != nil {
		return goalStartReceipt{}, false, problem(uiprotocol.CodeInternal, "读取目标启动回执失败。", false)
	}
	if fi.Mode()&fs.ModeSymlink != 0 || !fi.Mode().IsRegular() || fi.Size() > goalStartReceiptMaxBytes {
		return goalStartReceipt{}, false, problem(uiprotocol.CodeInternal, "本地目标启动回执文件异常或已损坏。", false)
	}

	lockPath := filepath.Join(dir, goalStartReceiptLockName)
	if fiLock, lockStatErr := os.Lstat(lockPath); lockStatErr == nil && fiLock.Mode()&fs.ModeSymlink != 0 {
		return goalStartReceipt{}, false, problem(uiprotocol.CodeInternal, "本地目标启动回执锁文件异常。", false)
	}
	lf, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return goalStartReceipt{}, false, problem(uiprotocol.CodeInternal, "打开目标启动回执锁失败。", false)
	}
	defer func() { _ = lf.Close() }()
	if err := filelock.LockShared(lf); err != nil {
		return goalStartReceipt{}, false, problem(uiprotocol.CodeInternal, "锁定目标启动回执失败。", false)
	}
	defer func() { _ = filelock.Unlock(lf) }()

	data, err := readGoalStartReceiptFile(statePath)
	if err != nil {
		return goalStartReceipt{}, false, problem(uiprotocol.CodeInternal, "本地目标启动回执文件已损坏或版本不兼容。", false)
	}
	rec, ok := data.Receipts[cmdID]
	return rec, ok, nil
}

// updateGoalStartReceipt 是启动回执唯一的文件独占更新入口：先读持久当前，再由回调做 CAS 判断并原子替换。
func (s *Service) updateGoalStartReceipt(apply func(data *goalStartReceiptFile) *uiprotocol.Problem) *uiprotocol.Problem {
	dir := s.goalStartReceiptDir()
	unlock := goalStartReceiptLocks.lock(dir)
	defer unlock()

	if err := os.MkdirAll(dir, 0o700); err != nil {
		return problem(uiprotocol.CodeInternal, "初始化目标启动回执目录失败。", false)
	}
	_ = os.Chmod(dir, 0o700)

	lockPath := filepath.Join(dir, goalStartReceiptLockName)
	if fi, err := os.Lstat(lockPath); err == nil && fi.Mode()&fs.ModeSymlink != 0 {
		return problem(uiprotocol.CodeInternal, "本地目标启动回执锁文件异常。", false)
	}
	lf, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return problem(uiprotocol.CodeInternal, "打开目标启动回执锁失败。", false)
	}
	defer func() { _ = lf.Close() }()
	if err := filelock.LockExclusive(lf); err != nil {
		return problem(uiprotocol.CodeInternal, "锁定目标启动回执失败。", false)
	}
	defer func() { _ = filelock.Unlock(lf) }()

	statePath := filepath.Join(dir, goalStartReceiptFileName)
	data, err := readGoalStartReceiptFile(statePath)
	if err != nil {
		return problem(uiprotocol.CodeInternal, "本地目标启动回执文件已损坏或版本不兼容。", false)
	}
	if data.Receipts == nil {
		data.Receipts = map[string]goalStartReceipt{}
	}
	if prob := apply(&data); prob != nil {
		return prob
	}
	data.SchemaVersion = goalStartReceiptSchemaVersion
	if err := writeGoalStartReceiptFile(dir, statePath, data); err != nil {
		return problem(uiprotocol.CodeInternal, "写入目标启动回执失败。", false)
	}
	return nil
}

func sameGoalStartReceiptIdentity(existing, incoming goalStartReceipt) bool {
	if existing.CommandID != incoming.CommandID || existing.RequestHash != incoming.RequestHash ||
		existing.WorkspaceID == "" || existing.WorkspaceID != incoming.WorkspaceID ||
		existing.SuiteID == "" || existing.SuiteID != incoming.SuiteID ||
		existing.SuiteRevision != incoming.SuiteRevision {
		return false
	}
	if existing.GoalID != "" && existing.GoalID != incoming.GoalID {
		return false
	}
	if existing.TopicID != "" && incoming.TopicID != "" && existing.TopicID != incoming.TopicID {
		return false
	}
	return true
}

func (s *Service) saveGoalStartReceipt(rec goalStartReceipt) *uiprotocol.Problem {
	return s.updateGoalStartReceipt(func(data *goalStartReceiptFile) *uiprotocol.Problem {
		if existing, ok := data.Receipts[rec.CommandID]; ok {
			if !sameGoalStartReceiptIdentity(existing, rec) {
				return problem(uiprotocol.CodeConflict, "同一 command_id 的启动回执参数不一致，拒绝覆盖。", false)
			}
			if existing.Completed || existing.PresalesDispatch != nil {
				return problem(uiprotocol.CodeConflict, "启动回执已有完成或售前派发证据，普通保存不得覆盖。", false)
			}
			if rec.PresalesDispatch != nil {
				return problem(uiprotocol.CodeConflict, "普通保存不得写入售前派发证据。", false)
			}
			// 初次未派发标志只能由新回执预检置位，旧回执不得经重写变为可派发。
			rec.InitialUndispatched = existing.InitialUndispatched
		}
		data.Receipts[rec.CommandID] = rec
		return nil
	})
}

// claimGoalStartPresalesDispatch 在唯一回执 CAS 内按原命令、请求 hash、工作空间、套件与既有目标核对，
// 仅对未派发的新回执写入证据；成功后调用方才可向模型出站。
func (s *Service) claimGoalStartPresalesDispatch(ev goalStartPresalesDispatch) (goalStartReceipt, *uiprotocol.Problem) {
	var claimed goalStartReceipt
	prob := s.updateGoalStartReceipt(func(data *goalStartReceiptFile) *uiprotocol.Problem {
		rec, ok := data.Receipts[ev.CommandID]
		if !ok {
			return problem(uiprotocol.CodeConflict, "未找到当前启动回执，拒绝向售前模型派发。", false)
		}
		if ev.CommandID == "" || ev.RequestHash == "" || rec.CommandID != ev.CommandID ||
			rec.RequestHash != ev.RequestHash || rec.WorkspaceID == "" || rec.WorkspaceID != ev.WorkspaceID ||
			rec.GoalID == "" || rec.GoalID != ev.GoalID || rec.SuiteID != ev.SuiteID ||
			rec.SuiteRevision != ev.SuiteRevision || ev.Subject == "" || ev.Subject != s.presalesSubject() ||
			ev.OwnerInstanceID == "" || ev.Store == "" || ev.Team == "" ||
			ev.SourceRevision == "" || ev.SourceDigest == "" {
			return problem(uiprotocol.CodeConflict, "当前启动回执与本次售前请求、目标或套件不一致，拒绝派发。", false)
		}
		if rec.Completed || rec.PresalesDispatch != nil {
			return problem(uiprotocol.CodeConflict, "同一 command_id 已有售前模型派发或完成记录，拒绝重复执行。", false)
		}
		if !rec.InitialUndispatched {
			return problem(uiprotocol.CodeConflict, "旧版未完成启动回执无法确认是否已派发，已按不确定处理，请使用新的 command_id。", false)
		}
		ev.Phase = goalStartPresalesPhaseClaimed
		copyEv := ev
		rec.PresalesDispatch = &copyEv
		data.Receipts[rec.CommandID] = rec
		claimed = rec
		return nil
	})
	if prob != nil {
		return goalStartReceipt{}, prob
	}
	return claimed, nil
}

// updateGoalStartPresalesDispatch 在唯一回执 CAS 内收口派发状态；只允许同一 owner 更新，已终态不回退。
func (s *Service) updateGoalStartPresalesDispatch(cmdID, ownerInstanceID, requestHash, phase, resultID string) *uiprotocol.Problem {
	return s.updateGoalStartReceipt(func(data *goalStartReceiptFile) *uiprotocol.Problem {
		rec, ok := data.Receipts[cmdID]
		if !ok || rec.PresalesDispatch == nil {
			return nil
		}
		ev := rec.PresalesDispatch
		if ev.OwnerInstanceID != ownerInstanceID || ev.RequestHash != requestHash {
			return problem(uiprotocol.CodeConflict, "售前派发证据属于其他后台实例或请求，拒绝跨 owner 更新。", false)
		}
		if ev.Phase == goalStartPresalesPhaseCompleted || rec.Completed {
			return nil
		}
		ev.Phase = phase
		if phase == goalStartPresalesPhaseCompleted && strings.TrimSpace(resultID) != "" {
			ev.ResultID = strings.TrimSpace(resultID)
		}
		data.Receipts[cmdID] = rec
		return nil
	})
}

// completeGoalStartPresalesReceipt 将 ResultID、Completed 与派发完成写成同一回执 CAS，普通写无法替代。
func (s *Service) completeGoalStartPresalesReceipt(rec goalStartReceipt) *uiprotocol.Problem {
	return s.updateGoalStartReceipt(func(data *goalStartReceiptFile) *uiprotocol.Problem {
		existing, ok := data.Receipts[rec.CommandID]
		if !ok || !sameGoalStartReceiptIdentity(existing, rec) {
			return problem(uiprotocol.CodeConflict, "完成回执与持久启动回执不一致，拒绝覆盖。", false)
		}
		if existing.Completed {
			return problem(uiprotocol.CodeConflict, "同一 command_id 已有完成记录，拒绝重复完成。", false)
		}
		if rec.PresalesDispatch == nil {
			rec.PresalesDispatch = existing.PresalesDispatch
		} else if existing.PresalesDispatch == nil || rec.PresalesDispatch.OwnerInstanceID != existing.PresalesDispatch.OwnerInstanceID ||
			rec.PresalesDispatch.RequestHash != existing.PresalesDispatch.RequestHash {
			return problem(uiprotocol.CodeConflict, "完成回执的派发证据与持久记录不一致，拒绝覆盖。", false)
		}
		if rec.PresalesDispatch != nil {
			rec.PresalesDispatch.Phase = goalStartPresalesPhaseCompleted
			rec.PresalesDispatch.ResultID = strings.TrimSpace(rec.ResultID)
		}
		rec.InitialUndispatched = existing.InitialUndispatched
		rec.Completed = true
		data.Receipts[rec.CommandID] = rec
		return nil
	})
}

func readGoalStartReceiptFile(statePath string) (goalStartReceiptFile, error) {
	fi, err := os.Lstat(statePath)
	if errors.Is(err, fs.ErrNotExist) {
		return goalStartReceiptFile{
			SchemaVersion: goalStartReceiptSchemaVersion,
			Receipts:      map[string]goalStartReceipt{},
		}, nil
	}
	if err != nil {
		return goalStartReceiptFile{}, err
	}
	if fi.Mode()&fs.ModeSymlink != 0 || !fi.Mode().IsRegular() || fi.Size() > goalStartReceiptMaxBytes {
		return goalStartReceiptFile{}, errors.New("invalid receipt file")
	}
	f, err := os.Open(statePath)
	if err != nil {
		return goalStartReceiptFile{}, err
	}
	defer func() { _ = f.Close() }()

	var out goalStartReceiptFile
	dec := json.NewDecoder(io.LimitReader(f, goalStartReceiptMaxBytes+1))
	if err := dec.Decode(&out); err != nil || dec.More() || out.SchemaVersion != goalStartReceiptSchemaVersion || out.Receipts == nil {
		return goalStartReceiptFile{}, fmt.Errorf("corrupt goal start receipts")
	}
	return out, nil
}

func writeGoalStartReceiptFile(dir, statePath string, data goalStartReceiptFile) error {
	raw, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return err
	}
	if len(raw) > goalStartReceiptMaxBytes {
		return errors.New("receipt file exceeds size limit")
	}
	if fi, err := os.Lstat(statePath); err == nil && fi.Mode()&fs.ModeSymlink != 0 {
		return errors.New("receipt path is symlink")
	}
	tmp, err := os.CreateTemp(dir, "goal-start-receipts-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	closed, cleanup := false, true
	defer func() {
		if !closed {
			_ = tmp.Close()
		}
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		return err
	}
	if _, err := tmp.Write(raw); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	closed = true
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, statePath); err != nil {
		return err
	}
	cleanup = false
	return filelock.SyncDir(dir)
}
