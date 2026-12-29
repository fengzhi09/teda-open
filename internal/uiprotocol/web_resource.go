package uiprotocol

const (
	WebResourcePath                  = "/web/resource"
	WebResourceMaxBytes        int64 = 256 << 20
	WebResourceInstanceHeader        = "X-TEDA-Instance-ID"
	WebResourceWorkspaceHeader       = "X-TEDA-Workspace-ID"
)

type WebResourceRequest struct {
	InstanceID  string `json:"instance_id"`
	WorkspaceID string `json:"workspace_id"`
	Action      string `json:"action"`
	Target      string `json:"target"`
}

type WebResourceResponse struct {
	InstanceID  string `json:"instance_id"`
	WorkspaceID string `json:"workspace_id"`
	Opened      bool   `json:"opened"`
}

func DecodeWebResourceRequest(raw []byte) (WebResourceRequest, error) {
	var out WebResourceRequest
	err := decodeWebStringObject(raw, map[string]*string{"instance_id": &out.InstanceID, "workspace_id": &out.WorkspaceID, "action": &out.Action, "target": &out.Target}, "")
	if err == nil && out.Action != "read" && out.Action != "open" && out.Action != "browser" {
		err = errWebStringObject
	}
	if len(out.Target) > 8192 {
		err = errWebStringObject
	}
	return out, err
}
