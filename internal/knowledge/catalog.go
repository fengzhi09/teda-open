package knowledge

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
)

// SchemaVersion 是本模块唯一接受的目录结构版本。
const SchemaVersion = "teda.catalog/1"

// MaxCatalogBytes 是目录文件的总字节上限，超过即 fail closed。
const MaxCatalogBytes = 4 << 20

// ResourceKindKnowledge 与 ResourceKindExperience 标识同一知识/经验服务中的资源类型。
// 未显式填写 resource_kind 时默认为 knowledge，保持现有目录完全兼容。
const (
	ResourceKindKnowledge  = "knowledge"
	ResourceKindExperience = "experience"
	DimensionResourceKind  = "resource_kind"
)

// TaskBinding 把任务绑定到需求、对象范围、允许用途和可见证据引用。
type TaskBinding struct {
	TaskID              string              `json:"task_id"`
	RequirementID       string              `json:"requirement_id"`
	BindingRevision     int                 `json:"binding_revision"`
	GoalSpecRevision    uint64              `json:"goal_spec_revision,omitempty"`
	ObjectScope         map[string]string   `json:"object_scope"`
	AllowedPurposes     []string            `json:"allowed_purposes"`
	ContextDimensions   map[string][]string `json:"context_dimensions,omitempty"`
	VisibleEvidenceRefs []string            `json:"visible_evidence_refs"`
}

// Authorization 把凭据环境变量名绑定到主体、任务、用途和接收端画像。
type Authorization struct {
	TokenEnv         string   `json:"token_env"`
	SubjectID        string   `json:"subject_id"`
	TaskIDs          []string `json:"task_ids"`
	Purposes         []string `json:"purposes"`
	RecipientProfile string   `json:"recipient_profile"`
}

// Entry 是一条已批准证据或已核验经验。Text 是片段，SourceText 是片段所在的整份原文。
// ResourceKind 为空时默认为 knowledge；experience 必须通过验证且具有显式主体与任务授权，禁止默认跨任务或跨用户共享。
type Entry struct {
	EvidenceRef           string                `json:"evidence_ref"`
	ContextItemID         string                `json:"context_item_id"`
	Revision              int                   `json:"revision"`
	ExperienceConditions  *ExperienceConditions `json:"experience_conditions,omitempty"`
	ExperienceTargetGoals map[string]string     `json:"experience_target_goals,omitempty"`
	ExperiencePurpose     string                `json:"experience_purpose,omitempty"`
	ExperienceReview      *ExperienceReview     `json:"experience_review,omitempty"`
	ResourceKind          string                `json:"resource_kind,omitempty"`
	OriginTaskID          string                `json:"origin_task_id,omitempty"`
	AllowedTaskIDs        []string              `json:"allowed_task_ids,omitempty"`
	Title                 string                `json:"title"`
	Text                  string                `json:"text"`
	SourceText            string                `json:"source_text"`
	Tags                  map[string][]string   `json:"tags"`
	RequiredDimensions    []string              `json:"required_dimensions"`
	ObjectScope           map[string]string     `json:"object_scope"`
	Source                Source                `json:"source"`
	Validation            Validation            `json:"validation"`
	AllowedSubjects       []string              `json:"allowed_subjects"`
	AllowedRecipients     []string              `json:"allowed_recipients"`
	FactStatus            string                `json:"fact_status"`
	Lifecycle             string                `json:"lifecycle"`
	ValidFrom             string                `json:"valid_from"`
	ValidUntil            string                `json:"valid_until"`
}

// EffectiveResourceKind 返回条目的规范资源类型（knowledge 或 experience）。
func (e Entry) EffectiveResourceKind() string {
	if e.ResourceKind != "" {
		return e.ResourceKind
	}
	if slices.Contains(e.Tags[DimensionResourceKind], ResourceKindExperience) {
		return ResourceKindExperience
	}
	return ResourceKindKnowledge
}

// IsExperience 报告条目是否属于经验类型资源。
func (e Entry) IsExperience() bool {
	return e.EffectiveResourceKind() == ResourceKindExperience
}

// Catalog 是版本化的只读目录。
type Catalog struct {
	SchemaVersion          string          `json:"schema_version"`
	ReleaseRef             string          `json:"release_ref"`
	IndexRevision          string          `json:"index_revision"`
	GovernanceRevision     int             `json:"governance_revision"`
	AuthorizationRevision  int             `json:"authorization_revision"`
	DeliveryPolicyRevision int             `json:"delivery_policy_revision"`
	TaskBindings           []TaskBinding   `json:"task_bindings"`
	Authorizations         []Authorization `json:"authorizations"`
	Entries                []Entry         `json:"entries"`
}

var factStatuses = map[string]bool{"current": true, "stale": true, "superseded": true, "rejected": true}
var lifecycles = map[string]bool{"present": true, "archived": true, "quarantined": true, "purged": true}
var validationStates = map[string]bool{"pass": true, "fail": true, "not_checked": true}

// Digest 返回 sha256 前缀形式的摘要。
func Digest(raw []byte) string {
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// State 是一份不可变目录快照，Raw 保留原文字节作为本模块的读保护引用。
type State struct {
	Digest          string
	Raw             []byte
	Catalog         Catalog
	knownDimensions map[string]bool
	entryIndex      map[string]int
	bindingIndex    map[string]int
	authIndex       map[string]int
}

// DimensionKnown 判断维度名是否在目录中出现，未知维度必须拒绝而不是忽略。
func (s *State) DimensionKnown(name string) bool { return s.knownDimensions[name] }

// Entry 按确切引用取条目。
func (s *State) Entry(ref string) (Entry, bool) {
	i, ok := s.entryIndex[ref]
	if !ok {
		return Entry{}, false
	}
	return s.Catalog.Entries[i], true
}

// ParseCatalog 严格解析并校验目录原文，任何不一致都整体拒绝。
func ParseCatalog(raw []byte) (*State, error) {
	if len(raw) == 0 || len(raw) > MaxCatalogBytes {
		return nil, fmt.Errorf("目录字节数 %d 超出允许范围", len(raw))
	}
	var catalog Catalog
	if err := StrictDecode(raw, &catalog); err != nil {
		return nil, fmt.Errorf("目录解析失败：%w", err)
	}
	state := &State{Digest: Digest(raw), Raw: raw, Catalog: catalog,
		knownDimensions: map[string]bool{}, entryIndex: map[string]int{}, bindingIndex: map[string]int{}, authIndex: map[string]int{}}
	if err := state.validate(); err != nil {
		return nil, err
	}
	return state, nil
}

func (s *State) validate() error {
	c := s.Catalog
	if c.SchemaVersion != SchemaVersion {
		return fmt.Errorf("不支持的 schema_version %q", c.SchemaVersion)
	}
	if c.ReleaseRef == "" || c.IndexRevision == "" {
		return errors.New("release_ref 或 index_revision 缺失")
	}
	if c.GovernanceRevision < 1 || c.AuthorizationRevision < 1 || c.DeliveryPolicyRevision < 1 {
		return errors.New("修订号必须为正整数")
	}
	if c.Entries == nil || len(c.TaskBindings) == 0 || len(c.Authorizations) == 0 {
		return errors.New("目录必须包含条目、任务绑定和授权记录")
	}
	s.knownDimensions[DimensionResourceKind] = true
	for i, entry := range c.Entries {
		if err := validateEntry(entry); err != nil {
			return fmt.Errorf("条目 %d：%w", i, err)
		}
		if _, dup := s.entryIndex[entry.EvidenceRef]; dup {
			return fmt.Errorf("证据引用重复：%s", entry.EvidenceRef)
		}
		s.entryIndex[entry.EvidenceRef] = i
		for dim := range entry.Tags {
			s.knownDimensions[dim] = true
		}
		for _, dim := range entry.RequiredDimensions {
			s.knownDimensions[dim] = true
		}
	}
	for i, binding := range c.TaskBindings {
		if binding.TaskID == "" || binding.RequirementID == "" || binding.BindingRevision < 1 || !validateContextDimensions(binding.ContextDimensions) {
			return fmt.Errorf("任务绑定 %d 不完整", i)
		}
		if _, dup := s.bindingIndex[binding.TaskID]; dup {
			return fmt.Errorf("任务重复：%s", binding.TaskID)
		}
		for _, ref := range binding.VisibleEvidenceRefs {
			if _, ok := s.entryIndex[ref]; !ok {
				return fmt.Errorf("任务 %s 引用了不存在的证据 %s", binding.TaskID, ref)
			}
		}
		s.bindingIndex[binding.TaskID] = i
		for dim := range binding.ContextDimensions {
			s.knownDimensions[dim] = true
		}
	}
	seenEnv := map[string]bool{}
	for i, auth := range c.Authorizations {
		if auth.TokenEnv == "" || auth.SubjectID == "" || auth.RecipientProfile == "" {
			return fmt.Errorf("授权记录 %d 不完整", i)
		}
		if seenEnv[auth.TokenEnv] {
			return fmt.Errorf("凭据环境变量重复：%s", auth.TokenEnv)
		}
		seenEnv[auth.TokenEnv] = true
		if _, dup := s.authIndex[auth.SubjectID]; dup {
			return fmt.Errorf("主体重复：%s", auth.SubjectID)
		}
		s.authIndex[auth.SubjectID] = i
	}
	return nil
}

func validateEntry(e Entry) error {
	if e.ExperienceConditions != nil || e.ExperienceReview != nil || e.ExperiencePurpose != "" || len(e.ExperienceTargetGoals) != 0 {
		if !e.IsExperience() || e.ObjectScope["goal_id"] == "" || e.ExperienceConditions == nil || !e.ExperienceConditions.valid() ||
			e.ExperienceReview == nil || !e.ExperienceReview.valid(e.OriginTaskID) || !textLen(e.ExperiencePurpose, 1, 64) {
			return errors.New("经验审核或适用条件不完整")
		}
	}
	for task, goal := range e.ExperienceTargetGoals {
		if task == e.OriginTaskID || !slices.Contains(e.AllowedTaskIDs, task) || !textLen(task, 1, 128) ||
			!textLen(goal, 1, 128) || strings.TrimSpace(goal) != goal || goal == e.ObjectScope["goal_id"] {
			return errors.New("经验的跨目标授权与原任务或目标范围冲突")
		}
	}
	if e.EvidenceRef == "" || e.ContextItemID == "" || e.Title == "" || e.Text == "" || e.SourceText == "" {
		return errors.New("必填字段缺失")
	}
	if e.Revision < 1 {
		return errors.New("revision 必须为正整数")
	}
	if e.ResourceKind != "" && e.ResourceKind != ResourceKindKnowledge && e.ResourceKind != ResourceKindExperience {
		return fmt.Errorf("未知 resource_kind %q", e.ResourceKind)
	}
	if vals := e.Tags[DimensionResourceKind]; len(vals) > 0 {
		for _, v := range vals {
			if v != ResourceKindKnowledge && v != ResourceKindExperience {
				return fmt.Errorf("非法的 tags.resource_kind 值 %q", v)
			}
		}
		if e.ResourceKind != "" && !slices.Equal(vals, []string{e.ResourceKind}) {
			return errors.New("resource_kind 字段与 tags.resource_kind 不一致")
		}
	}
	if e.OriginTaskID != "" && strings.TrimSpace(e.OriginTaskID) != e.OriginTaskID {
		return errors.New("origin_task_id 包含前后空白")
	}
	for _, tid := range e.AllowedTaskIDs {
		if strings.TrimSpace(tid) == "" || strings.TrimSpace(tid) != tid {
			return errors.New("allowed_task_ids 包含非法任务标识")
		}
	}
	if !factStatuses[e.FactStatus] {
		return fmt.Errorf("未知 fact_status %q", e.FactStatus)
	}
	if !lifecycles[e.Lifecycle] {
		return fmt.Errorf("未知 lifecycle %q", e.Lifecycle)
	}
	if !bytes.Contains([]byte(e.SourceText), []byte(e.Text)) {
		return errors.New("片段不在原文中")
	}
	if e.Source.SpanDigest != Digest([]byte(e.Text)) {
		return errors.New("片段摘要与原字节不一致")
	}
	if e.Source.ContentDigest != Digest([]byte(e.SourceText)) {
		return errors.New("原文摘要与原字节不一致")
	}
	if e.Source.SnapshotRef == "" || e.Source.UpstreamVersion == "" || e.Source.Locator == "" {
		return errors.New("来源定位缺失")
	}
	v := e.Validation
	if !validationStates[v.SourceFaithfulness] || !validationStates[v.ProfessionalCorrectness] || !validationStates[v.TaskApplicability] || v.RecordRef == "" {
		return errors.New("验证记录不完整")
	}
	from, err := time.Parse(time.RFC3339, e.ValidFrom)
	if err != nil {
		return errors.New("valid_from 不是 RFC3339 时间")
	}
	if e.ValidUntil != "" {
		until, err := time.Parse(time.RFC3339, e.ValidUntil)
		if err != nil || !until.After(from) {
			return errors.New("valid_until 无效")
		}
	}
	return nil
}

// Store 按文件内容摘要缓存不可变快照，不依赖 mtime 或 TTL。
type Store struct {
	path string
	mu   sync.Mutex
	last *State
}

// NewStore 绑定一个明确的目录文件路径。
func NewStore(path string) *Store { return &Store{path: path} }

// Path 返回目录文件路径。
func (s *Store) Path() string { return s.path }

// FileDigest 读取当前文件字节并返回摘要，用于输出前复核。
func (s *Store) FileDigest() (string, error) {
	raw, err := s.read()
	if err != nil {
		return "", err
	}
	return Digest(raw), nil
}

func (s *Store) read() ([]byte, error) {
	file, err := os.Open(s.path)
	if err != nil {
		return nil, errors.New("目录文件不可读")
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, MaxCatalogBytes+1))
	if err != nil {
		return nil, errors.New("目录文件读取失败")
	}
	if len(raw) > MaxCatalogBytes {
		return nil, errors.New("目录文件超过字节上限")
	}
	return raw, nil
}

// Current 返回当前文件的不可变快照；内容摘要不变时复用缓存。
func (s *Store) Current() (*State, error) {
	raw, err := s.read()
	if err != nil {
		return nil, err
	}
	digest := Digest(raw)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.last != nil && s.last.Digest == digest {
		return s.last, nil
	}
	state, err := ParseCatalog(raw)
	if err != nil {
		s.last = nil
		return nil, err
	}
	s.last = state
	return state, nil
}
