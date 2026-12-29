package uiprotocol

const FuncGoalsPlanResume = "ui.goals.plan.resume"

type GoalsPlanResumeArgs struct {
	baseArgs
	ExpectedBackendInstanceID string `json:"expected_backend_instance_id"`
	GoalID                    string `json:"goal_id"`
	QuestionID                string `json:"question_id"`
	QuestionRevision          uint64 `json:"question_revision"`
}

type GoalPlanWait struct {
	OriginalRevision uint64 `json:"original_revision"`
	DomainID         string `json:"domain_id"`
	DelegationID     string `json:"delegation_id"`
	WaitPoint        string `json:"wait_point"`
}

type GoalPlanReply struct {
	Text       string        `json:"text,omitempty"`
	Options    []BoardOption `json:"options,omitempty"`
	CustomText string        `json:"custom_text,omitempty"`
}

type GoalsPlanResumeOut struct {
	Base
	GoalID           string                    `json:"goal_id"`
	GoalRevision     uint64                    `json:"goal_revision"`
	SpecRevision     uint64                    `json:"spec_revision"`
	QuestionID       string                    `json:"question_id"`
	QuestionRevision uint64                    `json:"question_revision"`
	Wait             GoalPlanWait              `json:"wait"`
	Workspace        *WorkspaceIdentityOut     `json:"workspace,omitempty"`
	Goal             GoalStartDraft            `json:"goal"`
	RequiredChecks   []BoardRequiredCheck      `json:"required_checks,omitempty"`
	Workflow         map[string]any            `json:"workflow,omitempty"`
	PlanDigest       string                    `json:"plan_digest"`
	Question         string                    `json:"question"`
	Answer           GoalPlanReply             `json:"answer"`
	SuiteID          string                    `json:"suite_id"`
	SuiteRevision    string                    `json:"suite_revision"`
	Suggestion       *SuiteSuggestion          `json:"suggestion,omitempty"`
	Execution        *GoalsPreviewExecutionOut `json:"execution,omitempty"`
	ConsumedAt       string                    `json:"consumed_at"`
	ResumedAt        string                    `json:"resumed_at"`
	Replayed         bool                      `json:"replayed"`
}
