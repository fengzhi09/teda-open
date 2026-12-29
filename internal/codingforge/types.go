// Package codingforge binds verified coding deliveries to a private, local Gitea repository.
package codingforge

import "errors"

// Exported errors intentionally contain no host, credential, server response or file content.
var (
	ErrUnconfigured = errors.New("当前工程尚未配置代码托管")
	ErrUnavailable  = errors.New("暂时无法核对托管平台，请刷新确认结果后再继续")
	ErrConflict     = errors.New("托管版本或审查状态已变化，请刷新核对后再继续")
	ErrDenied       = errors.New("当前身份、目标或审核状态不允许此操作")
	ErrInvalid      = errors.New("代码托管配置或交付内容无效，请核对后再继续")
)

// Candidate is constructed solely from a locally accepted revision and its
// original source tree. Baseline maps all original file paths to SHA-256.
type Candidate struct {
	Baseline                           map[string]string
	GoalID, TaskID, RunID, CandidateID string
	PatchDigest, VerifierDigest, Title string
	Files                              []File
}

// File contains a verified change. An empty BeforeSHA256 means creation.
type File struct {
	Path, BeforeSHA256 string
	Data               []byte
	Delete, Executable bool
}
type Action struct {
	Kind, BaseSHA, HeadSHA, Comment, CommandID string
	Number, ReviewID                           int64
}
type State struct {
	Status     string   `json:"status"`
	Repository string   `json:"repository"`
	BaseBranch string   `json:"base_branch"`
	HeadBranch string   `json:"head_branch"`
	BaseSHA    string   `json:"base_sha"`
	HeadSHA    string   `json:"head_sha"`
	MergeSHA   string   `json:"merge_sha"`
	URL        string   `json:"url"`
	Actor      string   `json:"actor"`
	Role       string   `json:"role"`
	Author     string   `json:"author"`
	Reviewer   string   `json:"reviewer"`
	Comment    string   `json:"comment"`
	Title      string   `json:"title"`
	Number     int64    `json:"number"`
	Actions    []string `json:"actions"`
	ReviewID   int64    `json:"review_id,omitempty"`
}
