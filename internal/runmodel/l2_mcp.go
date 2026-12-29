package runmodel

import (
	"context"
	"encoding/json"
)

// L2MCPProbe observes an exact local run after the caller has authorized project access.
type L2MCPProbe func(context.Context, L2MCPQuery) L2MCPObservation

// L2MCPQuery binds the task and run to the host workspace and current grant epoch.
type L2MCPQuery struct {
	Task        TaskID
	Run         RunID
	WorkspaceID string
	GrantEpoch  uint64
}

// L2MCPState describes the managed gateway for the queried run.
type L2MCPState string

const (
	L2MCPUnknown     L2MCPState = "unknown"     // The local executor cannot establish this runtime state.
	L2MCPNoGateway   L2MCPState = "no_gateway"  // The active native turn has no managed MCP gateway.
	L2MCPAvailable   L2MCPState = "available"   // The active gateway returned a current tool list.
	L2MCPInactive    L2MCPState = "inactive"    // The turn ended, stopped or lost its grant.
	L2MCPUnavailable L2MCPState = "unavailable" // The active gateway could not supply a trustworthy tool list.
)

// L2MCPObservation reports native session evidence separately from the gateway state.
// Only L2MCPAvailable carries the tools currently advertised by the managed gateway.
type L2MCPObservation struct {
	State                 L2MCPState
	NativeSessionObserved bool
	Tools                 []MCPToolDescription
}

// MCPToolDescription contains the public metadata advertised by an authorized tools/list response.
type MCPToolDescription struct {
	Name         string
	Title        string
	Description  string
	InputSchema  json.RawMessage
	OutputSchema json.RawMessage
	ReadOnly     *bool
}
