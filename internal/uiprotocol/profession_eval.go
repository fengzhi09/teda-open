package uiprotocol

// ProfessionCase 独立保存试题与预期。推理请求只能取 Input。
type ProfessionCase struct {
	ID       string `json:"id"`
	Input    string `json:"input"`
	Expected string `json:"expected"`
}

// ProfessionResult 仅返回模型公开作答及宿主判据。用量未回传时不记零。
type ProfessionResult struct {
	Status           string `json:"status"`
	Reason           string `json:"reason,omitempty"`
	Answer           string `json:"answer,omitempty"`
	ElapsedMS        int64  `json:"elapsed_ms"`
	PromptTokens     *int   `json:"prompt_tokens,omitempty"`
	CompletionTokens *int   `json:"completion_tokens,omitempty"`
	TotalTokens      *int   `json:"total_tokens,omitempty"`
}

type ProfessionComparison struct {
	ProfessionCase
	Baseline  *ProfessionResult `json:"baseline,omitempty"`
	Candidate *ProfessionResult `json:"candidate,omitempty"`
	Change    string            `json:"change"`
}

// ProfessionEvaluation 固定每次对照的职业包、题集和模型。进度变化不改变包修订。
type ProfessionEvaluation struct {
	RunID          string                 `json:"run_id"`
	Version        ProfessionVersion      `json:"version"`
	Suite          string                 `json:"suite"`
	SampleSHA256   string                 `json:"sample_sha256"`
	Model          string                 `json:"model"`
	Status         string                 `json:"status"`
	Reason         string                 `json:"reason,omitempty"`
	StartedAt      string                 `json:"started_at"`
	FinishedAt     string                 `json:"finished_at,omitempty"`
	ElapsedMS      int64                  `json:"elapsed_ms"`
	TotalCalls     int                    `json:"total_calls"`
	CompletedCalls int                    `json:"completed_calls"`
	Cases          []ProfessionComparison `json:"cases"`
}
