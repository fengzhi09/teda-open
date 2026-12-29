package codingsop

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

type RunStatus string

const (
	StatusPassed         RunStatus = "passed"
	StatusHumanApproved  RunStatus = "human_approved"
	StatusPendingReview  RunStatus = "pending_review"
	StatusNoChangeNeeded RunStatus = "no_change_needed"
	StatusDenied         RunStatus = "denied"
	StatusBlocked        RunStatus = "blocked"
	StatusVerifyFailed   RunStatus = "verify_failed"
	StatusEnvError       RunStatus = "env_error"
	StatusCanceled       RunStatus = "canceled"
	StatusTimedOut       RunStatus = "timed_out"
)

type CheckStatus string

const (
	CheckStatusPass          CheckStatus = "pass"
	CheckStatusHumanApproved CheckStatus = "human_approved"
	CheckStatusPendingReview CheckStatus = "pending_review"
	CheckStatusFail          CheckStatus = "fail"
	CheckStatusBlocked       CheckStatus = "blocked"
	CheckStatusEnvError      CheckStatus = "env_error"
)

type BaselineStatus string

const (
	BaselineFailedAsExpected BaselineStatus = "failed_as_expected"
	BaselineAlreadySatisfied BaselineStatus = "already_satisfied"
	BaselineFailureMismatch  BaselineStatus = "failure_mismatch"
	BaselineEnvError         BaselineStatus = "env_error"
)

type GoalBrief struct {
	GoalRevision string   `json:"goal_revision"`
	Title        string   `json:"title"`
	Behavior     string   `json:"behavior"`
	Exclusions   []string `json:"exclusions,omitempty"`
	AllowedPaths []string `json:"allowed_paths"`
	AnswerRefs   []string `json:"answer_refs,omitempty"`
}

type VerifierRef struct {
	ID      string `json:"id"`
	Version string `json:"version"`
	Trusted bool   `json:"trusted"`
}

func validateVerifier(v VerifierRef) error {
	if !v.Trusted || hasBlank(v.ID, v.Version) {
		return fmt.Errorf("verifier is missing or untrusted")
	}
	return nil
}

type RunRequest struct {
	RunID        string      `json:"run_id"`
	ReleaseRef   string      `json:"release_ref"`
	WorkspaceRef string      `json:"workspace_ref"`
	SourceRefs   []string    `json:"source_refs,omitempty"`
	Goal         GoalBrief   `json:"goal"`
	Verifier     VerifierRef `json:"verifier"`
}

type FileSummary struct {
	Path    string `json:"path"`
	SHA256  string `json:"sha256"`
	Bytes   int    `json:"bytes"`
	Excerpt string `json:"excerpt,omitempty"`
}

type BaselineSnapshot struct {
	WorkspaceRef string            `json:"workspace_ref"`
	Digest       string            `json:"digest"`
	Files        map[string]string `json:"files"`
	Summaries    []FileSummary     `json:"summaries"`
}

type RuleItem struct {
	ID     string `json:"id"`
	Source string `json:"source"`
	Text   string `json:"text"`
}

type RuleSnapshot struct {
	Digest string     `json:"digest"`
	Items  []RuleItem `json:"items"`
}

// PlanProposal 表示仅具建议效力、已通过结构校验的改动计划。
type PlanProposal struct {
	PromptVersion string       `json:"prompt_version"`
	AdvisoryOnly  bool         `json:"advisory_only"`
	PlanDigest    string       `json:"plan_digest"`
	Plan          PlanResponse `json:"plan"`
}

type ApprovalRequest struct {
	RunID          string       `json:"run_id"`
	Goal           GoalBrief    `json:"goal"`
	BaselineDigest string       `json:"baseline_digest"`
	WorkspaceRef   string       `json:"workspace_ref"`
	Plan           PlanProposal `json:"plan"`
	Verifier       VerifierRef  `json:"verifier"`
}

type ApprovalDecision struct {
	Approved             bool          `json:"approved"`
	Approver             string        `json:"approver"`
	Reason               string        `json:"reason,omitempty"`
	TTL                  time.Duration `json:"ttl,omitempty"`
	ExpiresAt            time.Time     `json:"expires_at,omitempty"`
	NoAdditionalDeadline bool          `json:"-"`
}

// ChangeGrant 绑定本次运行、目标修订、工作区、基线、获准计划路径、验收器与有效期。
type ChangeGrant struct {
	GrantID              string      `json:"grant_id"`
	RunID                string      `json:"run_id"`
	GoalRevision         string      `json:"goal_revision"`
	WorkspaceRef         string      `json:"workspace_ref"`
	BaselineDigest       string      `json:"baseline_digest"`
	PlanDigest           string      `json:"plan_digest"`
	AllowedPaths         []string    `json:"allowed_paths"`
	Verifier             VerifierRef `json:"verifier"`
	Approver             string      `json:"approver"`
	IssuedAt             time.Time   `json:"issued_at"`
	ExpiresAt            time.Time   `json:"expires_at"`
	Approved             bool        `json:"approved"`
	noAdditionalDeadline bool
}

// IsValidAt 校验授权在 now 时刻是否有效；当前时间等于或晚于 ExpiresAt 均视为过期。
func (g ChangeGrant) IsValidAt(now time.Time) error {
	if !g.Approved {
		return fmt.Errorf("grant %q is not approved", g.GrantID)
	}
	if hasBlank(g.GrantID, g.RunID, g.GoalRevision, g.WorkspaceRef, g.BaselineDigest, g.PlanDigest, g.Approver) {
		return fmt.Errorf("grant %q is missing required binding fields", g.GrantID)
	}
	if err := validateVerifier(g.Verifier); err != nil {
		return fmt.Errorf("grant %q: %w", g.GrantID, err)
	}
	if _, err := normalizePathSet(g.AllowedPaths, true); err != nil {
		return fmt.Errorf("grant %q allowed_paths invalid: %w", g.GrantID, err)
	}
	if g.ExpiresAt.IsZero() && !g.noAdditionalDeadline {
		return fmt.Errorf("grant %q has no expiration", g.GrantID)
	}
	if !g.IssuedAt.IsZero() && now.Before(g.IssuedAt) {
		return fmt.Errorf("grant %q is not active until %s", g.GrantID, g.IssuedAt.Format(time.RFC3339))
	}
	if !g.ExpiresAt.IsZero() && !now.Before(g.ExpiresAt) {
		return fmt.Errorf("grant %q expired at %s", g.GrantID, g.ExpiresAt.Format(time.RFC3339))
	}
	return nil
}

type BaselineEvidence struct {
	Status       BaselineStatus `json:"status"`
	Summary      string         `json:"summary"`
	FailureMatch bool           `json:"failure_match"`
	Details      []string       `json:"details,omitempty"`
}

type SelfTestReport struct {
	Passed   bool     `json:"passed"`
	Summary  string   `json:"summary"`
	Details  []string `json:"details,omitempty"`
	EnvError bool     `json:"env_error,omitempty"`
}

type ImplementRequest struct {
	Goal     GoalBrief        `json:"goal"`
	Baseline BaselineSnapshot `json:"baseline"`
	Rules    RuleSnapshot     `json:"rules"`
	Plan     PlanProposal     `json:"plan"`
	Grant    ChangeGrant      `json:"grant"`
	Before   BaselineEvidence `json:"before"`
}

type ImplementResult struct {
	CandidateFiles map[string]string `json:"candidate_files"`
	SelfTest       SelfTestReport    `json:"self_test"`
}

type FreezeRequest struct {
	RunID      string            `json:"run_id"`
	ReleaseRef string            `json:"release_ref"`
	Goal       GoalBrief         `json:"goal"`
	Baseline   BaselineSnapshot  `json:"baseline"`
	Candidate  map[string]string `json:"candidate"`
	SelfTest   SelfTestReport    `json:"self_test"`
	Grant      ChangeGrant       `json:"grant"`
	Verifier   VerifierRef       `json:"verifier"`
}

// ReviewablePatch 为冻结后的可审查补丁产物，附带完整候选文件与多层内容摘要。
type ReviewablePatch struct {
	ArtifactType    string            `json:"artifact_type"`
	RunID           string            `json:"run_id"`
	ReleaseRef      string            `json:"release_ref"`
	GoalRevision    string            `json:"goal_revision"`
	WorkspaceRef    string            `json:"workspace_ref"`
	BaselineDigest  string            `json:"baseline_digest"`
	CandidateDigest string            `json:"candidate_digest"`
	PlanDigest      string            `json:"plan_digest"`
	GrantID         string            `json:"grant_id"`
	Verifier        VerifierRef       `json:"verifier"`
	ChangedPaths    []string          `json:"changed_paths"`
	Patch           string            `json:"patch"`
	PatchDigest     string            `json:"patch_digest"`
	CandidateFiles  map[string]string `json:"candidate_files"`
	ArtifactDigest  string            `json:"artifact_digest"`
	AutoMerged      bool              `json:"auto_merged"`
}

// ComputeArtifactDigest 计算冻结产物元信息与摘要字段的规范 SHA-256。
func (p ReviewablePatch) ComputeArtifactDigest() string {
	type canonical struct {
		ArtifactType    string      `json:"artifact_type"`
		RunID           string      `json:"run_id"`
		ReleaseRef      string      `json:"release_ref"`
		GoalRevision    string      `json:"goal_revision"`
		WorkspaceRef    string      `json:"workspace_ref"`
		BaselineDigest  string      `json:"baseline_digest"`
		CandidateDigest string      `json:"candidate_digest"`
		PlanDigest      string      `json:"plan_digest"`
		GrantID         string      `json:"grant_id"`
		Verifier        VerifierRef `json:"verifier"`
		ChangedPaths    []string    `json:"changed_paths"`
		PatchDigest     string      `json:"patch_digest"`
		AutoMerged      bool        `json:"auto_merged"`
	}
	b, _ := json.Marshal(canonical{
		ArtifactType:    p.ArtifactType,
		RunID:           p.RunID,
		ReleaseRef:      p.ReleaseRef,
		GoalRevision:    p.GoalRevision,
		WorkspaceRef:    p.WorkspaceRef,
		BaselineDigest:  p.BaselineDigest,
		CandidateDigest: p.CandidateDigest,
		PlanDigest:      p.PlanDigest,
		GrantID:         p.GrantID,
		Verifier:        p.Verifier,
		ChangedPaths:    p.ChangedPaths,
		PatchDigest:     p.PatchDigest,
		AutoMerged:      p.AutoMerged,
	})
	return sha256Hex(string(b))
}

// VerifyIntegrity 校验冻结补丁的必填绑定、候选文件存在性以及补丁/候选/产物三项摘要。
func (p ReviewablePatch) VerifyIntegrity() error {
	if p.ArtifactType != ArtifactTypeReviewablePatch {
		return fmt.Errorf("unexpected artifact_type %q", p.ArtifactType)
	}
	if p.AutoMerged {
		return fmt.Errorf("auto-merged artifacts are forbidden")
	}
	if hasBlank(p.RunID, p.ReleaseRef, p.GoalRevision, p.WorkspaceRef, p.BaselineDigest, p.CandidateDigest, p.PlanDigest, p.GrantID, p.PatchDigest, p.ArtifactDigest) {
		return fmt.Errorf("artifact is missing required binding or digest fields")
	}
	if err := validateVerifier(p.Verifier); err != nil {
		return fmt.Errorf("artifact verifier invalid: %w", err)
	}
	if _, err := normalizePathSet(p.ChangedPaths, true); err != nil {
		return fmt.Errorf("artifact changed_paths invalid: %w", err)
	}
	if len(p.CandidateFiles) == 0 {
		return fmt.Errorf("artifact is missing candidate files")
	}
	candSum, err := snapshotDigest(p.CandidateFiles)
	if err != nil {
		return fmt.Errorf("candidate files invalid: %w", err)
	}
	for _, d := range [...]struct{ name, got, want string }{
		{"patch", sha256Hex(p.Patch), p.PatchDigest},
		{"candidate", candSum, p.CandidateDigest},
		{"artifact", p.ComputeArtifactDigest(), p.ArtifactDigest},
	} {
		if d.got != d.want {
			return fmt.Errorf("%s digest mismatch: got %s, want %s", d.name, d.got, d.want)
		}
	}
	return nil
}

type VerificationSnapshot struct {
	SnapshotDigest string          `json:"snapshot_digest"`
	RunID          string          `json:"run_id"`
	ReleaseRef     string          `json:"release_ref"`
	Goal           GoalBrief       `json:"goal"`
	Rules          RuleSnapshot    `json:"rules"`
	Verifier       VerifierRef     `json:"verifier"`
	Grant          ChangeGrant     `json:"grant"`
	Artifact       ReviewablePatch `json:"artifact"`
}

// NewCheckReport 构造绑定当前冻结快照与补丁摘要的独立检查报告。
func (s VerificationSnapshot) NewCheckReport(kind string, status CheckStatus, summary string, findings ...string) CheckReport {
	return CheckReport{
		CheckKind:      kind,
		Status:         status,
		SnapshotDigest: s.SnapshotDigest,
		PatchDigest:    s.Artifact.PatchDigest,
		Summary:        summary,
		Findings:       slices.Clone(findings),
	}
}

type CheckReport struct {
	CheckKind      string      `json:"check_kind"`
	Status         CheckStatus `json:"status"`
	SnapshotDigest string      `json:"snapshot_digest"`
	PatchDigest    string      `json:"patch_digest"`
	Summary        string      `json:"summary"`
	Findings       []string    `json:"findings,omitempty"`
}

type Verdict struct {
	Status         RunStatus               `json:"status"`
	Deliverable    bool                    `json:"deliverable"`
	AutoMerged     bool                    `json:"auto_merged"`
	SnapshotDigest string                  `json:"snapshot_digest,omitempty"`
	PatchDigest    string                  `json:"patch_digest,omitempty"`
	Summary        string                  `json:"summary"`
	Reasons        []string                `json:"reasons,omitempty"`
	Checks         map[string]*CheckReport `json:"checks,omitempty"`
}

type PatchSummary struct {
	ChangedPaths    []string `json:"changed_paths,omitempty"`
	BaselineDigest  string   `json:"baseline_digest,omitempty"`
	CandidateDigest string   `json:"candidate_digest,omitempty"`
	PatchDigest     string   `json:"patch_digest,omitempty"`
	ArtifactDigest  string   `json:"artifact_digest,omitempty"`
	Patch           string   `json:"patch,omitempty"`
}

type RunReport struct {
	RunID      string       `json:"run_id"`
	ReleaseRef string       `json:"release_ref"`
	Status     RunStatus    `json:"status"`
	Summary    string       `json:"summary"`
	Nodes      []NodeTrace  `json:"nodes"`
	Patch      PatchSummary `json:"patch,omitempty"`
	Verdict    *Verdict     `json:"verdict,omitempty"`
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func hasBlank(vals ...string) bool {
	return slices.ContainsFunc(vals, func(v string) bool { return strings.TrimSpace(v) == "" })
}

func fallbackStr(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

// ShortDigest 返回最多 12 位摘要前缀用于可读日志与事件输出。
func ShortDigest(d string) string {
	if len(d) <= 12 {
		return d
	}
	return d[:12]
}

// CancelOrTimeout 识别取消或超时错误，优先返回错误链中的 context 错误。
func CancelOrTimeout(ctx context.Context, err error) error {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return err
	}
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return nil
}

// CloneCheckReports 深拷贝检查报告映射；空映射返回 nil 以保持 JSON omitempty 语义。
func CloneCheckReports(in map[string]*CheckReport) map[string]*CheckReport {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]*CheckReport, len(in))
	for k, v := range in {
		if v != nil {
			cp := *v
			cp.Findings = slices.Clone(v.Findings)
			out[k] = &cp
		}
	}
	return out
}

func cloneGoal(g GoalBrief) GoalBrief {
	g.Exclusions = slices.Clone(g.Exclusions)
	g.AllowedPaths = slices.Clone(g.AllowedPaths)
	g.AnswerRefs = slices.Clone(g.AnswerRefs)
	return g
}

func cloneBaseline(b BaselineSnapshot) BaselineSnapshot {
	b.Files = maps.Clone(b.Files)
	b.Summaries = slices.Clone(b.Summaries)
	return b
}

func cloneRules(r RuleSnapshot) RuleSnapshot {
	r.Items = slices.Clone(r.Items)
	return r
}

func clonePlan(p PlanProposal) PlanProposal {
	p.Plan.TargetFiles = slices.Clone(p.Plan.TargetFiles)
	p.Plan.Risks = slices.Clone(p.Plan.Risks)
	p.Plan.PublicAPIChanges = slices.Clone(p.Plan.PublicAPIChanges)
	p.Plan.Steps = slices.Clone(p.Plan.Steps)
	for i := range p.Plan.Steps {
		p.Plan.Steps[i].TargetFiles = slices.Clone(p.Plan.Steps[i].TargetFiles)
	}
	return p
}

func cloneGrant(g ChangeGrant) ChangeGrant {
	g.AllowedPaths = slices.Clone(g.AllowedPaths)
	return g
}

func clonePatch(p ReviewablePatch) ReviewablePatch {
	p.ChangedPaths = slices.Clone(p.ChangedPaths)
	p.CandidateFiles = maps.Clone(p.CandidateFiles)
	return p
}
