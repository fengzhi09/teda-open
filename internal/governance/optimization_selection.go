package governance

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"time"

	"teda/internal/filelock"
	"teda/internal/resource"
	"teda/internal/uiprotocol"
)

const (
	optimizationFile     = "selections.json"
	maxOptimizationBytes = 4 << 20
)

var ErrOptimizationConflict = errors.New("governance: optimization selection or command changed")
var ErrOptimizationAccess = errors.New("governance: optimization selection access expired")

// OptimizationEvidence is the private input reference for independent comparison.
type OptimizationEvidence struct {
	WorkspaceID    string               `json:"workspace_id"`
	WorkspaceRef   string               `json:"workspace_ref"`
	ProjectBinding string               `json:"project_binding"`
	GoalID         string               `json:"goal_id"`
	SpecRevision   uint64               `json:"spec_revision"`
	Source         SourceVersion        `json:"source"`
	SuiteTarget    resource.SuiteTarget `json:"suite_target,omitzero"`
	SuiteGrant     string               `json:"suite_grant"`
	ReleaseRef     string               `json:"release_ref"`
	ProfileDigest  string               `json:"profile_digest"`
	VerifierDigest string               `json:"verifier_digest"`
	BaselineDigest string               `json:"baseline_digest,omitempty"`
	PlanDigest     string               `json:"plan_digest,omitempty"`
	SnapshotDigest string               `json:"snapshot_digest,omitempty"`
	PatchDigest    string               `json:"patch_digest,omitempty"`
	Signal         OptimizationSignal   `json:"signal"`
}

type SelectedOptimization struct {
	Selection uiprotocol.OptimizationSelection `json:"selection"`
	Evidence  OptimizationEvidence             `json:"evidence"`
	Actor     string                           `json:"actor"`
}

type optimizationSelections struct {
	Commands   map[string]string               `json:"commands"`
	Selections map[string]SelectedOptimization `json:"selections"`
}

func optimizationSelectionID(point uiprotocol.OptimizationOpportunity) string {
	return Digest([]byte(point.ID + ":" + point.EvidenceDigest))
}

func (s Store) SelectOptimization(ctx context.Context, commandID string, selection SelectedOptimization, admit func() bool) (SelectedOptimization, error) {
	lock, err := filelock.AcquireExclusive(ctx, filepath.Join(s.dir, "selections.lock"))
	if err != nil {
		return SelectedOptimization{}, err
	}
	defer lock.Close()
	if admit == nil || !admit() {
		return SelectedOptimization{}, ErrOptimizationAccess
	}
	state, err := s.readOptimizationSelections()
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return SelectedOptimization{}, err
	}
	id := optimizationSelectionID(selection.Selection.Opportunity)
	command := Digest([]byte(commandID))
	if recorded, ok := state.Commands[command]; ok {
		prior, exists := state.Selections[recorded]
		if !exists || recorded != id || prior.Selection.GoalRevision != selection.Selection.GoalRevision {
			return SelectedOptimization{}, ErrOptimizationConflict
		}
		return prior, nil
	}
	if prior, ok := state.Selections[id]; ok {
		if prior.Selection.GoalRevision != selection.Selection.GoalRevision {
			return SelectedOptimization{}, ErrOptimizationConflict
		}
		selection = prior
	} else {
		selection.Selection.ID = id
		selection.Selection.SelectedAt = time.Now().UTC()
		state.Selections[id] = selection
	}
	state.Commands[command] = id
	raw, err := json.Marshal(state)
	if err != nil || len(raw) > maxOptimizationBytes {
		return SelectedOptimization{}, errors.New("治理选取记录超过本地存储上限或格式无效")
	}
	if err := ctx.Err(); err != nil {
		return SelectedOptimization{}, err
	}
	if !admit() {
		return SelectedOptimization{}, ErrOptimizationAccess
	}
	if err := s.write(optimizationFile, raw); err != nil {
		return SelectedOptimization{}, err
	}
	return selection, nil
}

func (s Store) ReadOptimizationSelection(id string) (SelectedOptimization, error) {
	state, err := s.readOptimizationSelections()
	if err != nil {
		return SelectedOptimization{}, err
	}
	selection, ok := state.Selections[id]
	if !ok {
		return SelectedOptimization{}, os.ErrNotExist
	}
	if !validOptimizationSelection(id, selection) {
		return SelectedOptimization{}, ErrOptimizationConflict
	}
	return selection, nil
}

func validOptimizationSelection(id string, selection SelectedOptimization) bool {
	return selection.Selection.ID == id && optimizationSelectionID(selection.Selection.Opportunity) == id &&
		selection.Actor == "trusted_web" && !selection.Selection.SelectedAt.IsZero()
}

// ListOptimizationSelections reads private receipts for the specified goal.
func (s Store) ListOptimizationSelections(goalID string) ([]SelectedOptimization, error) {
	state, err := s.readOptimizationSelections()
	if err != nil {
		return nil, err
	}
	var selected []SelectedOptimization
	for id, row := range state.Selections {
		if row.Evidence.GoalID != goalID {
			continue
		}
		if !validOptimizationSelection(id, row) {
			return nil, ErrOptimizationConflict
		}
		selected = append(selected, row)
	}
	slices.SortFunc(selected, func(a, b SelectedOptimization) int {
		return cmp.Or(b.Selection.SelectedAt.Compare(a.Selection.SelectedAt), cmp.Compare(a.Selection.ID, b.Selection.ID))
	})
	return selected, nil
}

func (s Store) readOptimizationSelections() (optimizationSelections, error) {
	state := optimizationSelections{Commands: map[string]string{}, Selections: map[string]SelectedOptimization{}}
	path := filepath.Join(s.dir, optimizationFile)
	info, err := os.Lstat(path)
	if err != nil {
		return state, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 || info.Size() > maxOptimizationBytes {
		return state, errors.New("治理选取记录必须为有界私有文件")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return state, err
	}
	if err := json.Unmarshal(raw, &state); err != nil || state.Commands == nil || state.Selections == nil {
		return state, errors.New("治理选取记录格式无效")
	}
	return state, nil
}
