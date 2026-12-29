package uiprotocol

import "encoding/json"

const FuncManagersRead = "ui.managers.read"

type ManagerView string

const (
	ManagerViewMCP ManagerView = "mcp"
	ManagerViewBSP ManagerView = "bsp"
)

type ManagersReadArgs struct {
	APIVersion                string      `json:"api_version"`
	RequestID                 string      `json:"request_id"`
	ExpectedBackendInstanceID string      `json:"expected_backend_instance_id"`
	WorkspaceID               string      `json:"workspace_id"`
	View                      ManagerView `json:"view"`
}

type ManagersReadOut struct {
	Base
	WorkspaceID string        `json:"workspace_id"`
	ObservedAt  string        `json:"observed_at"`
	MCP         *MCPInventory `json:"mcp,omitempty"`
	BSP         *BSPInventory `json:"bsp,omitempty"`
}

type MCPInventory struct {
	Agents    []MCPAgent   `json:"agents"`
	Services  []MCPService `json:"services"`
	Truncated bool         `json:"truncated,omitempty"`
	Note      string       `json:"note,omitempty"`
}

type MCPAgent struct {
	ID        string        `json:"id"`
	Layer     string        `json:"layer"`
	Name      string        `json:"name"`
	State     string        `json:"state"`
	Evidence  string        `json:"evidence"`
	MCPState  MCPAgentState `json:"mcp_state"`
	Tools     []MCPGrant    `json:"tools"`
	GoalID    string        `json:"goal_id,omitempty"`
	TaskID    string        `json:"task_id,omitempty"`
	RunID     string        `json:"run_id,omitempty"`
	AgentRef  string        `json:"agent_ref,omitempty"`
	UpdatedAt string        `json:"updated_at,omitempty"`
}

type MCPAgentState string

const (
	MCPAgentVerified    MCPAgentState = "verified"
	MCPAgentNone        MCPAgentState = "none"
	MCPAgentUnknown     MCPAgentState = "unknown"
	MCPAgentInactive    MCPAgentState = "inactive"
	MCPAgentUnavailable MCPAgentState = "unavailable"
)

type MCPGrant struct {
	ServiceID string `json:"service_id"`
	Name      string `json:"name"`
}

type MCPService struct {
	ID     string    `json:"id"`
	Name   string    `json:"name"`
	Source string    `json:"source"`
	Tools  []MCPTool `json:"tools"`
}

type MCPTool struct {
	Name         string          `json:"name"`
	Title        string          `json:"title,omitempty"`
	Description  string          `json:"description"`
	ReadOnly     *bool           `json:"read_only,omitempty"`
	InputSchema  json.RawMessage `json:"input_schema,omitempty"`
	OutputSchema json.RawMessage `json:"output_schema,omitempty"`
}

// DecodeManagersReadArgs accepts only the exact fields in the web read contract.
func DecodeManagersReadArgs(raw []byte) (ManagersReadArgs, error) {
	var out ManagersReadArgs
	fields := map[string]any{
		"api_version": &out.APIVersion, "request_id": &out.RequestID,
		"expected_backend_instance_id": &out.ExpectedBackendInstanceID,
		"workspace_id":                 &out.WorkspaceID, "view": &out.View,
	}
	if err := decodeExactFields(raw, fields); err != nil {
		return out, err
	}
	if out.APIVersion == "" || out.RequestID == "" || len(out.RequestID) > 64 ||
		out.ExpectedBackendInstanceID == "" || out.WorkspaceID == "" ||
		(out.View != ManagerViewMCP && out.View != ManagerViewBSP) {
		return out, errReadFields
	}
	return out, nil
}
