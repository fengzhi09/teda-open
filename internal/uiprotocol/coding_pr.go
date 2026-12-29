package uiprotocol

const (
	FuncCodingPRRead  = "ui.coding_pr.read"
	FuncCodingPRApply = "ui.coding_pr.apply"
)

// BSPWorkbench 只描述套件提供的入口。真实业务仍按目标、工程和操作者逐项核权。
type BSPWorkbench struct {
	SuiteID       string `json:"suite_id"`
	SuiteRevision string `json:"suite_revision"`
	Title         string `json:"title"`
	Simulation    bool   `json:"simulation"`
	Live          bool   `json:"live"`
}

// CodingPRArgs 只接受原目标与确认决定，仓库、身份、分支及补丁均由服务端给出。
type CodingPRArgs struct {
	baseArgs
	ExpectedWorkspaceID       string `json:"expected_workspace_id"`
	ExpectedBackendInstanceID string `json:"expected_backend_instance_id"`
	GoalID                    string `json:"goal_id"`
	CommandID                 string `json:"command_id,omitempty"`
	Binding                   string `json:"binding,omitempty"`
	Action                    string `json:"action,omitempty"`
	Comment                   string `json:"comment,omitempty"`
	Confirmed                 bool   `json:"confirmed,omitempty"`
}

// CodingPROut 将独立验收、托管审查与原目标签收分开表达。
type CodingPROut struct {
	Base
	WorkspaceID  string            `json:"workspace_id"`
	GoalID       string            `json:"goal_id"`
	GoalRevision uint64            `json:"goal_revision"`
	SuiteID      string            `json:"suite_id"`
	Title        string            `json:"title"`
	Objective    string            `json:"objective"`
	Acceptance   []string          `json:"acceptance,omitempty"`
	Constraints  []string          `json:"constraints,omitempty"`
	Reason       string            `json:"reason,omitempty"`
	CommandID    string            `json:"command_id,omitempty"`
	Binding      string            `json:"binding,omitempty"`
	Delivery     *CodingPRDelivery `json:"delivery,omitempty"`
	Files        []CodingPRFile    `json:"files,omitempty"`
	Diff         string            `json:"diff,omitempty"`
	Forge        *CodingPRForge    `json:"forge,omitempty"`
}

// CodingPRDelivery 指向本工程已冻结且通过独立验收的确切交付版本。
type CodingPRDelivery struct {
	DeliveryID     string `json:"delivery_id"`
	Version        int    `json:"version"`
	TaskID         string `json:"task_id"`
	RunID          string `json:"run_id"`
	CandidateID    string `json:"candidate_id"`
	PatchDigest    string `json:"patch_digest"`
	ReportDigest   string `json:"report_digest"`
	VerifierDigest string `json:"verifier_digest"`
	Verdict        string `json:"verdict"`
	Summary        string `json:"summary"`
}

// CodingPRFile 是同一份已核验补丁内的文件变更，空文件由 Kind 区分。
type CodingPRFile struct {
	Path   string `json:"path"`
	Kind   string `json:"kind"`
	Before string `json:"before"`
	After  string `json:"after"`
}

// CodingPRForge 仅投影可公开给当前操作者的托管事实，不含连接配置和凭据。
type CodingPRForge struct {
	Status     string   `json:"status"`
	Repository string   `json:"repository"`
	BaseBranch string   `json:"base_branch"`
	HeadBranch string   `json:"head_branch"`
	BaseSHA    string   `json:"base_sha"`
	HeadSHA    string   `json:"head_sha"`
	MergeSHA   string   `json:"merge_sha"`
	URL        string   `json:"url"`
	Actor      string   `json:"actor"`
	Role       string   `json:"role"`
	Author     string   `json:"author"`
	Reviewer   string   `json:"reviewer"`
	Comment    string   `json:"comment"`
	Title      string   `json:"title"`
	Number     int64    `json:"number"`
	Actions    []string `json:"actions"`
	ReviewID   int64    `json:"review_id,omitempty"`
}
