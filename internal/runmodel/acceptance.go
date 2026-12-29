package runmodel

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"teda/internal/goalcheck"
)

// 声明式验收断言的封闭类型集合，与 backendlaunch 保持一致：只含普通数据，不含命令或可执行脚本。
const (
	AssertFileContains    = "file_contains"
	AssertFileNotContains = "file_not_contains"
	AssertJSONEquals      = "json_equals"
	AssertFileRefs        = "file_refs"
)

// AcceptanceAssertion 是一条经用户确认的声明式验收断言。
// Path 必须是候选内的干净相对路径，不接受绝对路径、.. 或反斜杠。
type AcceptanceAssertion struct {
	Kind     string          `json:"kind"`
	Name     string          `json:"name,omitempty"`
	Path     string          `json:"path"`
	Text     string          `json:"text,omitempty"`
	JSONPath []string        `json:"json_path,omitempty"`
	Value    json.RawMessage `json:"value,omitempty"`
}

// SteerAcceptanceStatus 描述长任务补充要求对应的验收绑定状态。
type SteerAcceptanceStatus string

const (
	// SteerAcceptanceNotRequired 表示本次调整未新增目标需求（如仅切换模型/执行档位），无需额外验收标准。
	SteerAcceptanceNotRequired SteerAcceptanceStatus = "not_required"
	// SteerAcceptanceBound 表示补充要求已绑定可机器核验的声明式断言，将在独立验收中逐条核验。
	SteerAcceptanceBound SteerAcceptanceStatus = "bound"
	// SteerAcceptancePendingVerification 表示补充要求暂缺可机器核验断言；允许继续工作，但旧验收通过不得标为全目标成功。
	SteerAcceptancePendingVerification SteerAcceptanceStatus = "pending_verification"
	// SteerAcceptanceHumanApproved 表示既有机器检查通过后，用户已对冻结候选及未核验补充要求作出显式人工核准。
	SteerAcceptanceHumanApproved SteerAcceptanceStatus = "human_approved"
	// SteerAcceptanceHumanRejected 表示用户对冻结候选的人工复核明确驳回。
	SteerAcceptanceHumanRejected SteerAcceptanceStatus = "human_rejected"
)

// Known 报告补充验收状态是否属于封闭集合。
func (s SteerAcceptanceStatus) Known() bool {
	return oneOf(s,
		SteerAcceptanceNotRequired,
		SteerAcceptanceBound,
		SteerAcceptancePendingVerification,
		SteerAcceptanceHumanApproved,
		SteerAcceptanceHumanRejected,
	)
}

// SteerUnverifiedItem 记录一条尚未绑定可机器核验断言的已生效补充要求明细。
type SteerUnverifiedItem struct {
	SteerID      string    `json:"steer_id"`
	Addition     string    `json:"addition"`
	GoalRevision string    `json:"goal_revision,omitempty"`
	AppliedRun   RunID     `json:"applied_run,omitempty"`
	AppliedRev   uint64    `json:"applied_revision,omitempty"`
	AppliedAt    time.Time `json:"applied_at,omitempty"`
}

// AcceptanceAssertionResult 记录单条声明式补充断言在冻结候选上的机器求值结论。
type AcceptanceAssertionResult struct {
	Name   string `json:"name"`
	Kind   string `json:"kind"`
	Path   string `json:"path"`
	OK     bool   `json:"ok"`
	Reason string `json:"reason,omitempty"`
}

// SteerReviewStatus 描述针对单个冻结候选的待核验/复核审批生命周期状态。
type SteerReviewStatus string

const (
	SteerReviewPending      SteerReviewStatus = "pending"
	SteerReviewApproved     SteerReviewStatus = "approved"
	SteerReviewRejected     SteerReviewStatus = "rejected"
	SteerReviewReverified   SteerReviewStatus = "reverified"
	SteerReviewReverifyFail SteerReviewStatus = "reverify_failed"
	SteerReviewExpired      SteerReviewStatus = "expired"
	SteerReviewSuperseded   SteerReviewStatus = "superseded"
)

// Known 报告复核状态是否属于封闭集合。
func (s SteerReviewStatus) Known() bool {
	return oneOf(s,
		SteerReviewPending,
		SteerReviewApproved,
		SteerReviewRejected,
		SteerReviewReverified,
		SteerReviewReverifyFail,
		SteerReviewExpired,
		SteerReviewSuperseded,
	)
}

// VerificationSource 明确标示任务验收结论的来源，严格区分纯机器验收、补断言机器复验与人工复核。
type VerificationSource string

const (
	VerificationSourceMachine           VerificationSource = "machine"
	VerificationSourceMachineReverified VerificationSource = "machine_reverified"
	VerificationSourceHumanApproved     VerificationSource = "human_approved"
	VerificationSourceHumanRejected     VerificationSource = "human_rejected"
	VerificationSourcePendingReview     VerificationSource = "pending_human_review"
)

// Known 报告验收来源是否属于封闭集合。
func (s VerificationSource) Known() bool {
	return oneOf(s,
		VerificationSourceMachine,
		VerificationSourceMachineReverified,
		VerificationSourceHumanApproved,
		VerificationSourceHumanRejected,
		VerificationSourcePendingReview,
	)
}

// SteerAcceptanceReview 绑定单次冻结候选的人工复核或补断言复验上下文与结论，
// 严格绑定任务、工作区、运行、授权代次、目标修订、补丁摘要与具体补充要求，并独立记录机器结果与人工复核决定。
type SteerAcceptanceReview struct {
	Status          SteerReviewStatus           `json:"status"`
	Source          VerificationSource          `json:"source"`
	PermissionRef   CommandID                   `json:"permission_ref"`
	BindingDigest   string                      `json:"binding_digest"`
	TaskID          TaskID                      `json:"task_id"`
	WorkspaceRoot   string                      `json:"workspace_root,omitempty"`
	Run             RunID                       `json:"run"`
	GrantEpoch      uint64                      `json:"grant_epoch"`
	GoalRevision    string                      `json:"goal_revision,omitempty"`
	GoalText        string                      `json:"goal_text,omitempty"`
	CandidateID     ArtifactID                  `json:"candidate_id"`
	BaselineDigest  string                      `json:"baseline_digest,omitempty"`
	TreeDigest      string                      `json:"tree_digest,omitempty"`
	PatchDigest     string                      `json:"patch_digest"`
	SnapshotDigest  string                      `json:"snapshot_digest,omitempty"`
	VerifierDigest  string                      `json:"verifier_digest,omitempty"`
	MachinePassed   bool                        `json:"machine_passed"`
	MachineVerdict  Verdict                     `json:"machine_verdict,omitempty"`
	MachineSummary  string                      `json:"machine_summary,omitempty"`
	UnverifiedItems []SteerUnverifiedItem       `json:"unverified_items,omitempty"`
	Decision        string                      `json:"decision,omitempty"`
	Approver        string                      `json:"approver,omitempty"`
	Reason          string                      `json:"reason,omitempty"`
	CommandID       CommandID                   `json:"command_id,omitempty"`
	AddedAssertions []AcceptanceAssertion       `json:"added_assertions,omitempty"`
	AssertionDigest string                      `json:"assertion_digest,omitempty"`
	AssertionChecks []AcceptanceAssertionResult `json:"assertion_checks,omitempty"`
	CreatedAt       time.Time                   `json:"created_at"`
	ExpiresAt       time.Time                   `json:"expires_at"`
	DecidedAt       *time.Time                  `json:"decided_at,omitempty"`
}

// Clone 深拷贝 SteerAcceptanceReview。
func (r *SteerAcceptanceReview) Clone() *SteerAcceptanceReview {
	if r == nil {
		return nil
	}
	cp := *r
	cp.UnverifiedItems = slices.Clone(r.UnverifiedItems)
	cp.AddedAssertions = CloneAcceptanceAssertions(r.AddedAssertions)
	cp.AssertionChecks = slices.Clone(r.AssertionChecks)
	if r.DecidedAt != nil {
		t := *r.DecidedAt
		cp.DecidedAt = &t
	}
	return &cp
}

// IsExpiredAt 报告复核审批在 now 时刻是否已过期；now 等于或晚于 ExpiresAt 均视为过期。
func (r *SteerAcceptanceReview) IsExpiredAt(now time.Time) bool {
	return r != nil && !r.ExpiresAt.IsZero() && !now.Before(r.ExpiresAt)
}

// ComputeSteerReviewBindingDigest 计算复核审批的规范绑定摘要，覆盖任务、工作区、运行、授权代次、
// 目标修订与正文、候选与补丁摘要、快照/验收器摘要以及每一条未核验补充要求明细。
func ComputeSteerReviewBindingDigest(r SteerAcceptanceReview) string {
	h := sha256.New()
	write := func(parts ...string) {
		for _, p := range parts {
			h.Write([]byte(strconv.Itoa(len(p))))
			h.Write([]byte{':'})
			h.Write([]byte(p))
			h.Write([]byte{0})
		}
	}
	write(
		string(r.TaskID),
		filepath.Clean(strings.TrimSpace(r.WorkspaceRoot)),
		string(r.Run),
		strconv.FormatUint(r.GrantEpoch, 10),
		strings.TrimSpace(r.GoalRevision),
		strings.TrimSpace(r.GoalText),
		string(r.CandidateID),
		strings.TrimSpace(r.BaselineDigest),
		strings.TrimSpace(r.TreeDigest),
		strings.TrimSpace(r.PatchDigest),
		strings.TrimSpace(r.SnapshotDigest),
		strings.TrimSpace(r.VerifierDigest),
	)
	write(strconv.Itoa(len(r.UnverifiedItems)))
	for _, item := range r.UnverifiedItems {
		write(
			strings.TrimSpace(item.SteerID),
			strings.TrimSpace(item.Addition),
			strings.TrimSpace(item.GoalRevision),
			string(item.AppliedRun),
			strconv.FormatUint(item.AppliedRev, 10),
		)
	}
	return "sr-" + hex.EncodeToString(h.Sum(nil)[:16])
}

// ValidateSteerAcceptanceReview 校验已持久化复核记录的完整性与绑定摘要一致性。
func ValidateSteerAcceptanceReview(r *SteerAcceptanceReview) error {
	if r == nil {
		return nil
	}
	if !r.Status.Known() {
		return fmt.Errorf("%w: unknown steer review status %q", ErrInvalid, r.Status)
	}
	if r.Source != "" && !r.Source.Known() {
		return fmt.Errorf("%w: unknown steer review source %q", ErrInvalid, r.Source)
	}
	if r.TaskID == "" || r.Run == "" || r.GrantEpoch == 0 || r.CandidateID == "" || strings.TrimSpace(r.PatchDigest) == "" || r.PermissionRef == "" {
		return fmt.Errorf("%w: steer review missing required binding fields", ErrInvalid)
	}
	if r.BindingDigest == "" || r.BindingDigest != ComputeSteerReviewBindingDigest(*r) {
		return fmt.Errorf("%w: steer review binding digest mismatch", ErrInvalid)
	}
	if r.Status == SteerReviewApproved && !r.MachinePassed {
		return fmt.Errorf("%w: human approval cannot override failed machine verification", ErrInvalid)
	}
	if len(r.AddedAssertions) > 0 {
		_, digest, err := NormalizeAcceptanceAssertions(r.AddedAssertions)
		if err != nil {
			return err
		}
		if r.AssertionDigest != "" && r.AssertionDigest != digest {
			return fmt.Errorf("%w: steer review added assertion digest mismatch", ErrInvalid)
		}
	}
	return nil
}

// SteerAcceptanceSpec 记录已生效补充要求绑定的声明式验收断言与待核验状态，随 TaskSpec/RunSpec 持久化并带入独立验收。
type SteerAcceptanceSpec struct {
	Status          SteerAcceptanceStatus `json:"status"`
	SteerID         string                `json:"steer_id,omitempty"`
	GoalRevision    string                `json:"goal_revision,omitempty"`
	Assertions      []AcceptanceAssertion `json:"assertions,omitempty"`
	AssertionDigest string                `json:"assertion_digest,omitempty"`
	PendingSteerIDs []string              `json:"pending_steer_ids,omitempty"`
	PendingItems    []SteerUnverifiedItem `json:"pending_items,omitempty"`
}

// Clone 深拷贝 SteerAcceptanceSpec。
func (s *SteerAcceptanceSpec) Clone() *SteerAcceptanceSpec {
	if s == nil {
		return nil
	}
	cp := *s
	cp.Assertions = CloneAcceptanceAssertions(s.Assertions)
	cp.PendingSteerIDs = slices.Clone(s.PendingSteerIDs)
	cp.PendingItems = slices.Clone(s.PendingItems)
	return &cp
}

// CloneAcceptanceAssertions 深拷贝断言列表。
func CloneAcceptanceAssertions(in []AcceptanceAssertion) []AcceptanceAssertion {
	if len(in) == 0 {
		return nil
	}
	out := make([]AcceptanceAssertion, len(in))
	for i, a := range in {
		out[i] = AcceptanceAssertion{
			Kind:     a.Kind,
			Name:     a.Name,
			Path:     a.Path,
			Text:     a.Text,
			JSONPath: slices.Clone(a.JSONPath),
			Value:    slices.Clone(a.Value),
		}
	}
	return out
}

// CloneGoalAssertions 深拷贝目标断言及其嵌套的 JSONPath 与 Value，避免运行副本与原任务记录共享底层数据。
func CloneGoalAssertions(in []goalcheck.Assertion) []goalcheck.Assertion {
	if len(in) == 0 {
		return nil
	}
	out := make([]goalcheck.Assertion, len(in))
	for i, a := range in {
		out[i] = goalcheck.Assertion{
			Kind:     a.Kind,
			Name:     a.Name,
			Path:     a.Path,
			Text:     a.Text,
			JSONPath: slices.Clone(a.JSONPath),
			Value:    slices.Clone(a.Value),
		}
	}
	return out
}

// ValidateAcceptanceRelPath 校验候选内相对路径：非空、无绝对路径、无 .. 段、无反斜杠与控制字符。
func ValidateAcceptanceRelPath(p string) error {
	if p == "" || len(p) > 1024 || strings.HasPrefix(p, "/") || strings.ContainsAny(p, "\x00\\") ||
		filepath.IsAbs(p) || strings.ContainsRune(p, ':') {
		return fmt.Errorf("%w: invalid acceptance path %q", ErrInvalid, p)
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("%w: invalid acceptance path %q", ErrInvalid, p)
		}
	}
	if path.Clean(p) != p {
		return fmt.Errorf("%w: acceptance path %q must be clean", ErrInvalid, p)
	}
	return nil
}

// NormalizeAcceptanceAssertions 校验并规范化断言列表，返回不可变副本与稳定 sha256 摘要。
// 空列表返回 (nil, "", nil)。
func NormalizeAcceptanceAssertions(assertions []AcceptanceAssertion) ([]AcceptanceAssertion, string, error) {
	if len(assertions) == 0 {
		return nil, "", nil
	}
	if len(assertions) > 256 {
		return nil, "", fmt.Errorf("%w: too many acceptance assertions (%d > 256)", ErrInvalid, len(assertions))
	}
	normalized := make([]AcceptanceAssertion, len(assertions))
	for i, a := range assertions {
		if err := ValidateAcceptanceRelPath(a.Path); err != nil {
			return nil, "", fmt.Errorf("%w: assertion[%d]: %v", ErrInvalid, i, err)
		}
		name := strings.TrimSpace(a.Name)
		if len(name) > 128 {
			return nil, "", fmt.Errorf("%w: assertion[%d] name exceeds 128 bytes", ErrInvalid, i)
		}
		item := AcceptanceAssertion{
			Kind: a.Kind,
			Name: name,
			Path: a.Path,
		}
		switch a.Kind {
		case AssertFileContains, AssertFileNotContains:
			if a.Text == "" || len(a.Text) > 4096 {
				return nil, "", fmt.Errorf("%w: assertion[%d] %s requires 1..4096 bytes text", ErrInvalid, i, a.Kind)
			}
			item.Text = a.Text
		case AssertJSONEquals:
			if len(a.JSONPath) == 0 || len(a.Value) == 0 || !json.Valid(a.Value) || len(a.Value) > 16<<10 {
				return nil, "", fmt.Errorf("%w: assertion[%d] json_equals requires json_path and valid value", ErrInvalid, i)
			}
			for _, key := range a.JSONPath {
				if strings.ContainsAny(key, "\x00\\") {
					return nil, "", fmt.Errorf("%w: assertion[%d] json_path contains invalid char", ErrInvalid, i)
				}
			}
			var v any
			if err := json.Unmarshal(a.Value, &v); err != nil {
				return nil, "", fmt.Errorf("%w: assertion[%d] invalid json value", ErrInvalid, i)
			}
			canonical, err := json.Marshal(v)
			if err != nil {
				return nil, "", fmt.Errorf("%w: assertion[%d] marshal json value", ErrInvalid, i)
			}
			item.JSONPath = slices.Clone(a.JSONPath)
			item.Value = canonical
		case AssertFileRefs:
			if len(a.JSONPath) == 0 {
				return nil, "", fmt.Errorf("%w: assertion[%d] file_refs requires json_path", ErrInvalid, i)
			}
			for _, key := range a.JSONPath {
				if strings.ContainsAny(key, "\x00\\") {
					return nil, "", fmt.Errorf("%w: assertion[%d] json_path contains invalid char", ErrInvalid, i)
				}
			}
			item.JSONPath = slices.Clone(a.JSONPath)
		default:
			return nil, "", fmt.Errorf("%w: assertion[%d] unsupported kind %q", ErrInvalid, i, a.Kind)
		}
		normalized[i] = item
	}
	raw, err := json.Marshal(normalized)
	if err != nil {
		return nil, "", fmt.Errorf("%w: marshal assertions: %v", ErrInvalid, err)
	}
	sum := sha256.Sum256(raw)
	return normalized, "sha256:" + hex.EncodeToString(sum[:]), nil
}

// ValidateSteerAcceptanceSpec 校验已持久化的补充验收配置完整性。
func ValidateSteerAcceptanceSpec(spec *SteerAcceptanceSpec) error {
	if spec == nil {
		return nil
	}
	if !spec.Status.Known() {
		return fmt.Errorf("%w: unknown steer acceptance status %q", ErrInvalid, spec.Status)
	}
	_, digest, err := NormalizeAcceptanceAssertions(spec.Assertions)
	if err != nil {
		return err
	}
	if len(spec.Assertions) == 0 {
		if spec.AssertionDigest != "" {
			return fmt.Errorf("%w: unexpected assertion digest without assertions", ErrInvalid)
		}
	} else if spec.AssertionDigest != "" && spec.AssertionDigest != digest {
		return fmt.Errorf("%w: steer acceptance assertion digest mismatch", ErrInvalid)
	}
	if spec.Status == SteerAcceptanceBound && len(spec.Assertions) == 0 {
		return fmt.Errorf("%w: bound steer acceptance requires at least one assertion", ErrInvalid)
	}
	return nil
}

// EvaluateAcceptanceAssertions 在已冻结候选目录 candDir 上逐条求值声明式验收断言。
// 只读取普通文件，逐段检查拒绝符号链接、路径逃逸与越限大文件，绝不执行候选内任何代码。
func EvaluateAcceptanceAssertions(candDir string, maxFileBytes int64, assertions []AcceptanceAssertion) ([]AcceptanceAssertionResult, string, error) {
	if len(assertions) == 0 {
		return nil, "", nil
	}
	norm, _, err := NormalizeAcceptanceAssertions(assertions)
	if err != nil {
		return nil, "", err
	}
	if maxFileBytes <= 0 {
		maxFileBytes = 4 << 20
	}
	fi, err := os.Lstat(candDir)
	if err != nil || !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
		return nil, "", fmt.Errorf("%w: frozen candidate dir is missing or invalid", ErrInvalid)
	}
	results := make([]AcceptanceAssertionResult, 0, len(norm))
	firstFail := ""
	for i, a := range norm {
		label := strings.TrimSpace(a.Name)
		if label == "" {
			label = fmt.Sprintf("%s:%s", a.Kind, a.Path)
		}
		name := fmt.Sprintf("steer:%d:%s", i+1, label)
		ok, reason := evaluateOneAcceptanceAssertion(candDir, maxFileBytes, a)
		results = append(results, AcceptanceAssertionResult{
			Name:   name,
			Kind:   a.Kind,
			Path:   a.Path,
			OK:     ok,
			Reason: reason,
		})
		if !ok && firstFail == "" {
			firstFail = fmt.Sprintf("steer assertion %s failed: %s", name, reason)
		}
	}
	return results, firstFail, nil
}

func evaluateOneAcceptanceAssertion(candDir string, maxFileBytes int64, a AcceptanceAssertion) (bool, string) {
	switch a.Kind {
	case AssertFileContains:
		data, err := readAcceptanceRegularFile(candDir, a.Path, maxFileBytes)
		if err != nil {
			return false, err.Error()
		}
		if !strings.Contains(string(data), a.Text) {
			return false, fmt.Sprintf("file %s does not contain required text", a.Path)
		}
		return true, ""
	case AssertFileNotContains:
		data, err := readAcceptanceRegularFile(candDir, a.Path, maxFileBytes)
		if err != nil {
			return false, err.Error()
		}
		if strings.Contains(string(data), a.Text) {
			return false, fmt.Sprintf("file %s contains forbidden text", a.Path)
		}
		return true, ""
	case AssertJSONEquals:
		data, err := readAcceptanceRegularFile(candDir, a.Path, maxFileBytes)
		if err != nil {
			return false, err.Error()
		}
		var doc any
		if err := json.Unmarshal(data, &doc); err != nil {
			return false, fmt.Sprintf("file %s is not valid JSON", a.Path)
		}
		actual, ok := walkAcceptanceJSONPath(doc, a.JSONPath)
		if !ok {
			return false, fmt.Sprintf("json_path %s not found in %s", strings.Join(a.JSONPath, "."), a.Path)
		}
		var expected any
		if err := json.Unmarshal(a.Value, &expected); err != nil {
			return false, "invalid expected json value"
		}
		if !reflect.DeepEqual(actual, expected) {
			return false, fmt.Sprintf("json_path %s value mismatch in %s", strings.Join(a.JSONPath, "."), a.Path)
		}
		return true, ""
	case AssertFileRefs:
		data, err := readAcceptanceRegularFile(candDir, a.Path, maxFileBytes)
		if err != nil {
			return false, err.Error()
		}
		var doc any
		if err := json.Unmarshal(data, &doc); err != nil {
			return false, fmt.Sprintf("file %s is not valid JSON", a.Path)
		}
		val, ok := walkAcceptanceJSONPath(doc, a.JSONPath)
		if !ok {
			return false, fmt.Sprintf("json_path %s not found in %s", strings.Join(a.JSONPath, "."), a.Path)
		}
		arr, ok := val.([]any)
		if !ok || len(arr) == 0 {
			return false, fmt.Sprintf("json_path %s in %s must be a non-empty array", strings.Join(a.JSONPath, "."), a.Path)
		}
		for idx, item := range arr {
			rel, ok := item.(string)
			if !ok {
				return false, fmt.Sprintf("file_refs[%d] in %s is not a string", idx, a.Path)
			}
			if _, err := statAcceptanceRegularFile(candDir, rel); err != nil {
				return false, fmt.Sprintf("file_refs[%d] (%s): %v", idx, rel, err)
			}
		}
		return true, ""
	default:
		return false, fmt.Sprintf("unsupported assertion kind %q", a.Kind)
	}
}

func walkAcceptanceJSONPath(v any, keys []string) (any, bool) {
	cur := v
	for _, k := range keys {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		next, exists := m[k]
		if !exists {
			return nil, false
		}
		cur = next
	}
	return cur, true
}

func statAcceptanceRegularFile(candDir, rel string) (string, error) {
	if err := ValidateAcceptanceRelPath(rel); err != nil {
		return "", fmt.Errorf("invalid relative path %q", rel)
	}
	cur := candDir
	segs := strings.Split(rel, "/")
	for i, seg := range segs {
		cur = filepath.Join(cur, seg)
		fi, err := os.Lstat(cur)
		if err != nil {
			return "", fmt.Errorf("missing file %s", rel)
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("symlink rejected at %s", rel)
		}
		if i < len(segs)-1 {
			if !fi.IsDir() {
				return "", fmt.Errorf("non-directory component in %s", rel)
			}
		} else {
			if !fi.Mode().IsRegular() {
				return "", fmt.Errorf("non-regular file %s", rel)
			}
		}
	}
	return cur, nil
}

func readAcceptanceRegularFile(candDir, rel string, maxBytes int64) ([]byte, error) {
	full, err := statAcceptanceRegularFile(candDir, rel)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(full)
	if err != nil {
		return nil, fmt.Errorf("cannot open %s", rel)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("cannot read %s", rel)
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("file %s exceeds size limit", rel)
	}
	return data, nil
}
