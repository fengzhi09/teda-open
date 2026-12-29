package roleprompt

import (
	"context"
	"errors"
	"os"
)

// Coding roles are the only roles with a run-scoped binding.
const (
	CodingPlan    = "coding-plan"
	CodingExecute = "coding-execute"

	markdownVersion = "markdown@1"
	builtinVersion  = "builtin@1"
)

// ErrCodingSnapshotUnavailable is safe to publish without storage details.
var ErrCodingSnapshotUnavailable = errors.New("编程提示词原快照待核对")

// Revision identifies the managed guide by format version and original byte digest.
// The builtin revision identifies the absence of an administrator guide.
type Revision struct {
	Version string `json:"version"`
	SHA256  string `json:"sha256"`
}

// CodingBinding is the public metadata for the two guides fixed to one run.
type CodingBinding struct {
	Plan    Revision `json:"coding-plan"`
	Execute Revision `json:"coding-execute"`
}

// CodingSnapshot holds private guide text.
type CodingSnapshot struct {
	plan    string
	execute string
}

var builtinRevision = Revision{
	Version: builtinVersion,
	SHA256:  newSnapshot("", "").SHA256,
}

// CurrentCodingBinding reads both revisions from the same trusted activation.
func CurrentCodingBinding() CodingBinding {
	active := activeGuides.Load()
	if active == nil {
		return CodingBinding{Plan: builtinRevision, Execute: builtinRevision}
	}
	return CodingBinding{
		Plan:    Revision{Version: markdownVersion, SHA256: active.guides[CodingPlan].SHA256},
		Execute: Revision{Version: markdownVersion, SHA256: active.guides[CodingExecute].SHA256},
	}
}

// RestoreCoding resolves only the fixed revisions through the host's trusted directory.
// A nil binding represents an older run whose effective guides are unknown.
func RestoreCoding(binding *CodingBinding) (CodingSnapshot, error) {
	if binding == nil || binding.Plan.Version != binding.Execute.Version {
		return CodingSnapshot{}, ErrCodingSnapshotUnavailable
	}
	active := activeGuides.Load()
	plan, ok := restoreGuide(active, CodingPlan, binding.Plan)
	if !ok {
		return CodingSnapshot{}, ErrCodingSnapshotUnavailable
	}
	execute, ok := restoreGuide(active, CodingExecute, binding.Execute)
	if !ok {
		return CodingSnapshot{}, ErrCodingSnapshotUnavailable
	}
	return CodingSnapshot{plan: plan, execute: execute}, nil
}

func restoreGuide(active *activeSnapshot, role string, revision Revision) (string, bool) {
	if revision == builtinRevision {
		return "", true
	}
	if active == nil || revision.Version != markdownVersion || len(revision.SHA256) != 64 {
		return "", false
	}
	if current := active.guides[role]; current.SHA256 == revision.SHA256 {
		return current.Text, true
	}
	// Direct changes to the configured directory may not have a saved history.
	info, err := os.Lstat(active.dir)
	if err != nil || !info.IsDir() {
		return "", false
	}
	matches := func(s Snapshot) bool {
		return s.SHA256 == revision.SHA256 && Validate(s.Text) == nil
	}
	if current, err := Load(active.dir, role); err == nil && matches(current) {
		return current.Text, true
	}
	history, err := History(active.dir, role)
	if err == nil {
		for _, saved := range history {
			if matches(saved) {
				return saved.Text, true
			}
		}
	}
	return "", false
}

type codingSnapshotKey struct{}

// Bind passes verified private text to the run's prompt renderers.
func (s CodingSnapshot) Bind(ctx context.Context) context.Context {
	return context.WithValue(ctx, codingSnapshotKey{}, s)
}

// WithCodingGuide combines a run's guide with the current fixed host contract.
// Direct callers outside a managed run retain the startup configuration.
func WithCodingGuide(ctx context.Context, role, builtIn string) string {
	snapshot, ok := ctx.Value(codingSnapshotKey{}).(CodingSnapshot)
	if !ok {
		return WithGuide(role, builtIn)
	}
	switch role {
	case CodingPlan:
		return withGuide(snapshot.plan, builtIn)
	case CodingExecute:
		return withGuide(snapshot.execute, builtIn)
	default:
		return builtIn
	}
}
