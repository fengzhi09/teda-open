package uiprotocol

// FuncCollabGet 是本机协作岗位视图。岗位、实例、容量与在线状态来自受信宿主配置和空间账本；
// 请求只能给出可选任务标识，不能指定空间、工程、主机、岗位、代次或心跳。
const FuncCollabGet = "ui.collab.get"

// CollabAuthorizationStatus 的取值：active 表示现任代次仍有效；expired 表示已到期，岗位已移出视图。
const (
	CollabAuthorizationActive  = "active"
	CollabAuthorizationExpired = "expired"
)

// CollabGetArgs 是 ui.collab.get 的入参。task_id 可选：给出时后台先取真实任务，
// 并把视图绑定到该任务所属的登记工程。
type CollabGetArgs struct {
	baseArgs
	TaskID string `json:"task_id,omitempty"`
}

// CollabTaskOut 是视图绑定的原任务及其修订；未给 task_id 时省略。
type CollabTaskOut struct {
	TaskID   string `json:"task_id"`
	Revision uint64 `json:"revision"`
}

// CollabAuthorizationOut 是受信宿主配置中的现任授权代次及其到期时间。
type CollabAuthorizationOut struct {
	Generation uint64 `json:"generation"`
	ExpiresAt  string `json:"expires_at"`
	Status     string `json:"status"`
}

// CollabRoleOut 对应 pool.ListRoles 的一行。ListRoles 只返回已授权岗位，因此不再输出 visible；
// online_instances 与 available_capacity 按宿主记录的绝对到期时刻计算，到期即为零。
type CollabRoleOut struct {
	RoleID            string `json:"role_id"`
	Revision          uint64 `json:"revision"`
	OnlineInstances   int    `json:"online_instances"`
	AvailableCapacity int    `json:"available_capacity"`
}

// CollabGetOut 是 ui.collab.get 的输出。workspace_id 是后台实际的工作空间标识，
// space_id 与 project_ref 来自与它精确匹配的受信协作配置；roles 在没有可用岗位时为空数组。
type CollabGetOut struct {
	Base
	WorkspaceID   string                 `json:"workspace_id"`
	SpaceID       string                 `json:"space_id"`
	ProjectRef    string                 `json:"project_ref"`
	HostID        string                 `json:"host_id"`
	Task          *CollabTaskOut         `json:"task,omitempty"`
	Authorization CollabAuthorizationOut `json:"authorization"`
	Roles         []CollabRoleOut        `json:"roles"`
}

// FuncCollabLocalView 是首次启用的本机协作只读视图。与 ui.collab.get 不同，它不要求宿主先配好 collab.json，
// 也不回放配置或写账本：工程与任务由服务端按受信登记表核对，查看许可由宿主进程在本机用户确认后落盘，
// 岗位只读投影现存账本。请求同样只能给出可选任务标识。
const FuncCollabLocalView = "ui.collab.local_view"

// 查看许可状态的取值。
const (
	// CollabPermissionValid 表示许可有效且仍绑定当前登记身份与任务，输出附带真实观测。
	CollabPermissionValid = "valid"
	// CollabPermissionAbsent 表示尚未开启，需要本机用户明确确认。
	CollabPermissionAbsent = "absent"
	// CollabPermissionExpired 表示许可已到期，重新开启需重新确认。
	CollabPermissionExpired = "expired"
	// CollabPermissionStale 表示许可绑定的登记身份、配置修订或任务已变化，不能复用。
	CollabPermissionStale = "stale"
)

// 观测状态的取值。
const (
	// CollabObservationNone 表示没有可观测的宿主配置或现存账本，roles 为空。
	CollabObservationNone = "none"
	// CollabObservationActive 表示现任授权有效，roles 按现存账本的保存状态与到期时刻投影。
	CollabObservationActive = "active"
	// CollabObservationExpired 表示宿主现任授权已到期，岗位已移出视图。
	CollabObservationExpired = "expired"
)

// CollabLocalViewArgs 是 ui.collab.local_view 的入参。task_id 可选，语义与 ui.collab.get 一致。
type CollabLocalViewArgs struct {
	baseArgs
	TaskID string `json:"task_id,omitempty"`
}

// CollabPermissionOut 是与本次请求对应的查看许可状态；没有许可时 generation 为 0、expires_at 为空。
type CollabPermissionOut struct {
	Status     string `json:"status"`
	Generation uint64 `json:"generation"`
	ExpiresAt  string `json:"expires_at"`
}

// CollabObservationOut 是现存账本的只读投影。reason 说明没有在线或可执行数据的原因，有在线实例时为空；
// roles 沿用 ui.collab.get 的行结构，任何在线数与容量都来自未到期的保存心跳。
type CollabObservationOut struct {
	Status        string                 `json:"status"`
	Reason        string                 `json:"reason"`
	SpaceID       string                 `json:"space_id,omitempty"`
	HostID        string                 `json:"host_id,omitempty"`
	Authorization CollabAuthorizationOut `json:"authorization"`
	Roles         []CollabRoleOut        `json:"roles"`
}

// CollabLocalViewOut 是 ui.collab.local_view 的输出。workspace_id、project_ref、project_label 与 config_revision
// 是后台核对的归一登记身份，查看许可必须与它精确一致；只有许可有效时才附带 observation。
type CollabLocalViewOut struct {
	Base
	WorkspaceID    string                `json:"workspace_id"`
	ProjectRef     string                `json:"project_ref"`
	ProjectLabel   string                `json:"project_label"`
	ConfigRevision string                `json:"config_revision"`
	Task           *CollabTaskOut        `json:"task,omitempty"`
	Permission     CollabPermissionOut   `json:"permission"`
	Observation    *CollabObservationOut `json:"observation,omitempty"`
}
