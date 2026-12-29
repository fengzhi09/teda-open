package backend

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"teda/internal/collab/meet"
	"teda/internal/goalbook"
	"teda/internal/uiprotocol"
)

// errCollabMeetResolicitBinding 表示重征事务内复核原任务与目标规格时，绑定已不再与议题一致。
var errCollabMeetResolicitBinding = errors.New("collab meet: task or goal binding changed before resolicit commit")

// errCollabMeetResolicitCanceled 表示原任务所属的看板目标已取消：目标已取消就不再接受重征写入。
var errCollabMeetResolicitCanceled = errors.New("collab meet: goal canceled before resolicit commit")

// errCollabMeetResolicitRoundChanged 表示写锁内读到的议题当前轮次既不是请求的旧轮次，也不是它的下一轮。
var errCollabMeetResolicitRoundChanged = errors.New("collab meet: topic round is neither the requested round nor its successor")

// errCollabMeetResolicitResolved 表示议题已结案且仍在请求指向的轮次：已结案不再开启新轮。
var errCollabMeetResolicitResolved = errors.New("collab meet: topic already resolved")

// errCollabMeetResolicitConflict 是 meet.Resolicit 拒绝了一次重征：岗位没有换版、必需席位被移除或降为不必需，
// 同一命令号已用于不同的重征输入，或命令是新的而轮次已不符。
var errCollabMeetResolicitConflict = errors.New("collab meet: resolicit rejected by meet")

// errCollabMeetResolicitSettingsChanged 表示重征写锁内读回的受信配置已不等于读证时的授权与可用岗位设定。
var errCollabMeetResolicitSettingsChanged = errors.New("collab meet: trusted settings changed before resolicit commit")

// collabMeetResolicitArgsProblem 校验 resolicit 的受限数据项：只接受 task_id、topic_id、command_id 与正数 round
// （议题当前轮次，即旧轮次），拒绝 event、evidence_request_id、receipt 与全部结案数据项。
// 新轮的席位与修订由后台按账本现任岗位给出，请求不能指定。
func collabMeetResolicitArgsProblem(args uiprotocol.CollabMeetArgs) *uiprotocol.Problem {
	if strings.TrimSpace(args.TaskID) == "" || !collabMeetArgToken(args.TopicID) || !collabMeetArgToken(args.CommandID) ||
		args.Round <= 0 || args.Event != "" || args.EvidenceRequestID != "" || args.Receipt != "" ||
		args.Resolution != "" || len(args.Assignments) > 0 || len(args.Samples) > 0 || args.ReviewOwner != "" {
		return problem(uiprotocol.CodeInvalidArgument, "resolicit 需要合法的 task_id、topic_id、command_id 与正数 round（议题当前轮次），不接受 event、evidence_request_id、receipt 或结案数据项。", false)
	}
	return nil
}

// collabMeetResolicit 在岗位换版后按命令号为指定议题开启新的征询轮次。
// 事务外经 collabReadBinding 取得当前受信配置与登记工程，并绑定原任务与目标；取得账本写锁后重新读回受信配置，
// 核对它仍等于读证时的授权与可用岗位设定，按此刻时钟只读核对账本现任授权与到期时刻，再复核当前登记任务与目标规格、
// 目标未取消、议题的真实绑定与轮次，新写之前按当前受信规则复核本范围内议题的条款命中，最后经 meet.Resolicit 开启新轮。
// 传给引擎的席位与修订只取账本里已持久化的现任岗位：不回放配置，不登记主机、岗位或实例，也不换发授权。
// 成功后只把 meet 状态合并回私有 meet 记录：不动 pool、原任务与处置观察，也不追加回执。
// 新轮只补发当前轮次的必要意见待办，旧轮意见只作历史；补交意见仍经既有 opinion 入口，这里不代岗位作答，也不结案。
// 议题已结案、岗位没有换版或轮次不符时拒绝且不写入；同一命令号与同一输入再次重征返回原结果，输入不同则拒绝。
func (s *Service) collabMeetResolicit(ctx context.Context, args uiprotocol.CollabMeetArgs) (out uiprotocol.CollabMeetOut, prob *uiprotocol.Problem) {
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
		Action:    uiprotocol.CollabMeetResolicit,
		CommandID: args.CommandID,
	}
	if cfg.Meeting == nil || !cfg.Meeting.Enabled {
		return out, problem(uiprotocol.CodeCapabilityUnavailable, "当前后台未启用协作开工会：collab.json 缺少 meeting 或未显式启用。", false)
	}
	bound, bindProb := s.collabMeetBind(ctx, project.Ref, args.TaskID)
	if bindProb != nil {
		return out, bindProb
	}
	if bound.goal.Status == goalbook.GoalCanceled {
		return out, collabMeetProblem(ctx, errCollabMeetResolicitCanceled)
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
			return nil, errCollabMeetResolicitSettingsChanged
		}
		// 再按此刻的时钟只读核对账本里已持久化的现任授权、有效期与代次，席位只取账本现任岗位：不回放配置，不造岗位。
		state, err := restoreCollabPool(current)
		if err != nil {
			return nil, err
		}
		positions, _, err := collabMeetCurrentPositions(state, live, project.Ref, at)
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
			return nil, errCollabMeetResolicitBinding
		}
		// 目标在读证之后被取消：新轮未写入，按已取消拒绝。
		if fresh.goal.Status == goalbook.GoalCanceled {
			return nil, errCollabMeetResolicitCanceled
		}
		topic, ok := collabMeetFindTopic(&snap, binding, args.TopicID)
		if !ok {
			return nil, meet.ErrNotFound
		}
		// 请求的 round 是旧轮次，议题当前轮次只接受两种：仍是旧轮次（首次重征），或已是旧轮次的下一轮（同一命令的重放）。
		round, replay := collabMeetRound(topic), false
		switch {
		case round == args.Round+1:
			// 是否确为同一命令、输入是否一致，由 meet.Resolicit 按命令记录判定；重放不写新内容。
			replay = true
		case round == args.Round:
			if topic.Resolved {
				return nil, errCollabMeetResolicitResolved
			}
			// 新写之前：本范围内已有议题的条款命中必须仍能由当前受信宿主规则再次给出。
			if err := collabMeetCheckRules(&snap, binding, collabMeetRules(live, fresh.goal)); err != nil {
				return nil, err
			}
		default:
			return nil, errCollabMeetResolicitRoundChanged
		}
		res, err := meet.Resolicit(&snap.State, meet.ResolicitInput{
			Binding:       binding,
			Auth:          meet.Authorization{Allowed: true, Generation: binding.AuthGeneration},
			TopicID:       args.TopicID,
			CommandNo:     args.CommandID,
			ExpectedRound: args.Round,
			Positions:     positions,
			HostAgrees:    live.Meeting.HostAgrees,
			BudgetOK:      live.Meeting.BudgetOK,
		})
		if err != nil {
			if errors.Is(err, meet.ErrConflict) {
				return nil, errCollabMeetResolicitConflict
			}
			return nil, err
		}
		currentTopic := res.Topic
		if !replay && !res.Convened {
			// 宿主未同意或预算未就绪：meet.Resolicit 不记录命令也不改议题，结果里不带回顾议题，按写锁内读到的原议题投影。
			currentTopic = topic
		}
		projected := collabMeetTopicOut(currentTopic, collabMeetTopicActions(&snap, currentTopic))
		result.Replay = replay
		result.Decision, result.Convened = res.Decision, res.Convened
		result.PendingDependencies = slices.Clone(res.PendingDependencies)
		result.Topic = &projected
		if replay || !res.Convened {
			// 重放与待条件都没有新内容：账本保持原样。
			return current, nil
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
		return next, nil
	})
	if updateErr != nil {
		return out, collabMeetProblem(ctx, updateErr)
	}
	return result, nil
}
