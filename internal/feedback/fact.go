// Package feedback stores private feedback receipts produced by the trusted host.
package feedback

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"
)

var (
	ErrInvalid  = errors.New("feedback: invalid fact or configuration")
	ErrConflict = errors.New("feedback: conflicting receipt")
	ErrDenied   = errors.New("feedback: access denied")
)

type Action string

const (
	Read  Action = "read"
	Write Action = "write"
)

type Scope struct {
	WorkspaceID, ProjectID, PermissionScope, ScorerVersion string
}

// Config is supplied by the host. Authorize must check current permissions on every call.
// IDs and labels in facts must come from trusted structured metadata or opaque host-generated IDs.
type Config struct {
	PrivateDir string
	Scope      Scope
	Authorize  func(context.Context, Scope, Action) error
}

type Fact struct {
	EventID, EvidenceID string
	At                  time.Time
	Handling            *Handling
	Decision            *Decision
	Ask                 *Ask
	Transfer            *Transfer
	Disposition         *Disposition
	Delegation          *Delegation
}

type Handling struct {
	ID, IssueID, TaskID, RunID, Layer, ActorID, ActorVersion, GoalRevision string
	BSPID, BSPRevision, Industry, Profession, Category                     string
	UserDecision                                                           bool
}

type Decision struct {
	HandlingID, PointID, Type string
	Order                     int
	Score                     *float64
}

type Ask struct {
	HandlingID, Tool, TargetRef, CommandID, Phase string
	SourceProof                                   string `json:",omitempty"`
}

// AskSourceProof binds a gateway receipt to the expected version of its source handling.
func AskSourceProof(handlingID, taskID, actorID, actorVersion, goalRevision string) string {
	encoded, _ := json.Marshal([5]string{handlingID, taskID, actorID, actorVersion, goalRevision})
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

type Transfer struct {
	FromID     string
	Receiver   Handling
	LocalOffer *LocalHandoffOffer `json:",omitempty"`
}

// LocalHandoffOffer preserves the validated delivery and remaining work budget.
type LocalHandoffOffer struct {
	CommandID, TargetRef, PermissionScope, OfferDigest string
	RemainingSteps                                     int
}

type Disposition struct {
	HandlingID, Outcome string
}

type Delegation struct {
	TaskID, RunID, FromLayer, ToLayer, FromID, ToID        string
	BSPID, BSPRevision, Industry, Profession, ActorVersion string
}

type ExportOptions struct {
	Batch    string
	Location *time.Location
}

type CSV struct {
	Points, Asks, Updates, Links []byte
	// UnprojectedDelegations counts receipts outside the input format's date or grouping catalog.
	UnprojectedDelegations int
}
