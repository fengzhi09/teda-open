package backend

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"teda/internal/collab/meet"
	"teda/internal/goalbook"
	"teda/internal/uiprotocol"
)

// errCollabMeetResolveBinding 表示结案事务内复核原任务与目标规格时，绑定已不再与议题一致。
var errCollabMeetResolveBinding = errors.New("collab meet: task or goal binding changed before resolve commit")

// errCollabMeetResolveCanceled 表示原任务所属的看板目标已取消：目标已取消就不再接受结案写入。
var errCollabMeetResolveCanceled = errors.New("collab meet: goal canceled before resolve commit")

// errCollabMeetResolveRoundChanged 表示写锁内读到的议题当前轮次已不同于请求的 round。
var errCollabMeetResolveRoundChanged = errors.New("collab meet: topic round changed before resolve commit")

// errCollabMeetResolveSeat 表示请求的分工或复查负责人不在议题的真实席位上。
var errCollabMeetResolveSeat = errors.New("collab meet: seat is not part of the topic")

// errCollabMeetResolveSettingsChanged 表示结案写锁内读回的受信配置已不等于读证时的授权与可用岗位设定。
var errCollabMeetResolveSettingsChanged = errors.New("collab meet: trusted settings changed before resolve commit")

// collabMeetResolveArgsProblem 校验 resolve 的受限数据项：只接受 task_id、topic_id、command_id、round、
// resolution、至少一条 assignments、至少一个 samples 与 review_owner，拒绝 event、evidence_request_id 与 receipt；
// 分工岗位与复查负责人是单段紧凑标识，工作与纪要非空，样本引用不含空白。岗位是否为真实席位由事务内核验。
func collabMeetResolveArgsProblem(args uiprotocol.CollabMeetArgs) *uiprotocol.Problem {
	invalid := func(message string) *uiprotocol.Problem {
		return problem(uiprotocol.CodeInvalidArgument, message, false)
	}
	if strings.TrimSpace(args.TaskID) == "" || !collabMeetArgToken(args.TopicID) || !collabMeetArgToken(args.CommandID) ||
		args.Round <= 0 || strings.TrimSpace(args.Resolution) == "" || !collabMeetArgToken(args.ReviewOwner) ||
		len(args.Assignments) == 0 || len(args.Samples) == 0 ||
		args.Event != "" || args.EvidenceRequestID != "" || args.Receipt != "" {
		return invalid("resolve 需要合法的 task_id、topic_id、command_id、正数 round、非空 resolution、至少一条 assignments、至少一个 samples 与合法的 review_owner，不接受 event、evidence_request_id 或 receipt。")
	}
	for _, assignment := range args.Assignments {
		if !collabMeetArgToken(assignment.PositionID) || strings.TrimSpace(assignment.Work) == "" {
			return invalid("resolve 的每条 assignments 都需要合法的 position_id 与非空 work。")
		}
	}
	for _, sample := range args.Samples {
		if strings.TrimSpace(sample) == "" || strings.IndexFunc(sample, unicode.IsSpace) >= 0 {
			return invalid("resolve 的每个 samples 都不能为空且不能含空白。")
		}
	}
	return nil
}

func collabMeetResolveInput(binding meet.Binding, args uiprotocol.CollabMeetArgs) meet.ResolveInput {
	assignments := make([]meet.Assignment, 0, len(args.Assignments))
	for _, assignment := range args.Assignments {
		assignments = append(assignments, meet.Assignment{
			PositionID: strings.TrimSpace(assignment.PositionID),
			Task:       strings.TrimSpace(assignment.Work),
		})
	}
	samples := make([]string, 0, len(args.Samples))
	for _, sample := range args.Samples {
		samples = append(samples, strings.TrimSpace(sample))
	}
	return meet.ResolveInput{
		Binding:             binding,
		Auth:                meet.Authorization{Allowed: true, Generation: binding.AuthGeneration},
		TopicID:             args.TopicID,
		CommandNo:           args.CommandID,
		Round:               args.Round,
		Resolution:          strings.TrimSpace(args.Resolution),
		Assignments:         assignments,
		VerificationSamples: samples,
		ReviewOwner:         strings.TrimSpace(args.ReviewOwner),
	}
}

// collabMeetActionKey 把结案待办绑定到实际议题的空间、工程、目标、规格修订、原任务与议题标识；
// 授权代次不参与，议题自身仍按当前代次展示。
func collabMeetActionKey(binding meet.Binding, topicID string) string {
	return collabMeetKey("action-items", binding.Space, binding.Project, binding.Goal, binding.GoalRevision, binding.Task, topicID)
}

// collabMeetTopicActions 取议题真实绑定的结案待办；未结案时为空。
func collabMeetTopicActions(snap *collabMeetSnapshot, topic meet.Topic) []meet.ActionItem {
	if !topic.Resolved {
		return nil
	}
	return snap.ActionItems[collabMeetActionKey(topic.Binding, topic.ID)]
}

// collabMeetFindTopic 按完全一致的绑定查找指定议题：空间、工程、目标、规格修订、原任务与授权代次都必须与当前绑定相同。
func collabMeetFindTopic(snap *collabMeetSnapshot, binding meet.Binding, topicID string) (meet.Topic, bool) {
	topic, ok := snap.Topics[topicID]
	if !ok {
		return meet.Topic{}, false
	}
	b := topic.Binding
	if b.Space != binding.Space || b.Project != binding.Project || b.Goal != binding.Goal ||
		b.GoalRevision != binding.GoalRevision || b.Task != binding.Task || b.AuthGeneration != binding.AuthGeneration {
		return meet.Topic{}, false
	}
	return topic, true
}

// collabMeetResolveCheckSeats 按账本现任岗位修订复核议题席位，并要求分工岗位与复查负责人都是议题的真实席位。
func collabMeetResolveCheckSeats(topic meet.Topic, revisions map[string]string, in meet.ResolveInput) error {
	seatRevisions := make(map[string]string, len(topic.Seats))
	for _, seat := range topic.Seats {
		if seat.PositionID == "" || seat.PositionRevision == "" {
			return errCollabMeetResolveSeat
		}
		if previous, ok := seatRevisions[seat.PositionID]; ok && previous != seat.PositionRevision {
			return meet.ErrConflict
		}
		seatRevisions[seat.PositionID] = seat.PositionRevision
	}
	for positionID, seatRevision := range seatRevisions {
		current := revisions[positionID]
		if current == "" || current != seatRevision {
			return meet.ErrSeatRevisionChanged
		}
	}
	for _, assignment := range in.Assignments {
		if _, ok := seatRevisions[assignment.PositionID]; !ok {
			return errCollabMeetResolveSeat
		}
	}
	if _, ok := seatRevisions[in.ReviewOwner]; !ok {
		return errCollabMeetResolveSeat
	}
	return nil
}

// collabMeetResolve 按命令号为指定议题的当前轮次记录已确认纪要、分工、核验样本与复查负责人，并把结案待办记回原任务。
// 事务外经 collabReadBinding 取得当前受信配置与登记工程，并绑定原任务与目标；取得账本写锁后重新读回受信配置，
// 核对它仍等于读证时的授权与可用岗位设定，按此刻时钟只读核对账本现任授权与到期时刻、当前岗位修订、原任务与目标规格、
// 目标未取消以及议题当前轮次；新写结案之前再按当前受信规则复核本范围内议题的条款命中，然后经 meet.Resolve 结案。
// 必要意见缺失时拒绝且不写入，待办保留；
// 成功后把 ResolveResult 的真实待办连同实际议题绑定写入私有 meet 记录，只合并 meet 键，没有外部行动。
func (s *Service) collabMeetResolve(ctx context.Context, args uiprotocol.CollabMeetArgs) (out uiprotocol.CollabMeetOut, prob *uiprotocol.Problem) {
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
		Action:    uiprotocol.CollabMeetResolve,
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
		return out, collabMeetProblem(ctx, errCollabMeetResolveCanceled)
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
		at := time.Now()
		live, err := loadCollabConfig(s.cfg.CollabConfigPath)
		if err == nil {
			err = validateCollabConfig(live, at)
		}
		if err != nil {
			return nil, err
		}
		if live.Meeting == nil || !live.Meeting.Enabled || !collabMeetSameSettings(cfg, live) {
			return nil, errCollabMeetResolveSettingsChanged
		}
		state, err := restoreCollabPool(current)
		if err != nil {
			return nil, err
		}
		_, revisions, err := collabMeetCurrentPositions(state, live, project.Ref, at)
		if err != nil {
			return nil, err
		}
		snap, err := restoreCollabMeetSnapshot(current)
		if err != nil {
			return nil, err
		}
		fresh, freshProb := s.collabMeetBind(ctx, project.Ref, args.TaskID)
		if freshProb != nil || fresh.view.ID != bound.view.ID || fresh.goal.ID != bound.goal.ID ||
			strconv.FormatUint(fresh.goal.SpecRevision, 10) != binding.GoalRevision {
			return nil, errCollabMeetResolveBinding
		}
		if fresh.goal.Status == goalbook.GoalCanceled {
			return nil, errCollabMeetResolveCanceled
		}
		topic, ok := collabMeetFindTopic(&snap, binding, args.TopicID)
		if !ok {
			return nil, meet.ErrNotFound
		}
		if collabMeetRound(topic) != args.Round {
			return nil, errCollabMeetResolveRoundChanged
		}
		if !topic.Resolved {
			// 新写结案之前：本范围内已有议题的条款命中必须仍能由当前受信宿主规则再次给出；
			// 回放已结案的原记录不写新内容，不经过这里。
			if err := collabMeetCheckRules(&snap, binding, collabMeetRules(live, fresh.goal)); err != nil {
				return nil, err
			}
		}
		in := collabMeetResolveInput(binding, args)
		if err := collabMeetResolveCheckSeats(topic, revisions, in); err != nil {
			return nil, err
		}
		wasResolved := topic.Resolved
		resolved, err := meet.Resolve(&snap.State, in)
		if err != nil {
			return nil, err
		}
		if !resolved.Resolved {
			return nil, meet.ErrIncompleteResolution
		}
		if snap.ActionItems == nil {
			snap.ActionItems = map[string][]meet.ActionItem{}
		}
		key := collabMeetActionKey(resolved.Topic.Binding, resolved.Topic.ID)
		actions := slices.Clone(resolved.ActionItems)
		if stored, ok := snap.ActionItems[key]; ok && wasResolved {
			actions = slices.Clone(stored)
		} else {
			snap.ActionItems[key] = slices.Clone(resolved.ActionItems)
		}
		raw, err := json.Marshal(snap)
		if err != nil {
			return nil, err
		}
		next, err := mergeCollabSnapshot(current, "meet", raw)
		if err != nil {
			return nil, err
		}
		projected := collabMeetTopicOut(resolved.Topic, actions)
		result.Replay = wasResolved
		result.Topic = &projected
		return next, nil
	})
	if updateErr != nil {
		return out, collabMeetProblem(ctx, updateErr)
	}
	return result, nil
}
