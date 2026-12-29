package uiprotocol

import "slices"

const (
	FuncExperienceList      = "ui.experience.list"
	FuncExperienceExtract   = "ui.experience.extract"
	FuncExperienceAuthorize = "ui.experience.authorize"
	FuncExperienceRevoke    = "ui.experience.revoke"
)

const (
	ExperienceScopePrivate     = "private"
	ExperienceStatusCandidate  = "candidate"
	ExperienceStatusAuthorized = "authorized"
	ExperienceStatusRevoked    = "revoked"
	ExperienceWorkspaceGoalID  = "__workspace__"
)

// ExperienceFunctions 是私有经验沉淀、授权、撤权与查询的四个 RPC 函数名。
var ExperienceFunctions = []string{
	FuncExperienceList,
	FuncExperienceExtract,
	FuncExperienceAuthorize,
	FuncExperienceRevoke,
}

func init() {
	for _, name := range ExperienceFunctions {
		if !slices.Contains(SupportedFunctions, name) {
			SupportedFunctions = append(SupportedFunctions, name)
		}
	}
}

// IsExperienceFunction 报告函数名是否属于私有经验入口。
func IsExperienceFunction(name string) bool {
	return slices.Contains(ExperienceFunctions, name)
}

// ExperienceItemOut 是单条私有经验及其对当前查询目标是否生效的投影。
type ExperienceItemOut struct {
	ID                string   `json:"id"`
	WorkspaceID       string   `json:"workspace_id"`
	SourceTaskID      string   `json:"source_task_id"`
	SourceGoalID      string   `json:"source_goal_id"`
	Title             string   `json:"title"`
	Summary           string   `json:"summary"`
	Applicability     []string `json:"applicability"`
	Exclusions        []string `json:"exclusions"`
	Scope             string   `json:"scope"`
	Shared            bool     `json:"shared"`
	Status            string   `json:"status"`
	AuthorizedGoalIDs []string `json:"authorized_goal_ids"`
	VerifiedDigest    string   `json:"verified_digest"`
	CreatedAt         string   `json:"created_at"`
	UpdatedAt         string   `json:"updated_at"`
	ActiveForGoal     bool     `json:"active_for_goal"`
}

// ExperienceListArgs 是 ui.experience.list 的入参；goal_id 为空时按当前单工程默认边界判定 active_for_goal。
type ExperienceListArgs struct {
	baseArgs
	GoalID              string `json:"goal_id,omitempty"`
	WorkspaceID         string `json:"workspace_id,omitempty"`
	ExpectedWorkspaceID string `json:"expected_workspace_id,omitempty"`
}

// ExperienceListOut 返回当前工作区全部私有经验。
type ExperienceListOut struct {
	Base
	GoalID string              `json:"goal_id"`
	Items  []ExperienceItemOut `json:"items"`
}

// ExperienceExtractArgs 是从已通过独立验收的任务抽取私有经验候选的入参。
type ExperienceExtractArgs struct {
	baseArgs
	CommandID                 string `json:"command_id"`
	ExpectedBackendInstanceID string `json:"expected_backend_instance_id"`
	TaskID                    string `json:"task_id"`
	WorkspaceID               string `json:"workspace_id,omitempty"`
	ExpectedWorkspaceID       string `json:"expected_workspace_id,omitempty"`
}

// ExperienceAuthorizeArgs 是显式授权经验给指定目标（或默认 "__workspace__"）的入参。
type ExperienceAuthorizeArgs struct {
	baseArgs
	CommandID                 string `json:"command_id"`
	ExpectedBackendInstanceID string `json:"expected_backend_instance_id"`
	ExperienceID              string `json:"experience_id"`
	GoalID                    string `json:"goal_id,omitempty"`
	WorkspaceID               string `json:"workspace_id,omitempty"`
	ExpectedWorkspaceID       string `json:"expected_workspace_id,omitempty"`
}

// ExperienceRevokeArgs 是撤销经验对指定目标授权的入参。
type ExperienceRevokeArgs struct {
	baseArgs
	CommandID                 string `json:"command_id"`
	ExpectedBackendInstanceID string `json:"expected_backend_instance_id"`
	ExperienceID              string `json:"experience_id"`
	GoalID                    string `json:"goal_id,omitempty"`
	WorkspaceID               string `json:"workspace_id,omitempty"`
	ExpectedWorkspaceID       string `json:"expected_workspace_id,omitempty"`
}

// ExperienceExtractOut 是 ui.experience.extract 的输出。
type ExperienceExtractOut struct {
	Base
	Experience ExperienceItemOut `json:"experience"`
	Replayed   bool              `json:"replayed"`
}

// ExperienceAuthorizeOut 是 ui.experience.authorize 的输出。
type ExperienceAuthorizeOut struct {
	Base
	Experience ExperienceItemOut `json:"experience"`
	Replayed   bool              `json:"replayed"`
}

// ExperienceRevokeOut 是 ui.experience.revoke 的输出。
type ExperienceRevokeOut struct {
	Base
	Experience ExperienceItemOut `json:"experience"`
	Replayed   bool              `json:"replayed"`
}
