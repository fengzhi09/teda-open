package uiprotocol

const (
	FuncProfessionsRead  = "ui.professions.read"
	FuncProfessionsApply = "ui.professions.apply"
)

// ProfessionArgs only addresses a registered goal. Source is a display name, never a path.
type ProfessionArgs struct {
	MCPID      string `json:"mcp_id,omitempty"`
	MCPBinding string `json:"mcp_binding,omitempty"`
	baseArgs
	ExpectedBackendInstanceID string           `json:"expected_backend_instance_id"`
	ExpectedWorkspaceID       string           `json:"expected_workspace_id"`
	GoalID                    string           `json:"goal_id"`
	CommandID                 string           `json:"command_id,omitempty"`
	Action                    string           `json:"action,omitempty"`
	ExpectedRevision          uint64           `json:"expected_revision,omitempty"`
	Confirmed                 bool             `json:"confirmed,omitempty"`
	PackageID                 string           `json:"package_id,omitempty"`
	SHA256                    string           `json:"sha256,omitempty"`
	Name                      string           `json:"name,omitempty"`
	Source                    string           `json:"source,omitempty"`
	Text                      string           `json:"text,omitempty"`
	Suite                     string           `json:"suite,omitempty"`
	Cases                     []ProfessionCase `json:"cases,omitempty"`
	RunID                     string           `json:"run_id,omitempty"`
}

// ProfessionVersion identifies one immutable role revision.
type ProfessionVersion struct {
	PackageID string `json:"package_id"`
	Name      string `json:"name"`
	Version   uint64 `json:"version"`
	SHA256    string `json:"sha256"`
	Source    string `json:"source"`
	CreatedAt string `json:"created_at"`
}

// ProfessionOut omits imported text unless a specific digest was requested.
type ProfessionOut struct {
	MCP          []ProfessionMCP    `json:"mcp,omitempty"`
	Imported     *ProfessionVersion `json:"imported,omitempty"`
	BindingError string             `json:"binding_error,omitempty"`
	Base
	WorkspaceID string                 `json:"workspace_id"`
	GoalID      string                 `json:"goal_id"`
	Revision    uint64                 `json:"revision"`
	Versions    []ProfessionVersion    `json:"versions"`
	Active      *ProfessionVersion     `json:"active,omitempty"`
	LastUsed    *ProfessionVersion     `json:"last_used,omitempty"`
	Text        string                 `json:"text,omitempty"`
	Model       string                 `json:"model,omitempty"`
	Evaluations []ProfessionEvaluation `json:"evaluations,omitempty"`
}

// ProfessionMCP 是当前目标的只读工具投影。Binding 供确认时核对版本，不是凭据。
type ProfessionMCP struct {
	ID         string                `json:"id"`
	Name       string                `json:"name"`
	SuiteID    string                `json:"suite_id"`
	Profession string                `json:"profession"`
	RoleName   string                `json:"role_name"`
	Status     string                `json:"status"`
	Reason     string                `json:"reason"`
	Tools      []string              `json:"tools"`
	Binding    string                `json:"binding,omitempty"`
	Last       *ProfessionMCPReceipt `json:"last,omitempty"`
}

type ProfessionMCPReceipt struct {
	Status string `json:"status"`
	Tool   string `json:"tool"`
	At     string `json:"at"`
	Reason string `json:"reason"`
}
