package goalbook

import (
	"fmt"
	"slices"
	"strconv"
	"time"
)

const maintenanceScopeRef = "sop_maintenance_scope"

// EnsureMaintenanceInput identifies one authorized originating goal and checked coverage snapshot.
type EnsureMaintenanceInput struct {
	CommandMeta
	WorkspaceID string
	GoalID      string
	DraftID     string
	Evidence    string
	Title       string
}

// EnsureMaintenance records the source and the separate draft in a single goalbook mutation.
func (s *Store) EnsureMaintenance(in EnsureMaintenanceInput) (CommandReceipt, bool, error) {
	if in.CommandID == "" || in.ExpectedRevision == 0 || in.GoalID == "" || in.GoalID == in.DraftID ||
		in.WorkspaceID == "" || in.DraftID == "" || !validOptionalID(in.DraftID) || in.Evidence == "" || in.Title == "" {
		return CommandReceipt{}, false, ErrInvalidInput
	}
	created := false
	_, rec, err := mutateEntity(s, in.CommandID, "ensure_maintenance", "goal", true, in, goalMap, func(st *persisted, now time.Time) (string, string, uint64, string, error) {
		source := st.Goals[in.GoalID]
		if source == nil || st.Topics[source.TopicID] == nil {
			return "", "", 0, "", ErrNotFound
		}
		if err := checkExpectedRevision(in.ExpectedRevision, source.Revision, "goal", source.ID); err != nil {
			return "", "", 0, "", err
		}
		if source.Status != GoalActive || source.Suite != nil || slices.ContainsFunc(source.Refs, func(ref ResourceRef) bool { return ref.Kind == maintenanceScopeRef }) {
			return "", "", 0, "", ErrConflict
		}
		draftID := in.DraftID
		for seq := 2; ; seq++ {
			draft := st.Goals[draftID]
			if st.Trash[draftID] == nil && (draft == nil || (draft.Status != GoalCompleted && draft.Status != GoalCanceled)) {
				break
			}
			draftID = in.DraftID + "-" + strconv.Itoa(seq)
		}
		scope := ResourceRef{Kind: maintenanceScopeRef, ID: in.DraftID, Source: "goalbook", Scope: in.WorkspaceID}
		origin := ResourceRef{Kind: "sop_maintenance_origin", ID: source.ID, Revision: strconv.FormatUint(source.Revision, 10),
			Digest: in.Evidence, Source: "goalbook", Scope: in.WorkspaceID}
		draft := st.Goals[draftID]
		if draft == nil {
			draft = &Goal{
				ID: draftID, TopicID: source.TopicID, Revision: 1, SpecRevision: 1, Title: in.Title,
				Objective: "从已受理的业务场景取证，拟定标准作业程序草稿并等待核对。",
				Status:    GoalDraft, Refs: []ResourceRef{scope, origin}, CreatedAt: now, UpdatedAt: now,
				Constraints: []string{"仅在当前授权范围内引用资料。未经业务负责人和独立核验确认，不执行原业务或发布新流程。"},
				Acceptance:  []string{"记录正常、边界和反例场景，并说明权限、预期结果与独立验收证据。"},
			}
			st.trackLifecycle(draftID)
			st.Goals[draftID] = draft
			created = true
			return source.ID, draftID, source.Revision, "已建立流程维护草稿。", nil
		}
		if !slices.Contains(draft.Refs, scope) {
			return "", "", 0, "", fmt.Errorf("%w: maintenance draft identity differs", ErrConflict)
		}
		if !slices.Contains(draft.Refs, origin) {
			draft.Refs = append(draft.Refs, origin)
			draft.Revision++
			draft.UpdatedAt = now
		}
		return source.ID, draftID, source.Revision, "已关联流程维护草稿。", nil
	})
	return rec, created, err
}
