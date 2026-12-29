package uiprotocol

import "strings"

// WebProjectRouteRequest carries the original objective to the project's L4 router.
type WebProjectRouteRequest struct {
	InstanceID  string `json:"instance_id"`
	WorkspaceID string `json:"workspace_id"`
	CommandID   string `json:"command_id"`
	Objective   string `json:"objective"`
}

// DecodeWebProjectRouteRequest rejects fields outside the creator routing contract.
func DecodeWebProjectRouteRequest(raw []byte) (WebProjectRouteRequest, error) {
	var out WebProjectRouteRequest
	err := decodeWebStringObject(raw, map[string]*string{
		"instance_id": &out.InstanceID, "workspace_id": &out.WorkspaceID, "objective": &out.Objective, "command_id": &out.CommandID,
	}, "")
	if err != nil || strings.TrimSpace(out.Objective) == "" || len(out.Objective) > TaskGoalMaxBytes || len(out.CommandID) > 160 {
		return WebProjectRouteRequest{}, errWebStringObject
	}
	return out, nil
}
