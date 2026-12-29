package uiprotocol

import "strings"

const (
	WebProjectLocationSuggested = "suggested"
	WebProjectLocationSaved     = "saved"
	CodeProjectLocationConflict = "ProjectLocationConflict"
	WebProjectCreationPending   = "pending"
	WebProjectCreationInFlight  = "in_flight"
	WebProjectCreationAttached  = "attached"
	WebProjectCreationUnknown   = "unknown"
)

// WebProjectLocation conveys a display label and a host-issued route reference.
type WebProjectLocation struct {
	State  string `json:"state"`
	Label  string `json:"label"`
	Reason string `json:"reason"`
	Ref    string `json:"ref"`
}

// WebProjectCreateRequest creates one scoped workspace and a goal for this raw objective.
type WebProjectCreateRequest struct {
	InstanceID   string `json:"instance_id"`
	WorkspaceID  string `json:"workspace_id"`
	CommandID    string `json:"command_id"`
	Label        string `json:"label"`
	Objective    string `json:"objective"`
	LocationRef  string `json:"location_ref,omitempty"`
	LocationName string `json:"location_name,omitempty"`
	AdvisorID    string `json:"advisor_id,omitempty"`
}

func DecodeWebProjectCreateRequest(raw []byte) (WebProjectCreateRequest, error) {
	var out WebProjectCreateRequest
	err := decodeWebStringObject(raw, map[string]*string{
		"instance_id": &out.InstanceID, "workspace_id": &out.WorkspaceID, "command_id": &out.CommandID,
		"label": &out.Label, "objective": &out.Objective, "location_ref": &out.LocationRef, "location_name": &out.LocationName,
		"advisor_id": &out.AdvisorID,
	}, "label", "location_ref", "location_name", "advisor_id")
	if err != nil || strings.TrimSpace(out.Objective) == "" || (out.LocationName != "" && out.LocationRef == "") {
		return WebProjectCreateRequest{}, errWebStringObject
	}
	return out, nil
}

// WebProjectCreationStatusRequest addresses one host-frozen creation attempt for the verified session.
type WebProjectCreationStatusRequest struct {
	InstanceID  string `json:"instance_id"`
	WorkspaceID string `json:"workspace_id"`
	CommandID   string `json:"command_id,omitempty"`
}

func DecodeWebProjectCreationStatusRequest(raw []byte) (WebProjectCreationStatusRequest, error) {
	var out WebProjectCreationStatusRequest
	err := decodeWebStringObject(raw, map[string]*string{
		"instance_id": &out.InstanceID, "workspace_id": &out.WorkspaceID, "command_id": &out.CommandID,
	}, "", "command_id")
	if err != nil {
		return WebProjectCreationStatusRequest{}, errWebStringObject
	}
	return out, nil
}

// WebProjectCreationResumeRequest explicitly continues one accepted creation command.
type WebProjectCreationResumeRequest struct {
	InstanceID  string `json:"instance_id"`
	WorkspaceID string `json:"workspace_id"`
	CommandID   string `json:"command_id"`
}

func DecodeWebProjectCreationResumeRequest(raw []byte) (WebProjectCreationResumeRequest, error) {
	var out WebProjectCreationResumeRequest
	err := decodeWebStringObject(raw, map[string]*string{
		"instance_id": &out.InstanceID, "workspace_id": &out.WorkspaceID, "command_id": &out.CommandID,
	}, "")
	if err != nil {
		return WebProjectCreationResumeRequest{}, errWebStringObject
	}
	return out, nil
}

// WebProjectCreationStatus is read-only. Original request fields appear only for the verified original session.
type WebProjectCreationStatus struct {
	CommandID     string `json:"command_id"`
	State         string `json:"state"`
	CanResume     bool   `json:"can_resume"`
	Label         string `json:"label,omitempty"`
	Objective     string `json:"objective,omitempty"`
	AdvisorID     string `json:"advisor_id,omitempty"`
	ProjectID     string `json:"project_id,omitempty"`
	GoalID        string `json:"goal_id,omitempty"`
	PlanCommandID string `json:"plan_command_id,omitempty"`
	PlanState     string `json:"plan_state,omitempty"`
}

type WebProjectCreationStatusOut struct {
	InstanceID  string                     `json:"instance_id"`
	WorkspaceID string                     `json:"workspace_id"`
	Creations   []WebProjectCreationStatus `json:"creations"`
}
