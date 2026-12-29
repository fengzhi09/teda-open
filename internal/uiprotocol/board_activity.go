package uiprotocol

// FuncBoardActivity reads the project goal summaries or one goal's evidence page.
const FuncBoardActivity = "ui.board.activity"

type BoardActivityArgs struct {
	Base
	ExpectedBackendInstanceID string `json:"expected_backend_instance_id"`
	ExpectedWorkspaceID       string `json:"expected_workspace_id"`
	GoalID                    string `json:"goal_id,omitempty"`
	GoalRevision              uint64 `json:"goal_revision,omitempty"`
	Cursor                    string `json:"cursor,omitempty"`
	Limit                     int    `json:"limit,omitempty"`
}

type BoardActivityOut struct {
	Base
	WorkspaceID string              `json:"workspace_id"`
	Goals       []BoardActivityGoal `json:"goals"`
	NextCursor  string              `json:"next_cursor,omitempty"`
}

type BoardActivityGoal struct {
	GoalID           string                  `json:"goal_id"`
	Revision         uint64                  `json:"revision"`
	SpecRevision     uint64                  `json:"spec_revision"`
	ObjectivePreview string                  `json:"objective_preview,omitempty"`
	Title            string                  `json:"title"`
	Status           string                  `json:"status"`
	StatusLabel      string                  `json:"status_label"`
	Lane             string                  `json:"lane"`
	NextStep         string                  `json:"next_step,omitempty"`
	CurrentAction    string                  `json:"current_action,omitempty"`
	Failed           bool                    `json:"failed,omitempty"`
	PendingCount     int                     `json:"pending_count,omitempty"`
	Facts            []BoardActivityFact     `json:"facts,omitempty"`
	Evidence         []BoardActivityEvidence `json:"evidence,omitempty"`
}

type BoardActivityFact struct {
	Key     string `json:"key"`
	Label   string `json:"label"`
	Value   string `json:"value"`
	Source  string `json:"source"`
	Version string `json:"version"`
}

type BoardActivityEvidence struct {
	Layer          string `json:"layer"`
	Kind           string `json:"kind"`
	Label          string `json:"label"`
	Status         string `json:"status"`
	Summary        string `json:"summary,omitempty"`
	Source         string `json:"source"`
	Version        string `json:"version"`
	TaskID         string `json:"task_id,omitempty"`
	RunID          string `json:"run_id,omitempty"`
	DelegationID   string `json:"delegation_id,omitempty"`
	SpecRevision   uint64 `json:"spec_revision,omitempty"`
	CandidateID    string `json:"candidate_id,omitempty"`
	PatchDigest    string `json:"patch_digest,omitempty"`
	SnapshotDigest string `json:"snapshot_digest,omitempty"`
	Ref            string `json:"ref,omitempty"`
	Historical     bool   `json:"historical,omitempty"`
}

// MatchesBoardActivity verifies the correlation fields before an intermediary uses a response.
func MatchesBoardActivity(out BoardActivityOut, args BoardActivityArgs) bool {
	if out.APIVersion != args.APIVersion || out.RequestID != args.RequestID ||
		out.InstanceID != args.ExpectedBackendInstanceID || out.WorkspaceID != args.ExpectedWorkspaceID || out.Goals == nil {
		return false
	}
	return args.GoalID == "" || (len(out.Goals) == 1 && out.Goals[0].GoalID == args.GoalID && out.Goals[0].Revision == args.GoalRevision)
}
