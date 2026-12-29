package backend

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"teda/internal/collab/ledger"
	"teda/internal/collab/meet"
	"teda/internal/collab/pool"
	"teda/internal/feedback"
	"teda/internal/goalbook"
	"teda/internal/taskruntime"
	"teda/internal/uiprotocol"
)

// 开工会处置结果，供后续周期治理区分明确未开、实际已开和条件待定；待定不得折算为未开。
const (
	collabMeetOutcomeNotConvened = "not_convened"
	collabMeetOutcomeConvened    = "convened"
	collabMeetOutcomePending     = "pending"
)

// errCollabMeetRulesReplaced 表示本绑定范围内已有议题的条款命中已不能由当前受信宿主规则再次给出：
// 宿主替换、停用或改写了规则。此时不沿旧议题继续写入，对外按修订不一致拒绝。
var errCollabMeetRulesReplaced = errors.New("collab meet: trusted host rules replaced since the topic was convened")

// errCollabMeetOpinionBinding 表示在提交意见前复核原任务或看板目标规格时，绑定已不再与议题一致。
var errCollabMeetOpinionBinding = errors.New("collab meet: task or goal binding changed before opinion commit")

// errCollabMeetOpinionCanceled 表示原任务所属的看板目标已取消：目标已取消就不再接受意见写入，
// 不靠议题或待办是否仍在账本中来推断。
var errCollabMeetOpinionCanceled = errors.New("collab meet: goal canceled before opinion commit")

// errCollabMeetSettingsChanged 表示在写事务内读回受信配置时，它已不等于读证时的授权与可用岗位设定：
// 开工会被停用，或启用、工作空间、工程、空间、主机、代次、到期时刻、允许的岗位定义、必需岗位已改动。
var errCollabMeetSettingsChanged = errors.New("collab meet: trusted settings changed since the opinion was read")

// collabMeetObservation 是受信 open 处理一次限定事件后留下的观察，按来源、事件与本次处理时间保存。
// source 沿用议题报告的投影，使用原任务号；invocation_id 与 linked_at 另记看板上该任务最新一条关联的
// 实际原承接标识与关联时刻，取不到时省略。processed_at 是后台的处理时刻，与关联时刻分开保存，互不代替。
// auth_generation 是处理时的现任授权代次，只供 show 按当前代次投影，旧代次的观察不读作现任结果。
// 重放同一命令只复用原回执与原时刻，不追加观察；没有回执的事件不推断处置结果。
type collabMeetObservation struct {
	Source              string     `json:"source"`
	SpaceID             string     `json:"space_id"`
	ProjectRef          string     `json:"project_ref"`
	GoalID              string     `json:"goal_id"`
	GoalRevision        string     `json:"goal_revision"`
	TaskID              string     `json:"task_id"`
	InvocationID        string     `json:"invocation_id,omitempty"`
	LinkedAt            *time.Time `json:"linked_at,omitempty"`
	Stage               string     `json:"stage"`
	Event               string     `json:"event"`
	CommandID           string     `json:"command_id"`
	AuthGeneration      uint64     `json:"auth_generation,omitempty"`
	ProcessedAt         time.Time  `json:"processed_at"`
	Outcome             string     `json:"outcome"`
	Decision            string     `json:"decision,omitempty"`
	Convened            bool       `json:"convened,omitempty"`
	PendingDependencies []string   `json:"pending_dependencies,omitempty"`
	TopicID             string     `json:"topic_id,omitempty"`
}

// collabMeetReceipt 是一次 open 的稳定回执。同一任务、命令号与报告输入再次打开时返回原结果与原处理时刻；
// Report 用于核对是否为同一输入，实际同号异参冲突仍交给 meet.Convene 判定。AuthGeneration 是处理时的现任授权代次，
// 旧代次的回执不得读作现任结果；invocation_id 与 linked_at 记原承接标识与关联时刻，与 processed_at 分开。
type collabMeetReceipt struct {
	SpaceID             string      `json:"space_id"`
	ProjectRef          string      `json:"project_ref"`
	GoalID              string      `json:"goal_id"`
	GoalRevision        string      `json:"goal_revision"`
	TaskID              string      `json:"task_id"`
	InvocationID        string      `json:"invocation_id,omitempty"`
	LinkedAt            *time.Time  `json:"linked_at,omitempty"`
	Stage               string      `json:"stage"`
	Event               string      `json:"event"`
	CommandID           string      `json:"command_id"`
	AuthGeneration      uint64      `json:"auth_generation,omitempty"`
	ProcessedAt         time.Time   `json:"processed_at"`
	Outcome             string      `json:"outcome"`
	Decision            string      `json:"decision"`
	Convened            bool        `json:"convened,omitempty"`
	PendingDependencies []string    `json:"pending_dependencies,omitempty"`
	TopicID             string      `json:"topic_id,omitempty"`
	Report              meet.Report `json:"report"`
}

// collabMeetSnapshot 是账本中本模块独占的 meet 键。嵌入 meet.State 使其与 meet 状态同层保存，
// 同时附带命令回执与周期治理观察；写回必须经 mergeCollabSnapshot 合并，不能覆盖其他模块字段。
type collabMeetSnapshot struct {
	meet.State
	Receipts     map[string]collabMeetReceipt `json:"receipts,omitempty"`
	Observations []collabMeetObservation      `json:"observations,omitempty"`
	ActionItems  map[string][]meet.ActionItem `json:"action_items,omitempty"`
}

func newCollabMeetSnapshot() collabMeetSnapshot {
	return collabMeetSnapshot{
		State: meet.State{
			Topics:      map[string]meet.Topic{},
			Commands:    map[string]string{},
			CurrentAuth: map[string]string{},
			RetiredAuth: map[string]bool{},
		},
		Receipts:    map[string]collabMeetReceipt{},
		ActionItems: map[string][]meet.ActionItem{},
	}
}

func (s *collabMeetSnapshot) normalize() {
	if s.Topics == nil {
		s.Topics = map[string]meet.Topic{}
	}
	if s.Commands == nil {
		s.Commands = map[string]string{}
	}
	if s.CurrentAuth == nil {
		s.CurrentAuth = map[string]string{}
	}
	if s.RetiredAuth == nil {
		s.RetiredAuth = map[string]bool{}
	}
	if s.Receipts == nil {
		s.Receipts = map[string]collabMeetReceipt{}
	}
	if s.ActionItems == nil {
		s.ActionItems = map[string][]meet.ActionItem{}
	}
}

// restoreCollabMeetSnapshot 读取账本中的 meet 字段；缺省或 null 视为尚无会议状态，不写入。
func restoreCollabMeetSnapshot(current json.RawMessage) (collabMeetSnapshot, error) {
	var fields struct {
		Meet json.RawMessage `json:"meet"`
	}
	if err := json.Unmarshal(current, &fields); err != nil {
		return newCollabMeetSnapshot(), err
	}
	snap := newCollabMeetSnapshot()
	if len(fields.Meet) > 0 && strings.TrimSpace(string(fields.Meet)) != "null" {
		if err := json.Unmarshal(fields.Meet, &snap); err != nil {
			return newCollabMeetSnapshot(), err
		}
	}
	snap.normalize()
	return snap, nil
}

func collabMeetKey(parts ...string) string {
	var b strings.Builder
	for _, part := range parts {
		b.WriteString(strconv.Itoa(len(part)))
		b.WriteByte(':')
		b.WriteString(part)
	}
	return b.String()
}

func collabMeetReceiptKey(binding meet.Binding, commandID string) string {
	return collabMeetKey("open", binding.Space, binding.Project, binding.Goal, binding.GoalRevision, binding.Task, commandID)
}

// collabMeet 是 ui.collab.meet 的处理入口，只对本机原生命令开放。请求只能给出各自动作的受限数据项；
// open 在同一空间账本的写事务内核对授权、回放配置、召开或复用议题并保存，show 只读投影当前绑定下的议题，
// resolicit 在写事务内只读核对现任授权与账本现任岗位，为岗位换版的议题开启新的征询轮次。
func (s *Service) collabMeet(ctx context.Context, args uiprotocol.CollabMeetArgs) (out uiprotocol.CollabMeetOut, prob *uiprotocol.Problem) {
	if clientChannelOf(ctx) != "native" {
		return out, problem(uiprotocol.CodeAccessDenied, "协作开工会只对本机原生命令开放。", false)
	}
	switch args.Action {
	case uiprotocol.CollabMeetOpen:
		if strings.TrimSpace(args.TaskID) == "" || !taskCommandPattern.MatchString(args.CommandID) ||
			(args.Event != uiprotocol.CollabMeetEventStart && args.Event != uiprotocol.CollabMeetEventRoutine) ||
			args.TopicID != "" || args.EvidenceRequestID != "" || args.Receipt != "" || args.Round != 0 ||
			args.Resolution != "" || len(args.Assignments) > 0 || len(args.Samples) > 0 || args.ReviewOwner != "" {
			return out, problem(uiprotocol.CodeInvalidArgument, "open 需要合法的 task_id、command_id 与 event（start 或 routine），不接受其他数据项。", false)
		}
	case uiprotocol.CollabMeetShow:
		if strings.TrimSpace(args.TaskID) == "" || args.CommandID != "" || args.Event != "" ||
			args.TopicID != "" || args.EvidenceRequestID != "" || args.Receipt != "" || args.Round != 0 ||
			args.Resolution != "" || len(args.Assignments) > 0 || len(args.Samples) > 0 || args.ReviewOwner != "" {
			return out, problem(uiprotocol.CodeInvalidArgument, "show 只接受 task_id，不接受 command_id、event 或其他数据项。", false)
		}
	case uiprotocol.CollabMeetOpinion:
		if strings.TrimSpace(args.TaskID) == "" || !collabMeetArgToken(args.TopicID) || !collabMeetArgToken(args.EvidenceRequestID) ||
			!collabMeetArgToken(args.Receipt) || args.CommandID != "" || args.Event != "" || args.Round != 0 ||
			args.Resolution != "" || len(args.Assignments) > 0 || len(args.Samples) > 0 || args.ReviewOwner != "" {
			return out, problem(uiprotocol.CodeInvalidArgument,
				"opinion 需要合法的 task_id、topic_id、evidence_request_id 与 receipt，不接受 command_id、event 或结案数据项。", false)
		}
	case uiprotocol.CollabMeetResolve:
		if prob := collabMeetResolveArgsProblem(args); prob != nil {
			return out, prob
		}
	case uiprotocol.CollabMeetResolicit:
		if prob := collabMeetResolicitArgsProblem(args); prob != nil {
			return out, prob
		}
	default:
		return out, problem(uiprotocol.CodeInvalidArgument, "action 必须是 open、show、opinion、resolve 或 resolicit。", false)
	}

	switch args.Action {
	case uiprotocol.CollabMeetShow:
		return s.collabMeetShow(ctx, args.TaskID)
	case uiprotocol.CollabMeetOpinion:
		return s.collabMeetOpinion(ctx, args)
	case uiprotocol.CollabMeetResolve:
		return s.collabMeetResolve(ctx, args)
	case uiprotocol.CollabMeetResolicit:
		return s.collabMeetResolicit(ctx, args)
	default:
		return s.collabMeetOpen(ctx, args.TaskID, args.CommandID, args.Event)
	}
}

// collabMeetTask 是一次请求在当前数据上的真实绑定：原任务的当前视图、看板上它所属的目标，以及目标对它最新的一条关联。
type collabMeetTask struct {
	view taskruntime.TaskView
	goal goalbook.Goal
	link goalbook.TaskLink
}

// collabMeetBind 取请求任务的真实视图，并要求它的当前关联全部成立：任务此刻所属的登记工程就是协作配置登记的工程；
// 看板上有它所属且未删除的目标；目标对它的最新关联仍与目标的当前规格修订一致。任一不成立即拒绝，不按请求推断。
func (s *Service) collabMeetBind(ctx context.Context, projectRef, taskID string) (collabMeetTask, *uiprotocol.Problem) {
	var bound collabMeetTask
	if prob := s.tasks.require(); prob != nil {
		return bound, prob
	}
	view, prob := s.tasks.loadTask(ctx, taskID)
	if prob != nil {
		return bound, prob
	}
	if project := s.tasks.workspaceForRoot(view.SourceRoot); project == nil || project.Ref != projectRef {
		return bound, problem(uiprotocol.CodeAccessDenied, "任务不属于协作配置登记的工程，已拒绝。", false)
	}
	board, prob := s.openBoardStore()
	if prob != nil {
		return bound, prob
	}
	goal, err := board.GetGoal(taskCanonicalGoalID(view))
	if err != nil {
		return bound, problem(uiprotocol.CodeAccessDenied, "原任务在看板上没有可绑定的目标，已拒绝。", false)
	}
	link, linked := collabMeetTaskLink(goal, view.ID)
	if goal.DeletedAt != nil || !linked {
		return bound, problem(uiprotocol.CodeAccessDenied, "原任务与看板目标未建立有效关联，已拒绝。", false)
	}
	// 关联记下的规格修订非零时必须就是目标的当前规格修订，否则这条关联属于旧规格，不是当前关联。
	if link.SpecRevision != 0 && link.SpecRevision != goal.SpecRevision {
		return bound, problem(uiprotocol.CodeRevisionMismatch, "原任务关联看板目标时的规格修订与目标当前规格修订不一致，关联已过期，已拒绝。", false)
	}
	return collabMeetTask{view: view, goal: goal, link: link}, nil
}

// collabMeetTaskLink 取目标对指定任务最新的一条关联：关联按任务与承接号各记一条，新旧沿用 goalbook.LatestTaskLink 的规则，
// 目标修订优先，其次关联时刻，最后写入顺序。没有关联时返回 false。
func collabMeetTaskLink(goal goalbook.Goal, taskID string) (goalbook.TaskLink, bool) {
	var best goalbook.TaskLink
	found := false
	for _, link := range goal.TaskLinks {
		if link.TaskID != taskID {
			continue
		}
		if !found || collabMeetLinkNewer(link, best) {
			best, found = link, true
		}
	}
	return best, found
}

func collabMeetLinkNewer(a, b goalbook.TaskLink) bool {
	if a.GoalRevision != b.GoalRevision {
		return a.GoalRevision > b.GoalRevision
	}
	if !a.LinkedAt.Equal(b.LinkedAt) {
		return a.LinkedAt.After(b.LinkedAt)
	}
	return true
}

// collabMeetOpen 在空间账本的同一写事务内回放受信配置与岗位池授权、调用 meet.Convene 并保存 merge 后的快照。
// 事务外的检查与 ui.collab.get 相同；授权、到期与岗位的最终核对在取得写锁之后按此刻的时钟再做一次。
// 分配原任务前目标已删除、已取消或规格修订已变时在事务外拒绝；事务内只处理首次命令，不沿旧投影写入：
// 旧代次的同号回执按过期授权拒绝，本范围内已有议题的条款命中已不能由当前受信规则再次给出时按修订不一致拒绝。
func (s *Service) collabMeetOpen(ctx context.Context, taskID, commandID, event string) (out uiprotocol.CollabMeetOut, prob *uiprotocol.Problem) {
	now := time.Now()
	cfg, err := loadCollabConfig(s.cfg.CollabConfigPath)
	if err == nil {
		err = validateCollabConfig(cfg, now)
	}
	if err != nil {
		return out, collabProblem(ctx, err)
	}
	if cfg.Meeting == nil || !cfg.Meeting.Enabled {
		return out, problem(uiprotocol.CodeCapabilityUnavailable, "当前后台未启用协作开工会：collab.json 缺少 meeting 或未显式启用。", false)
	}
	out = uiprotocol.CollabMeetOut{
		WorkspaceID: s.WorkspaceID(),
		SpaceID:     cfg.SpaceID,
		ProjectRef:  cfg.ProjectRef,
		Authorization: uiprotocol.CollabAuthorizationOut{
			Generation: cfg.Generation,
			ExpiresAt:  stamp(cfg.ExpiresAt),
			Status:     uiprotocol.CollabAuthorizationActive,
		},
		Action:    uiprotocol.CollabMeetOpen,
		Event:     event,
		CommandID: commandID,
	}
	if s.tasks == nil {
		return out, problem(uiprotocol.CodeCapabilityUnavailable, "当前后台没有任务服务，无法核对协作配置登记的工程，已拒绝。", false)
	}
	project := s.collabProject(cfg.ProjectRef)
	if cfg.WorkspaceID != out.WorkspaceID || project == nil {
		message := fmt.Sprintf("协作配置的 workspace_id（当前后台为 %s）或登记工程与当前后台不一致，已拒绝。", out.WorkspaceID)
		return out, problem(uiprotocol.CodeAccessDenied, message, false)
	}
	if !cfg.ExpiresAt.After(now) {
		return out, collabProblem(ctx, pool.ErrAuthorizationExpired)
	}
	bound, bindProb := s.collabMeetBind(ctx, project.Ref, taskID)
	if bindProb != nil {
		return out, bindProb
	}
	// 分配原任务前的目标取消须直接拒绝新写：不靠关联或议题是否仍在一侧来推断，目标已取消就不再处置。
	if bound.goal.Status == goalbook.GoalCanceled {
		return out, problem(uiprotocol.CodeInvalidState, "原任务所属的看板目标已取消，不再接受新的开工会处置，已拒绝。", false)
	}
	theme, ok := collabMeetTheme(bound.goal, string(bound.view.Stage), event, project.Ref)
	if !ok {
		return out, problem(uiprotocol.CodeInvalidState, "原任务目标缺少可用的目标内容，无法开工会。", false)
	}
	what := strings.TrimSpace(bound.goal.Objective)
	if what == "" {
		what = strings.TrimSpace(bound.goal.Title)
	}
	question := strings.TrimSpace(bound.goal.Title)
	if question == "" {
		question = what
	}
	report := meet.Report{
		CommandNo: commandID,
		Source:    bound.view.ID,
		Stage:     string(bound.view.Stage),
		Object:    bound.goal.ID,
		Question:  question,
		EventKind: event,
		Event:     event,
		Theme:     theme,
	}
	binding := meet.Binding{
		Space:          cfg.SpaceID,
		Project:        project.Ref,
		Goal:           bound.goal.ID,
		GoalRevision:   strconv.FormatUint(bound.goal.SpecRevision, 10),
		Task:           bound.view.ID,
		AuthGeneration: strconv.FormatUint(cfg.Generation, 10),
	}
	rules := collabMeetRules(cfg, bound.goal)
	out.TaskID, out.GoalID, out.Stage = bound.view.ID, bound.goal.ID, string(bound.view.Stage)
	out.GoalRevision = binding.GoalRevision
	store, err := s.openCollabMeetLedger(cfg)
	if err != nil {
		return out, collabMeetProblem(ctx, err)
	}
	defer store.Close()

	updateErr := store.Update(ctx, func(current json.RawMessage) (json.RawMessage, error) {
		// 取得写锁之后才核权：等待期间配置可能已到期，授权与岗位一律按此刻的时钟判断，处理时刻也取此刻。
		at := time.Now()
		state, err := restoreCollabPool(current)
		if err != nil {
			return nil, err
		}
		creds, err := applyCollabConfig(state, cfg, project.Ref, at)
		if err != nil {
			return nil, err
		}
		if err := collabMeetCheckAuth(state, creds, at); err != nil {
			return nil, err
		}
		views, err := state.ListRoles(creds, at)
		if err != nil {
			return nil, err
		}
		if err := rejectNarrowedCollabRoles(views, cfg.Roles); err != nil {
			return nil, err
		}
		snap, err := restoreCollabMeetSnapshot(current)
		if err != nil {
			return nil, err
		}
		positions, instances := collabMeetRoster(views, cfg)
		convene := func() (meet.ConveneResult, error) {
			return meet.Convene(&snap.State, meet.ConveneInput{
				Binding: binding,
				Auth:    meet.Authorization{Allowed: true, Generation: binding.AuthGeneration},
				Rules:   rules, Positions: positions, Instances: instances, Report: report,
				HostAgrees: cfg.Meeting.HostAgrees, BudgetOK: cfg.Meeting.BudgetOK,
			})
		}
		// 回执键含现任代次，旧代次的同号回执另有键，按现任键查不到：先跨代次查同一命令。
		// 已有旧代次的任何结果（未开、待条件或已开）都按过期授权拒绝，不当首次处理重做，也不追加观测。
		if collabMeetStaleReceipt(snap.Receipts, binding, commandID) {
			return nil, meet.ErrStale
		}
		key := collabMeetReceiptKey(binding, commandID)
		receipt, replay := snap.Receipts[key], false
		if prev, found := snap.Receipts[key]; found {
			if prev.AuthGeneration != cfg.Generation {
				// 旧代次回执不是现任结果：不读取，也不借它改写议题绑定，按过期授权拒绝。
				return nil, meet.ErrStale
			}
			if !collabMeetReceiptMatches(prev, binding, report) {
				// 同号异参交给 meet.Convene 判定；若未被拒绝也不能覆盖原回执。
				if _, conveneErr := convene(); conveneErr != nil {
					return nil, conveneErr
				}
				return nil, meet.ErrConflict
			}
			// 相同命令同实际输入（含未开与待条件）返回原回执，不追加观测。
			receipt, replay = prev, true
		} else {
			// 首次处理是新写：本范围内已有议题的条款命中若已不能由当前受信规则给出，不沿旧议题继续写入。
			if err := collabMeetCheckRules(&snap, binding, rules); err != nil {
				return nil, err
			}
			res, conveneErr := convene()
			if conveneErr != nil {
				return nil, conveneErr
			}
			// 首次处理才留回执与观测：处理时刻取此刻，原承接标识与关联时刻取自看板关联。
			receipt = collabMeetReceiptFromResult(res, binding, cfg.Generation, bound.link, report, at)
			snap.Receipts[key] = receipt
			snap.Observations = append(snap.Observations, collabMeetObservationFromReceipt(receipt))
		}
		result, err := collabMeetResultOut(receipt, &snap, out, binding, replay)
		if err != nil {
			return nil, err
		}
		raw, err := json.Marshal(snap)
		if err != nil {
			return nil, err
		}
		next, err := mergeCollabSnapshot(current, "meet", raw)
		if err != nil {
			return nil, err
		}
		// 配置回放可能初始化或刷新本空间授权、岗位与实例；只在本事务内与 meet 一起合并，其他字段保持不变。
		rawPool, err := json.Marshal(state)
		if err != nil {
			return nil, err
		}
		out = result
		return mergeCollabSnapshot(next, "pool", rawPool)
	})
	if updateErr != nil {
		return out, collabMeetProblem(ctx, updateErr)
	}
	return out, nil
}

func (s *Service) openCollabMeetLedger(cfg collabConfig) (*ledger.Store, error) {
	dir := filepath.Join(filepath.Dir(s.cfg.CollabConfigPath), collabLedgerDirName, cfg.SpaceID)
	return ledger.Open(dir, cfg.SpaceID)
}

func collabMeetCheckAuth(state *pool.State, creds pool.Credentials, now time.Time) error {
	auth := collabLedgerAuth(state, creds)
	switch {
	case auth == nil:
		return pool.ErrUnauthorized
	case auth.Generation != creds.Generation:
		return pool.ErrStaleGeneration
	case auth.Revoked:
		return pool.ErrAuthorizationRevoked
	case !auth.ExpiresAt.After(now):
		return pool.ErrAuthorizationExpired
	}
	return nil
}

func collabMeetTheme(goal goalbook.Goal, stage, event, projectRef string) (meet.Theme, bool) {
	what := strings.TrimSpace(goal.Objective)
	if what == "" {
		what = strings.TrimSpace(goal.Title)
	}
	if what == "" {
		return meet.Theme{}, false
	}
	var checks []string
	for _, check := range goal.RequiredChecks {
		if label := strings.TrimSpace(check.Label); label != "" {
			checks = append(checks, label)
		}
	}
	return meet.Theme{
		WhatGoal:     what,
		WhatCriteria: collabMeetJoin(goal.Acceptance, "；"),
		When:         strings.TrimSpace(stage + " · " + event),
		Where:        strings.TrimSpace(projectRef),
		Verify:       collabMeetJoin(checks, "；"),
	}, true
}

func collabMeetJoin(items []string, sep string) string {
	cleaned := make([]string, 0, len(items))
	for _, item := range items {
		if value := strings.TrimSpace(item); value != "" {
			cleaned = append(cleaned, value)
		}
	}
	return strings.Join(cleaned, sep)
}

func collabMeetRules(cfg collabConfig, goal goalbook.Goal) []meet.Rule {
	if cfg.Meeting == nil {
		return nil
	}
	rules := make([]meet.Rule, 0, len(cfg.Meeting.GovernanceRules)+len(cfg.Meeting.BSPRules))
	rules = append(rules, cfg.Meeting.GovernanceRules...)
	if goal.Suite != nil {
		for _, bsp := range cfg.Meeting.BSPRules {
			if bsp.SuiteID == goal.Suite.SuiteID && bsp.SuiteRevision == goal.Suite.SuiteRevision {
				rules = append(rules, bsp.Rule)
			}
		}
	}
	return rules
}

// collabMeetRoster 把当前允许的岗位定义转换为会议席位：每个岗位取当前允许修订，Required 取自配置，不按实例造席。
func collabMeetRoster(views []pool.RoleView, cfg collabConfig) ([]meet.Position, []meet.Instance) {
	byRole := make(map[string]pool.RoleView, len(views))
	for _, view := range views {
		if view.RoleID == "" || view.Revision == 0 {
			continue
		}
		id := string(view.RoleID)
		if current, ok := byRole[id]; !ok || view.Revision > current.Revision {
			byRole[id] = view
		}
	}
	ids := make([]string, 0, len(byRole))
	for id := range byRole {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	required := make(map[string]bool)
	if cfg.Meeting != nil {
		for _, role := range cfg.Meeting.RequiredRoles {
			required[role] = true
		}
	}
	positions := make([]meet.Position, 0, len(ids))
	revisions := make(map[string]string, len(ids))
	for _, id := range ids {
		revision := strconv.FormatUint(byRole[id].Revision, 10)
		revisions[id] = revision
		positions = append(positions, meet.Position{ID: id, Revision: revision, Required: required[id]})
	}
	var instances []meet.Instance
	for _, inst := range cfg.Instances {
		for _, role := range inst.Roles {
			revision, ok := revisions[role.RoleID]
			if ok && revision == strconv.FormatUint(role.Revision, 10) {
				instances = append(instances, meet.Instance{ID: inst.InstanceID, PositionID: role.RoleID, PositionRevision: revision})
			}
		}
	}
	return positions, instances
}

func collabMeetReceiptMatches(receipt collabMeetReceipt, binding meet.Binding, report meet.Report) bool {
	return receipt.SpaceID == binding.Space && receipt.ProjectRef == binding.Project &&
		receipt.GoalID == binding.Goal && receipt.GoalRevision == binding.GoalRevision &&
		receipt.TaskID == binding.Task && receipt.CommandID == report.CommandNo &&
		receipt.Report == report
}

// collabMeetStaleReceipt 报告同一范围与命令号是否已有旧代次的回执。回执键含现任代次，旧代次的同号回执
// 另有键，按现任键查不到，所以这里跨代次查：查到即说明该命令已在旧代次处理过，旧代次不可回放。
func collabMeetStaleReceipt(receipts map[string]collabMeetReceipt, binding meet.Binding, commandID string) bool {
	for _, prev := range receipts {
		if prev.SpaceID == binding.Space && prev.ProjectRef == binding.Project && prev.GoalID == binding.Goal &&
			prev.GoalRevision == binding.GoalRevision && prev.TaskID == binding.Task && prev.CommandID == commandID &&
			strconv.FormatUint(prev.AuthGeneration, 10) != binding.AuthGeneration {
			return true
		}
	}
	return false
}

// collabMeetCheckRules 核对本绑定范围内（空间、工程、目标、规格修订与任务，不分授权代次）已有的议题
// 是否仍由当前的受信宿主规则解释：议题记下的每条条款命中，都必须仍能由当前适用规则对同一阶段与事件再次给出。
// 宿主替换、停用或改写规则后旧命中不再成立，meet.Convene 却会沿同一议题合并新报告，因此新写在此拒绝；
// resolicit 与 resolve 的新写同样经过这里。回放原回执或原记录不写新内容，不经过这里。
func collabMeetCheckRules(snap *collabMeetSnapshot, binding meet.Binding, rules []meet.Rule) error {
	for _, topic := range snap.Topics {
		b := topic.Binding
		if b.Space != binding.Space || b.Project != binding.Project || b.Goal != binding.Goal ||
			b.GoalRevision != binding.GoalRevision || b.Task != binding.Task {
			continue
		}
		for _, hit := range topic.RuleHits {
			if !slices.ContainsFunc(rules, func(rule meet.Rule) bool {
				return rule.Kind == hit.Kind && rule.Revision == hit.Revision && rule.Requirement == hit.Requirement &&
					rule.Enabled && rule.Stage == topic.Stage && rule.Event == topic.Event
			}) {
				return errCollabMeetRulesReplaced
			}
		}
	}
	return nil
}

func collabMeetOutcome(res meet.ConveneResult, topicID string) string {
	if res.Convened || topicID != "" {
		return collabMeetOutcomeConvened
	}
	if res.Decision == meet.DecisionNone {
		return collabMeetOutcomeNotConvened
	}
	return collabMeetOutcomePending
}

// collabMeetReceiptFromResult 由首次处理的结果生成回执：处理时刻取本次事务的时钟；
// 原承接标识与关联时刻取自看板对原任务的关联，有则记录，没有则省略，不以处理时刻代替。
func collabMeetReceiptFromResult(res meet.ConveneResult, binding meet.Binding, generation uint64, link goalbook.TaskLink,
	report meet.Report, processedAt time.Time) collabMeetReceipt {
	topicID := ""
	if res.Topic.ID != "" {
		topicID = res.Topic.ID
	}
	var linkedAt *time.Time
	if !link.LinkedAt.IsZero() {
		linkedAt = &link.LinkedAt
	}
	return collabMeetReceipt{
		SpaceID:             binding.Space,
		ProjectRef:          binding.Project,
		GoalID:              binding.Goal,
		GoalRevision:        binding.GoalRevision,
		TaskID:              binding.Task,
		InvocationID:        link.InvocationID,
		LinkedAt:            linkedAt,
		Stage:               report.Stage,
		Event:               report.Event,
		CommandID:           report.CommandNo,
		AuthGeneration:      generation,
		ProcessedAt:         processedAt,
		Outcome:             collabMeetOutcome(res, topicID),
		Decision:            res.Decision,
		Convened:            res.Convened,
		PendingDependencies: slices.Clone(res.PendingDependencies),
		TopicID:             topicID,
		Report:              report,
	}
}

func collabMeetObservationFromReceipt(receipt collabMeetReceipt) collabMeetObservation {
	source := receipt.TaskID
	return collabMeetObservation{
		Source:              source,
		SpaceID:             receipt.SpaceID,
		ProjectRef:          receipt.ProjectRef,
		GoalID:              receipt.GoalID,
		GoalRevision:        receipt.GoalRevision,
		TaskID:              receipt.TaskID,
		InvocationID:        receipt.InvocationID,
		LinkedAt:            receipt.LinkedAt,
		Stage:               receipt.Stage,
		Event:               receipt.Event,
		CommandID:           receipt.CommandID,
		AuthGeneration:      receipt.AuthGeneration,
		ProcessedAt:         receipt.ProcessedAt,
		Outcome:             receipt.Outcome,
		Decision:            receipt.Decision,
		Convened:            receipt.Convened,
		PendingDependencies: slices.Clone(receipt.PendingDependencies),
		TopicID:             receipt.TopicID,
	}
}

// collabMeetObservationOut 把一条已记录的观察投影为 show 的输出：只转写已记录的字段，
// 原承接标识、关联时刻与待定条件取不到时省略，不以处置时刻或其他数据补齐。
func collabMeetObservationOut(obs collabMeetObservation) uiprotocol.CollabMeetObservationOut {
	return uiprotocol.CollabMeetObservationOut{
		CommandID:           obs.CommandID,
		Event:               obs.Event,
		Outcome:             obs.Outcome,
		Decision:            obs.Decision,
		InvocationID:        obs.InvocationID,
		TaskID:              obs.TaskID,
		ProcessedAt:         stamp(obs.ProcessedAt),
		LinkedAt:            stampPtr(obs.LinkedAt),
		PendingDependencies: slices.Clone(obs.PendingDependencies),
		TopicID:             obs.TopicID,
	}
}

// collabMeetResultOut 把回执投影为 open 的输出，不改写任何议题：回执指向的议题必须仍在快照中，
// 且它的绑定就是回执处理时的现任代次；议题缺失或已不在该代次时分别按 ErrNotFound 与 ErrStale 拒绝。
// replay 为 true 表示这次返回的是原回执，而不是重新处理的结果。
func collabMeetResultOut(receipt collabMeetReceipt, snap *collabMeetSnapshot, baseOut uiprotocol.CollabMeetOut, binding meet.Binding, replay bool) (uiprotocol.CollabMeetOut, error) {
	out := baseOut
	out.Decision = receipt.Decision
	out.Convened = receipt.Convened
	out.Outcome = receipt.Outcome
	out.Replay = replay
	out.PendingDependencies = slices.Clone(receipt.PendingDependencies)
	if receipt.TopicID == "" {
		return out, nil
	}
	topic, ok := snap.Topics[receipt.TopicID]
	if !ok {
		return out, meet.ErrNotFound
	}
	if topic.Binding.AuthGeneration != binding.AuthGeneration {
		return out, meet.ErrStale
	}
	projected := collabMeetTopicOut(topic, collabMeetTopicActions(snap, topic))
	out.Topic = &projected
	return out, nil
}

// collabMeetShow 全程只读：读取前后各经 collabReadBinding 核对同一宿主绑定、登记工程与现任授权，中间只用
// ledger.ReadExisting 与 View 读取现存账本，并以 validateCollabReadAuth 复核所读快照里的现任授权。
// 不创建、不写入、不回放配置，也不换发授权；账本尚未落盘时如实拒绝。读取前后的绑定不一致（换代、到期或已撤）
// 即丢弃本次结果。topics 只含当前空间、工程、目标修订、任务与授权代次下的议题，没有时为空数组。
// observations 只含同一绑定下本原任务已记录的处置观察，没有时为空数组，不由议题缺席推断未开。
func (s *Service) collabMeetShow(ctx context.Context, taskID string) (uiprotocol.CollabMeetOut, *uiprotocol.Problem) {
	cfg, project, prob := s.collabReadBinding(ctx)
	if prob != nil {
		return uiprotocol.CollabMeetOut{}, prob
	}
	out := uiprotocol.CollabMeetOut{
		WorkspaceID: s.WorkspaceID(),
		SpaceID:     cfg.SpaceID,
		ProjectRef:  cfg.ProjectRef,
		Authorization: uiprotocol.CollabAuthorizationOut{
			Generation: cfg.Generation,
			ExpiresAt:  stamp(cfg.ExpiresAt),
			Status:     uiprotocol.CollabAuthorizationActive,
		},
		Action: uiprotocol.CollabMeetShow,
	}
	if cfg.Meeting == nil || !cfg.Meeting.Enabled {
		return out, problem(uiprotocol.CodeCapabilityUnavailable, "当前后台未启用协作开工会：collab.json 缺少 meeting 或未显式启用。", false)
	}
	bound, prob := s.collabMeetBind(ctx, project.Ref, taskID)
	if prob != nil {
		return out, prob
	}
	out.TaskID, out.GoalID, out.Stage = bound.view.ID, bound.goal.ID, string(bound.view.Stage)
	out.GoalRevision = strconv.FormatUint(bound.goal.SpecRevision, 10)
	state, current, prob := s.collabMeetReadPool(ctx, cfg.SpaceID)
	if prob != nil {
		return out, prob
	}
	if prob := validateCollabReadAuth(ctx, state, cfg, project.Ref, time.Now()); prob != nil {
		return out, prob
	}
	snap, err := restoreCollabMeetSnapshot(current)
	if err != nil {
		return out, collabMeetProblem(ctx, err)
	}
	generation := strconv.FormatUint(cfg.Generation, 10)
	topics := make([]uiprotocol.CollabMeetTopicOut, 0)
	for _, topic := range snap.Topics {
		b := topic.Binding
		if b.Space != cfg.SpaceID || b.Project != project.Ref || b.Goal != bound.goal.ID ||
			b.GoalRevision != out.GoalRevision || b.Task != bound.view.ID || b.AuthGeneration != generation {
			continue
		}
		topics = append(topics, collabMeetTopicOut(topic, collabMeetTopicActions(&snap, topic)))
	}
	slices.SortFunc(topics, func(a, b uiprotocol.CollabMeetTopicOut) int {
		return cmp.Compare(a.ID, b.ID)
	})
	// 观察只转写已记录的处置：按实际原任务取当前空间、工程、目标修订与授权代次下留下的记录，按处置时刻排列。
	// 议题缺席不折算为未开，观察缺席也不折算为任何结果；旧代次与旧规格修订的观察不读作现任结果。
	recorded := make([]collabMeetObservation, 0, len(snap.Observations))
	for _, obs := range snap.Observations {
		if obs.SpaceID != cfg.SpaceID || obs.ProjectRef != project.Ref || obs.GoalID != bound.goal.ID ||
			obs.GoalRevision != out.GoalRevision || obs.TaskID != bound.view.ID ||
			strconv.FormatUint(obs.AuthGeneration, 10) != generation {
			continue
		}
		recorded = append(recorded, obs)
	}
	slices.SortFunc(recorded, func(a, b collabMeetObservation) int {
		return cmp.Or(a.ProcessedAt.Compare(b.ProcessedAt), cmp.Compare(a.CommandID, b.CommandID))
	})
	observations := make([]uiprotocol.CollabMeetObservationOut, 0, len(recorded))
	for _, obs := range recorded {
		observations = append(observations, collabMeetObservationOut(obs))
	}
	// 读后复核：必须仍是同一宿主绑定与同一登记工程，否则丢弃本次读取结果。
	if prob := s.collabMeetRecheck(ctx, cfg, project.Ref); prob != nil {
		return out, prob
	}
	out.Topics = &topics
	out.Observations = &observations
	return out, nil
}

// collabMeetArgToken 报告一个请求标识是否为单段紧凑标识（不含空白、路径分隔符或超长内容）。
// 议题、待办与 SideTalk 命令号均为不含前缀符号的受限字符标识，空值与格式错误在此拒绝。
func collabMeetArgToken(value string) bool {
	return taskCommandPattern.MatchString(value)
}

func collabMeetRound(topic meet.Topic) int {
	if topic.Round > 0 {
		return topic.Round
	}
	return 1
}

// collabMeetFindRequest 在当前议题集合中按完全一致的绑定查找指定议题与请求：
// 空间、工程、目标、规格修订、原任务与授权代次都必须与当前绑定相同，请求必须属于该议题。
func collabMeetFindRequest(snap *collabMeetSnapshot, binding meet.Binding, topicID, requestID string) (meet.Topic, meet.EvidenceRequest, bool) {
	topic, ok := snap.Topics[topicID]
	if !ok {
		return meet.Topic{}, meet.EvidenceRequest{}, false
	}
	b := topic.Binding
	if b.Space != binding.Space || b.Project != binding.Project || b.Goal != binding.Goal ||
		b.GoalRevision != binding.GoalRevision || b.Task != binding.Task || b.AuthGeneration != binding.AuthGeneration {
		return meet.Topic{}, meet.EvidenceRequest{}, false
	}
	for _, req := range topic.Requests {
		if req.ID == requestID && req.TopicID == topic.ID {
			return topic, req, true
		}
	}
	return meet.Topic{}, meet.EvidenceRequest{}, false
}

// collabMeetCurrentPositions 在给定的 pool 快照上只读核对账本里已持久化的现任授权，并返回当前允许的岗位定义
// 及每个岗位当前修订。它不调用 applyCollabConfig：不登记主机、不换发授权、不登记岗位，也不回放心跳。
// 拒绝顺序与只读核权一致：授权已撤、配置代次旧于账本优先；现任代次尚未写入账本时如实拒绝，不自造授权；
// 同一代次的到期时刻必须与账本记录完全一致，且此刻仍未到期。岗位只取 pool.State.ListRoles 返回的已授予记录，
// 再经 rejectNarrowedCollabRoles 与受信配置的允许岗位核对：配置只能收紧，不能自造账本里没有的岗位。
// 调用方必须传入从账本恢复出的状态；本函数不改动状态，也不写回账本。
func collabMeetCurrentPositions(state *pool.State, cfg collabConfig, projectRef string, at time.Time) ([]meet.Position, map[string]string, error) {
	creds := pool.Credentials{
		SpaceID: pool.SpaceID(cfg.SpaceID), ProjectID: pool.ProjectID(projectRef), HostID: pool.HostID(cfg.HostID),
		Generation: cfg.Generation,
	}
	if collabForeignRecord(state, creds.SpaceID) {
		return nil, nil, errCollabSpaceMismatch
	}
	auth := collabLedgerAuth(state, creds)
	switch {
	case auth != nil && auth.Revoked:
		return nil, nil, pool.ErrAuthorizationRevoked
	case auth != nil && auth.Generation > creds.Generation:
		return nil, nil, pool.ErrStaleGeneration
	case auth == nil || auth.Generation < creds.Generation:
		return nil, nil, pool.ErrUnauthorized
	case !auth.ExpiresAt.Equal(cfg.ExpiresAt):
		// 同一代次再次出现：到期时刻必须与账本记录完全一致，否则视为伪造。
		return nil, nil, errCollabRecordConflict
	case !auth.ExpiresAt.After(at):
		return nil, nil, pool.ErrAuthorizationExpired
	}
	// 主机未登记或已停单，以及代次、撤权与到期，由 ListRoles 的主机认证再核一次。
	views, err := state.ListRoles(creds, at)
	if err != nil {
		return nil, nil, err
	}
	if err := rejectNarrowedCollabRoles(views, cfg.Roles); err != nil {
		return nil, nil, err
	}
	positions, _ := collabMeetRoster(views, cfg)
	revisions := make(map[string]string, len(positions))
	for _, position := range positions {
		revisions[position.ID] = position.Revision
	}
	return positions, revisions, nil
}

// collabMeetSameSettings 报告两份受信配置在授权与可用岗位设定上是否完全一致：启用、工作空间、工程、空间、
// 主机、代次与到期时刻决定现任授权；允许的岗位定义、开工会是否启用与必需岗位决定可用岗位。
// 实例与规则不参与意见写入，心跳是宿主的观测而不是设定，都不参与比较。
func collabMeetSameSettings(a, b collabConfig) bool {
	if a.Enabled != b.Enabled || a.WorkspaceID != b.WorkspaceID || a.ProjectRef != b.ProjectRef ||
		a.SpaceID != b.SpaceID || a.HostID != b.HostID || a.Generation != b.Generation ||
		!a.ExpiresAt.Equal(b.ExpiresAt) || !slices.Equal(a.Roles, b.Roles) {
		return false
	}
	switch {
	case a.Meeting == nil || b.Meeting == nil:
		return a.Meeting == b.Meeting
	case a.Meeting.Enabled != b.Meeting.Enabled:
		return false
	}
	return slices.Equal(a.Meeting.RequiredRoles, b.Meeting.RequiredRoles)
}

// collabMeetFeedbackHost 由后台自身构造反馈 HostIdentity，沿用同工程观察与治理读取的受信绑定：
// 工作空间取自后台、工程与该工程登记根取自受信登记表、可读根取自后台受信配置与登记工程。
// 请求不能指定其中任何字段，也不新增任何手填身份配置。
func (s *Service) collabMeetFeedbackHost(project *TaskWorkspace) (feedback.HostIdentity, *uiprotocol.Problem) {
	if s.tasks == nil || project == nil {
		return feedback.HostIdentity{}, problem(uiprotocol.CodeCapabilityUnavailable, "当前后台缺少受信工程登记，无法核对反馈回执，已拒绝。", false)
	}
	root := s.tasks.registeredObservationRoot(project)
	if root == "" {
		return feedback.HostIdentity{}, problem(uiprotocol.CodeRegistrationChanged, "工程登记路径已变化或有多个登记使用同一真实路径，无法核对反馈回执，已拒绝。", false)
	}
	roots := slices.Clone(s.roots)
	for _, workspace := range s.tasks.cfg.Workspaces {
		roots = append(roots, workspace.Root)
		for _, readable := range workspace.ReadOnly {
			roots = append(roots, readable.Path)
		}
	}
	return feedback.HostIdentity{
		WorkspaceID: s.boardWorkspaceID(),
		ProjectID:   project.Ref,
		ProjectRoot: root,
		ReadRoots:   roots,
	}, nil
}

func collabMeetFeedbackProblem(ctx context.Context, err error) *uiprotocol.Problem {
	switch {
	case errors.Is(err, feedback.ErrDisabled), errors.Is(err, feedback.ErrNotReady):
		return problem(uiprotocol.CodeCapabilityUnavailable, "此工程的本机反馈回执尚不可读。", false)
	case errors.Is(err, feedback.ErrDenied):
		return problem(uiprotocol.CodeAccessDenied, "此工程未获准读取反馈回执，已拒绝。", false)
	case errors.Is(err, feedback.ErrInvalid):
		return problem(uiprotocol.CodeAccessDenied, "反馈回执格式无效，已拒绝。", false)
	default:
		return problem(uiprotocol.CodeDependencyUnavailable, "反馈回执暂不可读。", true)
	}
}

func collabMeetRejectOpinion(message string) *uiprotocol.Problem {
	return problem(uiprotocol.CodeAccessDenied, message, false)
}

// collabMeetVerifyReceipt 在账本事务外只读核对 SideTalk 接手回执：必须同时存在正式 handoff 与
// handoff-result 两条原记录。源事实的 EvidenceID 必须就是议题待办标识，LocalOffer.CommandID 必须就是
// 回执命令号；受信 receiver 必须属于原任务与规格、层为 L3、岗位标识与当前岗位修订一致且非用户决定；
// 用 LookupHostHandling 读取原 source，要求 source 与 receiver 的任务、规格、BSP 标签与修订完全一致，
// 再确认 source 也对上原任务与规格。反馈 BSP 标签与目标套件不同名字空间，这里只做反馈记录之间的一致性
// 核对，不与目标 SuiteID 做字面或转写比较。结果必须来自同一 receiver handling，含真实 EvidenceID，
// 结果仅为产品既有的 direct 或 assisted；普通咨询答复、邀请或未经核验的文本不被消费。
func (s *Service) collabMeetVerifyReceipt(ctx context.Context, host feedback.HostIdentity, receipt, requestID, taskID,
	goalRevision, positionID, positionRevision string) (string, *uiprotocol.Problem) {
	eventID := "handoff-" + receipt
	handoff, found, err := feedback.LookupHostFact(ctx, host, eventID)
	if err != nil {
		return "", collabMeetFeedbackProblem(ctx, err)
	}
	if !found || handoff.EventID != eventID || handoff.EvidenceID == "" || handoff.EvidenceID != requestID ||
		handoff.Transfer == nil || handoff.Transfer.LocalOffer == nil {
		return "", collabMeetRejectOpinion("未找到受信的接手受理回执或回执与本议题待办不符，已拒绝。")
	}
	transfer := handoff.Transfer
	if transfer.FromID == "" || transfer.LocalOffer.CommandID != receipt {
		return "", collabMeetRejectOpinion("接手受理回执的命令号与原待办承接不符，已拒绝。")
	}
	receiver := transfer.Receiver
	if receiver.ID == "" || receiver.UserDecision || receiver.Layer != "L3" ||
		receiver.TaskID != taskID || receiver.GoalRevision != goalRevision ||
		receiver.ActorID != positionID || receiver.ActorVersion != positionRevision {
		return "", collabMeetRejectOpinion("接手回执的受信岗位、层级、任务或规格与当前待办不一致，已拒绝。")
	}
	origin, exists, err := feedback.LookupHostHandling(ctx, host, transfer.FromID)
	if err != nil {
		return "", collabMeetFeedbackProblem(ctx, err)
	}
	if !exists {
		return "", collabMeetRejectOpinion("未找到受信原来源记录，已拒绝。")
	}
	var source *feedback.Handling
	switch {
	case origin.Transfer != nil:
		source = &origin.Transfer.Receiver
	case origin.Handling != nil:
		source = origin.Handling
	}
	if source == nil || source.ID != transfer.FromID ||
		source.TaskID != receiver.TaskID || source.GoalRevision != receiver.GoalRevision ||
		source.BSPID == "" || source.BSPID != receiver.BSPID ||
		source.BSPRevision == "" || source.BSPRevision != receiver.BSPRevision ||
		source.TaskID != taskID || source.GoalRevision != goalRevision {
		return "", collabMeetRejectOpinion("接手受信原来源与接收方的任务、规格或 BSP 标签不一致，已拒绝。")
	}
	resultEventID := "handoff-result-" + receipt
	result, found, err := feedback.LookupHostFact(ctx, host, resultEventID)
	if err != nil {
		return "", collabMeetFeedbackProblem(ctx, err)
	}
	if !found || result.EventID != resultEventID || result.Disposition == nil ||
		result.Disposition.HandlingID != receiver.ID || result.EvidenceID == "" ||
		(result.Disposition.Outcome != "direct" && result.Disposition.Outcome != "assisted") {
		return "", collabMeetRejectOpinion("未找到受信的接手结果回执，或结果不属于同一接收处理、缺少证据标识或结果类型不受支持，已拒绝。")
	}
	return result.EvidenceID, nil
}

// collabMeetOpinionOut 投影当前绑定下已获准的议题与其剩余待办；不返回回执、身份或证据明细。
func collabMeetOpinionOut(base uiprotocol.CollabMeetOut, snap *collabMeetSnapshot, cfg collabConfig, projectRef, goalID, goalRevision, taskID string) uiprotocol.CollabMeetOut {
	out := base
	generation := strconv.FormatUint(cfg.Generation, 10)
	topics := make([]uiprotocol.CollabMeetTopicOut, 0)
	for _, topic := range snap.Topics {
		b := topic.Binding
		if b.Space != cfg.SpaceID || b.Project != projectRef || b.Goal != goalID ||
			b.GoalRevision != goalRevision || b.Task != taskID || b.AuthGeneration != generation {
			continue
		}
		topics = append(topics, collabMeetTopicOut(topic, collabMeetTopicActions(snap, topic)))
	}
	slices.SortFunc(topics, func(a, b uiprotocol.CollabMeetTopicOut) int {
		return cmp.Compare(a.ID, b.ID)
	})
	out.Topics = &topics
	return out
}

// collabMeetOpinion 以正式 SideTalk 接手结果回执为现有必要意见待办追加一条结果证据引用。
// 反馈回执只在账本事务外只读；请求给出的身份、权限或意见文本都不作为证据，写入的只有核对通过的结果证据标识。
// 事务外经 collabReadBinding 读证，只读一次现存账本定位议题、待办与账本现任岗位：不回放配置，不换发授权，
// 也不登记岗位。取得账本写锁后先读回受信配置，核对它仍等于读证时的授权与可用岗位设定，开工会被停用或其他
// 生效变更即拒绝；再按此刻的时钟只读核对账本里已持久化的现任授权有效期与代次，复核原任务、目标未取消、
// 目标规格、准确议题与待办、岗位当前修订与轮次，最后经 meet.SubmitEvidence 追加证据引用（重复引用幂等）并只合并 meet 字段。
func (s *Service) collabMeetOpinion(ctx context.Context, args uiprotocol.CollabMeetArgs) (out uiprotocol.CollabMeetOut, prob *uiprotocol.Problem) {
	cfg, project, prob := s.collabReadBinding(ctx)
	if prob != nil {
		return out, prob
	}
	out = uiprotocol.CollabMeetOut{
		WorkspaceID: s.WorkspaceID(),
		SpaceID:     cfg.SpaceID,
		ProjectRef:  cfg.ProjectRef,
		Authorization: uiprotocol.CollabAuthorizationOut{
			Generation: cfg.Generation,
			ExpiresAt:  stamp(cfg.ExpiresAt),
			Status:     uiprotocol.CollabAuthorizationActive,
		},
		Action: uiprotocol.CollabMeetOpinion,
	}
	if cfg.Meeting == nil || !cfg.Meeting.Enabled {
		return out, problem(uiprotocol.CodeCapabilityUnavailable, "当前后台未启用协作开工会：collab.json 缺少 meeting 或未显式启用。", false)
	}
	bound, bindProb := s.collabMeetBind(ctx, project.Ref, args.TaskID)
	if bindProb != nil {
		return out, bindProb
	}
	// 目标已取消就不再接受意见写入：在读取反馈回执之前直接拒绝。
	if bound.goal.Status == goalbook.GoalCanceled {
		return out, collabMeetProblem(ctx, errCollabMeetOpinionCanceled)
	}
	out.TaskID, out.GoalID, out.Stage = bound.view.ID, bound.goal.ID, string(bound.view.Stage)
	out.GoalRevision = strconv.FormatUint(bound.goal.SpecRevision, 10)
	binding := meet.Binding{
		Space:          cfg.SpaceID,
		Project:        project.Ref,
		Goal:           bound.goal.ID,
		GoalRevision:   out.GoalRevision,
		Task:           bound.view.ID,
		AuthGeneration: strconv.FormatUint(cfg.Generation, 10),
	}
	host, hostProb := s.collabMeetFeedbackHost(project)
	if hostProb != nil {
		return out, hostProb
	}
	// 事务外只读一次当前账本以定位议题、待办与账本现任岗位修订；权威复核在写事务内再次进行。
	state, current, poolProb := s.collabMeetReadPool(ctx, cfg.SpaceID)
	if poolProb != nil {
		return out, poolProb
	}
	if readProb := validateCollabReadAuth(ctx, state, cfg, project.Ref, time.Now()); readProb != nil {
		return out, readProb
	}
	snap, err := restoreCollabMeetSnapshot(current)
	if err != nil {
		return out, collabMeetProblem(ctx, err)
	}
	topic, request, ok := collabMeetFindRequest(&snap, binding, args.TopicID, args.EvidenceRequestID)
	if !ok || request.Round != collabMeetRound(topic) {
		return out, problem(uiprotocol.CodeNotFound, "未找到当前绑定下的对应开会议题与待办请求，已拒绝。", false)
	}
	if request.PositionID == "" || request.PositionRevision == "" {
		return out, problem(uiprotocol.CodeInvalidState, "待办请求缺少岗位标识或修订，已拒绝。", false)
	}
	_, revisions, err := collabMeetCurrentPositions(state, cfg, project.Ref, time.Now())
	if err != nil {
		return out, collabMeetProblem(ctx, err)
	}
	currentRevision := revisions[request.PositionID]
	if currentRevision == "" || request.PositionRevision != currentRevision {
		return out, problem(uiprotocol.CodeConflict, "岗位当前修订与待办请求的席位修订不一致，已拒绝。", false)
	}
	verifiedPositionID, verifiedPositionRevision := request.PositionID, request.PositionRevision
	evidenceID, verifyProb := s.collabMeetVerifyReceipt(ctx, host, args.Receipt, args.EvidenceRequestID, bound.view.ID,
		out.GoalRevision, verifiedPositionID, verifiedPositionRevision)
	if verifyProb != nil {
		return out, verifyProb
	}
	store, err := s.openCollabMeetLedger(cfg)
	if err != nil {
		return out, collabMeetProblem(ctx, err)
	}
	defer store.Close()

	result := out
	updateErr := store.Update(ctx, func(current json.RawMessage) (json.RawMessage, error) {
		// 取得写锁后先读回受信配置：读证之后开工会被停用，或授权与可用岗位设定已有生效变更，就不沿读证结果写入。
		at := time.Now()
		live, err := loadCollabConfig(s.cfg.CollabConfigPath)
		if err == nil {
			err = validateCollabConfig(live, at)
		}
		if err != nil {
			return nil, err
		}
		if live.Meeting == nil || !live.Meeting.Enabled || !collabMeetSameSettings(cfg, live) {
			return nil, errCollabMeetSettingsChanged
		}
		// 再按此刻的时钟只读核对账本里已持久化的现任授权、有效期与代次，岗位只取账本现任记录：不回放配置，不自造岗位。
		state, err := restoreCollabPool(current)
		if err != nil {
			return nil, err
		}
		positions, revisions, err := collabMeetCurrentPositions(state, live, project.Ref, at)
		if err != nil {
			return nil, err
		}
		snap, err := restoreCollabMeetSnapshot(current)
		if err != nil {
			return nil, err
		}
		// 提交前重新核对原任务、目标规格与当前绑定，不以锁外读取的结果直接写入。
		fresh, freshProb := s.collabMeetBind(ctx, project.Ref, args.TaskID)
		if freshProb != nil || fresh.view.ID != bound.view.ID || fresh.goal.ID != bound.goal.ID ||
			strconv.FormatUint(fresh.goal.SpecRevision, 10) != binding.GoalRevision {
			return nil, errCollabMeetOpinionBinding
		}
		// 目标在读证之后被取消：意见未写入，按已取消拒绝。
		if fresh.goal.Status == goalbook.GoalCanceled {
			return nil, errCollabMeetOpinionCanceled
		}
		topic, request, ok := collabMeetFindRequest(&snap, binding, args.TopicID, args.EvidenceRequestID)
		if !ok {
			return nil, meet.ErrNotFound
		}
		if request.TopicID != topic.ID || request.Round != collabMeetRound(topic) {
			return nil, meet.ErrConflict
		}
		// 复核岗位当前修订、待办岗位与回执核验时所用的岗位、修订一致，且席位修订仍为当前修订。
		if revisions[request.PositionID] == "" || revisions[request.PositionID] != verifiedPositionRevision ||
			request.PositionID != verifiedPositionID || request.PositionRevision != verifiedPositionRevision ||
			verifiedPositionRevision != currentRevision {
			return nil, meet.ErrSeatRevisionChanged
		}
		updated, err := meet.SubmitEvidence(&snap.State, meet.EvidenceInput{
			Binding:          binding,
			Auth:             meet.Authorization{Allowed: true, Generation: binding.AuthGeneration},
			Positions:        positions,
			TopicID:          args.TopicID,
			RequestID:        args.EvidenceRequestID,
			PositionID:       request.PositionID,
			PositionRevision: request.PositionRevision,
			Evidence:         []string{evidenceID},
		})
		if err != nil {
			return nil, err
		}
		if !slices.Contains(updated.Evidence, evidenceID) {
			return nil, meet.ErrConflict
		}
		raw, err := json.Marshal(snap)
		if err != nil {
			return nil, err
		}
		// 只合并本模块独占的 meet 键，不写 pool 或其他字段。
		next, err := mergeCollabSnapshot(current, "meet", raw)
		if err != nil {
			return nil, err
		}
		result = collabMeetOpinionOut(out, &snap, cfg, project.Ref, bound.goal.ID, binding.GoalRevision, bound.view.ID)
		return next, nil
	})
	if updateErr != nil {
		return out, collabMeetProblem(ctx, updateErr)
	}
	return result, nil
}

// collabMeetReadPool 只读打开配置所属空间的现存账本，一次读取后还原岗位池状态，并返回同一份已提交快照供读取会议状态。
// 账本尚未落盘时如实报告不可用，不新建、不写入，也不修复或重建坏账本。
func (s *Service) collabMeetReadPool(ctx context.Context, spaceID string) (*pool.State, json.RawMessage, *uiprotocol.Problem) {
	store, err := ledger.ReadExisting(filepath.Join(filepath.Dir(s.cfg.CollabConfigPath), collabLedgerDirName, spaceID), spaceID)
	if errors.Is(err, ledger.ErrNotExist) {
		return nil, nil, problem(uiprotocol.CodeCapabilityUnavailable, "协作账本尚未建立：没有可核对的现任授权记录，开工会查看不可用。", false)
	}
	if err != nil {
		return nil, nil, collabLedgerProblem(ctx, err)
	}
	defer store.Close()
	current, err := store.View(ctx)
	if err != nil {
		return nil, nil, collabLedgerProblem(ctx, err)
	}
	state, err := restoreCollabPool(current)
	if err != nil {
		return nil, nil, collabProblem(ctx, err)
	}
	return state, current, nil
}

// collabMeetRecheck 在只读读取结束后重新核对宿主绑定：collabReadBinding 再次读取配置与账本并核权，
// 任一步失败，或空间、登记工程、主机、代次与到期时间与读取前不同，都说明读到的结果已不属于现任绑定。
func (s *Service) collabMeetRecheck(ctx context.Context, before collabConfig, projectRef string) *uiprotocol.Problem {
	after, project, prob := s.collabReadBinding(ctx)
	if prob != nil {
		return prob
	}
	if after.SpaceID != before.SpaceID || after.ProjectRef != before.ProjectRef || after.HostID != before.HostID ||
		after.Generation != before.Generation || !after.ExpiresAt.Equal(before.ExpiresAt) || project == nil || project.Ref != projectRef {
		return collabMeetProblem(ctx, meet.ErrStale)
	}
	return nil
}

func collabMeetTopicOut(topic meet.Topic, actionItems []meet.ActionItem) uiprotocol.CollabMeetTopicOut {
	out := uiprotocol.CollabMeetTopicOut{
		ID:           topic.ID,
		TaskID:       topic.Binding.Task,
		GoalID:       topic.Binding.Goal,
		GoalRevision: topic.Binding.GoalRevision,
		Stage:        topic.Stage,
		Object:       topic.Object,
		Question:     topic.Question,
		Event:        topic.Event,
		Theme: uiprotocol.CollabMeetThemeOut{
			Why:          topic.Theme.Why,
			WhatGoal:     topic.Theme.WhatGoal,
			WhatCriteria: topic.Theme.WhatCriteria,
			Who:          topic.Theme.Who,
			When:         topic.Theme.When,
			Where:        topic.Theme.Where,
			How:          topic.Theme.How,
			HowMuch:      topic.Theme.HowMuch,
			HowMany:      topic.Theme.HowMany,
			Verify:       topic.Theme.Verify,
		},
		Decision:            topic.Decision,
		Round:               topic.Round,
		RuleHits:            make([]uiprotocol.CollabMeetRuleHitOut, 0, len(topic.RuleHits)),
		Seats:               make([]uiprotocol.CollabMeetSeatOut, 0, len(topic.Seats)),
		Reports:             make([]uiprotocol.CollabMeetReportOut, 0, len(topic.Reports)),
		PendingRequests:     make([]uiprotocol.CollabMeetRequestOut, 0),
		Resolved:            topic.Resolved,
		Resolution:          topic.Resolution,
		Assignments:         make([]uiprotocol.CollabMeetAssignmentOut, 0, len(topic.Assignments)),
		VerificationSamples: []string{},
		ReviewOwner:         topic.ReviewOwner,
		ActionItems:         make([]uiprotocol.CollabMeetActionItemOut, 0, len(actionItems)),
	}
	for _, hit := range topic.RuleHits {
		out.RuleHits = append(out.RuleHits, uiprotocol.CollabMeetRuleHitOut{
			Kind: hit.Kind, Revision: hit.Revision, Requirement: hit.Requirement,
		})
	}
	for _, seat := range topic.Seats {
		out.Seats = append(out.Seats, uiprotocol.CollabMeetSeatOut{
			PositionID: seat.PositionID, PositionRevision: seat.PositionRevision, Required: seat.Required,
		})
	}
	for _, report := range topic.Reports {
		out.Reports = append(out.Reports, uiprotocol.CollabMeetReportOut{
			CommandNo: report.CommandNo, Source: report.Source,
		})
	}
	round := topic.Round
	if round == 0 {
		round = 1
	}
	for _, req := range topic.Requests {
		if req.Round != round || len(req.Evidence) > 0 {
			continue
		}
		out.PendingRequests = append(out.PendingRequests, uiprotocol.CollabMeetRequestOut{
			ID: req.ID, PositionID: req.PositionID, PositionRevision: req.PositionRevision, Round: req.Round,
		})
	}
	if len(topic.VerificationSamples) > 0 {
		out.VerificationSamples = slices.Clone(topic.VerificationSamples)
	}
	for _, assignment := range topic.Assignments {
		out.Assignments = append(out.Assignments, uiprotocol.CollabMeetAssignmentOut{
			PositionID: assignment.PositionID, Work: assignment.Task,
		})
	}
	for _, item := range actionItems {
		out.ActionItems = append(out.ActionItems, uiprotocol.CollabMeetActionItemOut{
			ID: item.ID, TaskID: item.TaskID, PositionID: item.PositionID, Work: item.Work,
		})
	}
	return out
}

func collabMeetProblem(ctx context.Context, err error) *uiprotocol.Problem {
	switch {
	case errors.Is(err, meet.ErrInvalid):
		return problem(uiprotocol.CodeInvalidArgument, "开工会输入不合法。", false)
	case errors.Is(err, meet.ErrAuth), errors.Is(err, meet.ErrStale), errors.Is(err, meet.ErrScope), errors.Is(err, meet.ErrBorrowedSeat),
		errors.Is(err, pool.ErrUnauthorized), errors.Is(err, pool.ErrHostNotRegistered):
		return problem(uiprotocol.CodeAccessDenied, "开工会授权或作用域已失效，已拒绝。", false)
	case errors.Is(err, meet.ErrConflict):
		return problem(uiprotocol.CodeConflict, "同一命令号已用于不同的开工会输入，已拒绝。", false)
	case errors.Is(err, meet.ErrSeatRevisionChanged):
		return problem(uiprotocol.CodeConflict, "岗位修订已变化，议题不能沿用旧席位，已拒绝。", false)
	case errors.Is(err, errCollabMeetRulesReplaced):
		return problem(uiprotocol.CodeRevisionMismatch, "受信宿主的开工会规则已被替换，不能沿旧议题继续写入，已拒绝。", false)
	case errors.Is(err, errCollabMeetOpinionBinding):
		return problem(uiprotocol.CodeRevisionMismatch, "提交前原任务、目标规格或绑定已变化，意见未写入，已拒绝。", false)
	case errors.Is(err, errCollabMeetOpinionCanceled):
		return problem(uiprotocol.CodeInvalidState, "原任务所属的看板目标已取消，不再接受意见补交，已拒绝。", false)
	case errors.Is(err, errCollabMeetResolveBinding):
		return problem(uiprotocol.CodeRevisionMismatch, "提交结案前原任务、目标规格或绑定已变化，结案未写入，已拒绝。", false)
	case errors.Is(err, errCollabMeetResolveCanceled):
		return problem(uiprotocol.CodeInvalidState, "原任务所属的看板目标已取消，不再接受结案，已拒绝。", false)
	case errors.Is(err, errCollabMeetResolveRoundChanged):
		return problem(uiprotocol.CodeConflict, "议题当前轮次与请求的 round 不一致，已拒绝。", false)
	case errors.Is(err, errCollabMeetResolveSeat):
		return problem(uiprotocol.CodeConflict, "分工或复查负责人不在议题的真实席位上，已拒绝。", false)
	case errors.Is(err, errCollabMeetResolveSettingsChanged):
		return problem(uiprotocol.CodeConflict, "提交前受信协作配置已变化：开工会被停用，或现任授权与可用岗位设定已改动，结案未写入，已拒绝。", false)
	case errors.Is(err, errCollabMeetResolicitBinding):
		return problem(uiprotocol.CodeRevisionMismatch, "提交重征前原任务、目标规格或绑定已变化，新轮未写入，已拒绝。", false)
	case errors.Is(err, errCollabMeetResolicitCanceled):
		return problem(uiprotocol.CodeInvalidState, "原任务所属的看板目标已取消，不再接受重征，已拒绝。", false)
	case errors.Is(err, errCollabMeetResolicitRoundChanged):
		return problem(uiprotocol.CodeConflict, "议题当前轮次既不是请求的 round，也不是它的下一轮，已拒绝。", false)
	case errors.Is(err, errCollabMeetResolicitResolved):
		return problem(uiprotocol.CodeInvalidState, "议题已结案，不再开启新的征询轮次，已拒绝。", false)
	case errors.Is(err, errCollabMeetResolicitConflict):
		return problem(uiprotocol.CodeConflict, "重征已拒绝：账本现任岗位没有换版、必需席位被移除或降为不必需，同一命令号已用于不同的重征输入，或轮次已不符。", false)
	case errors.Is(err, errCollabMeetResolicitSettingsChanged):
		return problem(uiprotocol.CodeConflict, "提交前受信协作配置已变化：开工会被停用，或现任授权与可用岗位设定已改动，新轮未写入，已拒绝。", false)
	case errors.Is(err, errCollabMeetSettingsChanged):
		return problem(uiprotocol.CodeConflict, "提交前受信协作配置已变化：开工会被停用，或现任授权与可用岗位设定已改动，意见未写入，已拒绝。", false)
	case errors.Is(err, meet.ErrNotFound):
		return problem(uiprotocol.CodeNotFound, "未找到对应开会议题。", false)
	case errors.Is(err, meet.ErrMissingOpinion), errors.Is(err, meet.ErrIncompleteResolution):
		return problem(uiprotocol.CodeConflict, "开工会仍有未满足的条件。", false)
	default:
		return collabProblem(ctx, err)
	}
}
