package runmodel

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
)

// DispatchID identifies one delegation within a managed run.
type DispatchID string

// ToolCallID identifies one native call in its delegated session.
type ToolCallID string

// DispatchFor returns the same business reference for the original delegation and its lookups.
func DispatchFor(task TaskID, run RunID, phase string) DispatchID {
	if phase != "plan" {
		phase = "execute"
	}
	return DispatchID("dispatch-" + referenceDigest(string(task), string(run), phase))
}

// ToolReceipt is an observed native tool event. Native IDs and tool input stay at the adapter.
type ToolReceipt struct {
	Dispatch DispatchID `json:"dispatch_id"`
	Call     ToolCallID `json:"call_id,omitempty"`
	Session  string     `json:"session_ref"`
	Status   ToolStatus `json:"status"`
}

type ToolStatus string

const (
	ToolReferenced ToolStatus = "referenced"
	ToolStarted    ToolStatus = "started"
	ToolCompleted  ToolStatus = "completed"
	ToolFailed     ToolStatus = "failed"
	ToolMissingID  ToolStatus = "missing_id"
	ToolOrphaned   ToolStatus = "orphaned"
	ToolConflict   ToolStatus = "conflict"
)

// NewToolReceipt uses the full protocol IDs and only exposes scoped opaque references.
func NewToolReceipt(spec RunSpec, phase, session, nativeID string) ToolReceipt {
	dispatch := DispatchFor(spec.Task, spec.Run, phase)
	scope := referenceDigest(spec.Spec.Workspace.Root, string(dispatch), session)
	r := ToolReceipt{Dispatch: dispatch, Session: "session-" + scope, Status: ToolMissingID}
	if nativeID != "" {
		r.Call = ToolCallID("call-" + referenceDigest(scope, nativeID))
		r.Status = ToolReferenced
	}
	return r
}

func (r ToolReceipt) ValidFor(task TaskID, run RunID, phase string) bool {
	if r.Dispatch != DispatchFor(task, run, phase) || !validReceiptRef(r.Session, "session-") {
		return false
	}
	if r.Status == ToolMissingID {
		return r.Call == ""
	}
	return validReceiptRef(string(r.Call), "call-") &&
		oneOf(r.Status, ToolReferenced, ToolStarted, ToolCompleted, ToolFailed, ToolOrphaned, ToolConflict)
}

func validReceiptRef(value, prefix string) bool {
	if len(value) != len(prefix)+sha256.Size*2 || value[:len(prefix)] != prefix {
		return false
	}
	_, err := hex.DecodeString(value[len(prefix):])
	return err == nil
}

func referenceDigest(parts ...string) string {
	h := sha256.New()
	var size [8]byte
	for _, part := range parts {
		binary.BigEndian.PutUint64(size[:], uint64(len(part)))
		h.Write(size[:])
		h.Write([]byte(part))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// DispatchReceipt records what the native executor confirmed for one delegation.
type DispatchReceipt struct {
	ID     DispatchID     `json:"dispatch_id"`
	Status DispatchStatus `json:"status"`
}

type DispatchStatus string

const (
	DispatchAccepted DispatchStatus = "accepted"
	DispatchReported DispatchStatus = "reported"
	DispatchUnknown  DispatchStatus = "unknown"
)
