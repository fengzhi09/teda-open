package uiprotocol

// FuncCollabMeet 是本机受信的开工会打开、查看、补证、结案与重新征询入口。议题只由受信宿主配置中的 meeting 规则、
// 看板上原任务的真实目标与任务阶段决定；请求只能给出各自动作的受限数据项，
// 不能指定身份、工程、目标、修订、规则、岗位或授权。
const FuncCollabMeet = "ui.collab.meet"

// ui.collab.meet 的动作：open 按命令号打开开工会，show 只查看当前绑定下的议题，
// opinion 以正式 SideTalk 接手结果回执为原待办追加一条结果证据引用，
// resolve 按命令号为指定议题的当前轮次记录已确认纪要、分工、核验样本与复查负责人，
// resolicit 在岗位换版后按命令号为指定议题的当前轮次开启新的征询轮次。
const (
	CollabMeetOpen      = "open"
	CollabMeetShow      = "show"
	CollabMeetOpinion   = "opinion"
	CollabMeetResolve   = "resolve"
	CollabMeetResolicit = "resolicit"
)

// 开工会的限定事件：start 是开工，routine 是例行沟通。
const (
	CollabMeetEventStart   = "start"
	CollabMeetEventRoutine = "routine"
)

// CollabMeetArgs 是 ui.collab.meet 的入参。open 必须给出 task_id、command_id 与 event；
// show 只接受 task_id，给出 command_id 或 event 时拒绝；opinion 必须给出 task_id、topic_id、
// evidence_request_id（待办请求 ID）与 receipt（SideTalk 接手命令号），不接受 command_id 或 event。
// resolve 必须给出 task_id、topic_id、command_id、round（议题当前轮次）、resolution（已确认纪要）、
// 至少一条 assignments、至少一个 samples 与 review_owner（复查负责人岗位），不接受 event、
// evidence_request_id 或 receipt；open、show 与 opinion 不接受这些结案数据项。
// resolicit 必须给出 task_id、topic_id、command_id 与 round（议题当前轮次，即旧轮次），不接受 event、
// evidence_request_id、receipt 与任何结案数据项：新轮的席位与修订由后台按账本现任岗位给出，请求不能指定。
// 线协议的 request_id 是 baseArgs 的统一 RPC 请求编号，由 uiclient 每次调用生成并覆盖，
// 不能承载业务标识；待办请求 ID 因此另用 evidence_request_id，命令号另用 command_id。
type CollabMeetArgs struct {
	baseArgs
	Action            string                     `json:"action"`
	TaskID            string                     `json:"task_id"`
	CommandID         string                     `json:"command_id,omitempty"`
	Event             string                     `json:"event,omitempty"`
	TopicID           string                     `json:"topic_id,omitempty"`
	EvidenceRequestID string                     `json:"evidence_request_id,omitempty"`
	Receipt           string                     `json:"receipt,omitempty"`
	Round             int                        `json:"round,omitempty"`
	Resolution        string                     `json:"resolution,omitempty"`
	Assignments       []CollabMeetAssignmentArgs `json:"assignments,omitempty"`
	Samples           []string                   `json:"samples,omitempty"`
	ReviewOwner       string                     `json:"review_owner,omitempty"`
}

// CollabMeetAssignmentArgs 是 resolve 的一条分工：position_id 必须是议题席位的岗位标识，work 是回到原任务的工作说明。
type CollabMeetAssignmentArgs struct {
	PositionID string `json:"position_id"`
	Work       string `json:"work"`
}

// CollabMeetRuleHitOut 是议题命中的一个条款：规则种类、条款修订与它要求的召开级别。
type CollabMeetRuleHitOut struct {
	Kind        string `json:"kind"`
	Revision    string `json:"revision"`
	Requirement string `json:"requirement"`
}

// CollabMeetSeatOut 是议题中的一个席位。席位按岗位定义生成，与同一岗位的实例数无关。
type CollabMeetSeatOut struct {
	PositionID       string `json:"position_id"`
	PositionRevision string `json:"position_revision"`
	Required         bool   `json:"required"`
}

// CollabMeetReportOut 是归并到该议题的一次报告；source 是提出报告的原任务。
type CollabMeetReportOut struct {
	CommandNo string `json:"command_no"`
	Source    string `json:"source"`
}

// CollabMeetRequestOut 是一条仍待岗位举证的必要意见。必需岗位没有在线实例时请求同样保留。
type CollabMeetRequestOut struct {
	ID               string `json:"id"`
	PositionID       string `json:"position_id"`
	PositionRevision string `json:"position_revision"`
	Round            int    `json:"round"`
}

// CollabMeetThemeOut 是议题的 5W3H 主旨。内容取自原任务在看板上的目标、当前阶段与限定事件，
// 取不到的维度留空，不编造。
type CollabMeetThemeOut struct {
	Why          string `json:"why,omitempty"`
	WhatGoal     string `json:"what_goal,omitempty"`
	WhatCriteria string `json:"what_criteria,omitempty"`
	Who          string `json:"who,omitempty"`
	When         string `json:"when,omitempty"`
	Where        string `json:"where,omitempty"`
	How          string `json:"how,omitempty"`
	HowMuch      string `json:"how_much,omitempty"`
	HowMany      string `json:"how_many,omitempty"`
	Verify       string `json:"verify,omitempty"`
}

// CollabMeetAssignmentOut 是已确认纪要中的一条分工：岗位与工作说明按结案时记录的内容转写。
type CollabMeetAssignmentOut struct {
	PositionID string `json:"position_id"`
	Work       string `json:"work"`
}

// CollabMeetActionItemOut 是结案后回到原任务的待办，只用于追踪：不派工、不批准，也不代替验收或独立复查。
// id、task_id、position_id 与 work 取自结案结果给出的待办标识、原任务、岗位与工作，不另行推算。
type CollabMeetActionItemOut struct {
	ID         string `json:"id"`
	TaskID     string `json:"task_id"`
	PositionID string `json:"position_id"`
	Work       string `json:"work"`
}

// CollabMeetTopicOut 是一个开工会议题的投影。goal_revision 是议题绑定的目标规格修订，
// rule_hits、seats、reports、assignments、verification_samples 与 action_items 在没有记录时为空数组。
// resolution、assignments、verification_samples 与 review_owner 是议题结案时确认的纪要、分工、核验样本
// 与复查负责人，未结案时为空；action_items 是结案结果记回原任务的待办，未结案时为空数组。
type CollabMeetTopicOut struct {
	ID                  string                    `json:"id"`
	TaskID              string                    `json:"task_id"`
	GoalID              string                    `json:"goal_id"`
	GoalRevision        string                    `json:"goal_revision"`
	Stage               string                    `json:"stage"`
	Object              string                    `json:"object"`
	Question            string                    `json:"question"`
	Event               string                    `json:"event"`
	Theme               CollabMeetThemeOut        `json:"theme"`
	Decision            string                    `json:"decision"`
	Round               int                       `json:"round"`
	RuleHits            []CollabMeetRuleHitOut    `json:"rule_hits"`
	Seats               []CollabMeetSeatOut       `json:"seats"`
	Reports             []CollabMeetReportOut     `json:"reports"`
	PendingRequests     []CollabMeetRequestOut    `json:"pending_requests"`
	Resolved            bool                      `json:"resolved"`
	Resolution          string                    `json:"resolution"`
	Assignments         []CollabMeetAssignmentOut `json:"assignments"`
	VerificationSamples []string                  `json:"verification_samples"`
	ReviewOwner         string                    `json:"review_owner"`
	ActionItems         []CollabMeetActionItemOut `json:"action_items"`
}

// CollabMeetObservationOut 是原任务一次已记录处置的投影，只来自 open 首次处理时留下的观察。
// task_id 是原任务，command_id 与 event 是被处置的命令号与限定事件，processed_at 是后台的实际处置时刻；
// invocation_id 是看板关联记下的原承接标识，linked_at 是看板关联记下的原事件时刻，两者取不到时省略，
// 不以处置时刻或其他数据补齐。outcome 是明确记录的结果：not_convened（未开）、pending（条件待定）或
// convened（已开），三者不互相折算；没有观察只表示没有记录，不能读作未开。
// 同一命令再次 open 只返回原回执，不新增观察。
type CollabMeetObservationOut struct {
	CommandID           string   `json:"command_id"`
	Event               string   `json:"event"`
	Outcome             string   `json:"outcome"`
	Decision            string   `json:"decision,omitempty"`
	InvocationID        string   `json:"invocation_id,omitempty"`
	TaskID              string   `json:"task_id"`
	ProcessedAt         string   `json:"processed_at"`
	LinkedAt            string   `json:"linked_at,omitempty"`
	PendingDependencies []string `json:"pending_dependencies,omitempty"`
	TopicID             string   `json:"topic_id,omitempty"`
}

// CollabMeetOut 是 ui.collab.meet 的输出。workspace_id 是后台实际的工作空间标识，
// space_id 与 project_ref 来自与它精确匹配的受信协作配置；task_id、goal_id、goal_revision 与 stage
// 取自真实任务及其在看板上的目标，不取自请求。
//
// open 的结果：decision 是命中规则的召开级别（required、recommended 或 none），convened 表示是否建立了议题，
// 没有匹配规则时两者为 none 与 false 且没有 topic；pending_dependencies 是召开前仍缺的条件，
// topic.pending_requests 是仍待岗位举证的必要意见。outcome 是这次处置的结果：not_convened（未开）、pending（待条件）
// 或 convened（已开），三者不互相折算。replay 为 true 表示同一任务、命令号与输入再次打开，返回了原回执而不是重新处理，
// 未开与待条件的回执同样如此。
// show 的结果：topics 只含当前空间、工程、目标修订、任务与授权代次下的议题，没有时为空数组。
// observations 只含同一绑定与现任代次下本原任务已记录的处置观察，按处置时刻排列，没有时为空数组；
// 它与 topics 各自独立，议题缺席不折算为未开，观察缺席也不折算为任何结果。show 全程只读，不写入账本；
// 读取前后宿主绑定或现任授权已变化（换代、到期或已撤）时拒绝，不返回读取结果。
// 已结案的议题在 topics 中给出已确认纪要、分工、核验样本、复查负责人与结案待办（action_items）。
// opinion 的结果只返回当前已获准议题及其中仍待岗位举证的必要意见（topics 与 topic.pending_requests），
// 不返回回执内容、身份或证据明细。
// resolve 的结果：topic 是按实际议题转写的结案记录，含已确认纪要、分工、核验样本、复查负责人与待办；
// replay 为 true 表示议题此前已按同一纪要结案，这次返回的是原记录而不是重新结案。
// 必要意见仍缺失，或必开会议缺少分工、核验样本与复查负责人时拒绝且不写入，议题的待办保留。
// resolicit 的结果：topic 是实际议题在重征后的投影，round 是当前轮次，pending_requests 是新轮仍待岗位举证的
// 必要意见；旧轮意见只留在账本作历史，不计入待办，也不折算为新轮意见。convened 为 true 表示新轮已开启；
// 宿主未同意或预算未就绪时 convened 为 false，pending_dependencies 给出仍缺的条件，议题与轮次不变。
// replay 为 true 表示同一命令号与同一输入再次重征，这次返回的是原结果而不是再开一轮。
// 议题已结案、岗位没有换版、轮次不符或现任授权已变化时拒绝且不写入。
type CollabMeetOut struct {
	Base
	WorkspaceID   string                 `json:"workspace_id"`
	SpaceID       string                 `json:"space_id"`
	ProjectRef    string                 `json:"project_ref"`
	TaskID        string                 `json:"task_id"`
	GoalID        string                 `json:"goal_id"`
	GoalRevision  string                 `json:"goal_revision"`
	Stage         string                 `json:"stage"`
	Authorization CollabAuthorizationOut `json:"authorization"`
	Action        string                 `json:"action"`

	Event               string                      `json:"event,omitempty"`
	CommandID           string                      `json:"command_id,omitempty"`
	Replay              bool                        `json:"replay,omitempty"`
	Outcome             string                      `json:"outcome,omitempty"`
	Decision            string                      `json:"decision,omitempty"`
	Convened            bool                        `json:"convened,omitempty"`
	PendingDependencies []string                    `json:"pending_dependencies,omitempty"`
	Topic               *CollabMeetTopicOut         `json:"topic,omitempty"`
	Topics              *[]CollabMeetTopicOut       `json:"topics,omitempty"`
	Observations        *[]CollabMeetObservationOut `json:"observations,omitempty"`
}
