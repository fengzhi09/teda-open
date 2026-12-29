package knowledge

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"testing/fstest"

	"go.yaml.in/yaml/v3"
	"teda/internal/resource"
)

// ErrMigrationPermissionLoss 表示旧条目的权限或生命周期约束无法无损映射到新资源包权限模型。
var ErrMigrationPermissionLoss = errors.New("knowledge: 旧条目权限语义无法无损迁移")

// ErrMigrationReplayMismatch 表示新旧服务回放对照的内容或摘要不一致。
var ErrMigrationReplayMismatch = errors.New("knowledge: 迁移回放对照不一致")

// MigrationRequest 描述一次基于旧知识服务授权精读的受控迁移请求。
type MigrationRequest struct {
	Legacy            *Service
	Token             string
	TaskID            string
	Purpose           string
	ObjectScope       map[string]string
	EvidenceRefs      []string
	MaxBytes          int
	Resource          *resource.Service
	AdminCaller       resource.Caller
	TargetSource      string
	TargetWorkspaceID string
	StoreID           string
	BrandID           string
	TeamID            string
	IdempotencyPrefix string
	DryRun            bool
}

// MigrationMapping 记录单条旧证据引用到新资源包与摘要的映射关系。
type MigrationMapping struct {
	LegacyEvidenceRef   string                `json:"legacy_evidence_ref"`
	LegacyContextItemID string                `json:"legacy_context_item_id"`
	LegacyRevision      int                   `json:"legacy_revision"`
	LegacyContentDigest string                `json:"legacy_content_digest"`
	LegacySpanDigest    string                `json:"legacy_span_digest"`
	ResourceRef         resource.Ref          `json:"resource_ref"`
	Grant               resource.GrantRequest `json:"grant"`
	ReceiptID           string                `json:"receipt_id,omitempty"`
	ManifestDigest      string                `json:"manifest_digest"`
	UnmappedScope       map[string]string     `json:"unmapped_scope,omitempty"`
	Warnings            []string              `json:"warnings,omitempty"`
}

// MigrationReport 汇总一次迁移或预检的完整映射与只读来源摘要。
type MigrationReport struct {
	Source        string             `json:"source"`
	WorkspaceID   string             `json:"workspace_id"`
	CatalogDigest string             `json:"catalog_digest"`
	DryRun        bool               `json:"dry_run"`
	Mappings      []MigrationMapping `json:"mappings"`
}

// ReplayRequest 描述迁移后的新旧服务可重放对照请求。
type ReplayRequest struct {
	Legacy       *Service
	Token        string
	TaskID       string
	Purpose      string
	ObjectScope  map[string]string
	MaxBytes     int
	Resource     *resource.Service
	ReaderCaller resource.Caller
	Report       *MigrationReport
}

// ReplayItem 记录单条映射的回放对照结果。
type ReplayItem struct {
	LegacyEvidenceRef string       `json:"legacy_evidence_ref"`
	ResourceRef       resource.Ref `json:"resource_ref"`
	LegacySpanDigest  string       `json:"legacy_span_digest"`
	ResourceSHA256    string       `json:"resource_sha256"`
	Matched           bool         `json:"matched"`
}

// ReplayReport 汇总一次迁移回放对照的结果。
type ReplayReport struct {
	Items []ReplayItem `json:"items"`
}

var unmappableScopeKeys = map[string]bool{
	"user_id":    true,
	"subject_id": true,
	"owner_id":   true,
	"tenant_id":  true,
}

type preparedMigrationItem struct {
	entry         Entry
	fsys          fstest.MapFS
	docSHA256     string
	grant         resource.GrantRequest
	preflight     *resource.PreflightReport
	unmappedScope map[string]string
	warnings      []string
}

func resolveLegacySession(legacy *Service, token string) (*State, Identity, error) {
	st, err := legacy.Current()
	if err != nil {
		return nil, Identity{}, err
	}
	id, err := legacy.ResolveToken(st, token)
	if err != nil {
		return nil, Identity{}, err
	}
	return st, id, nil
}

func legacyFetchInput(taskID, purpose, ref, digest string, maxBytes *int) FetchInput {
	return FetchInput{
		APIVersion:     APIVersion,
		TaskID:         taskID,
		Purpose:        purpose,
		EvidenceRef:    ref,
		ExpectedDigest: digest,
		MaxOutputBytes: maxBytes,
	}
}

// MigrateAuthorizedEntries 复用旧 knowledge.Service 的认证与授权精读，只迁移明确指定的 active 条目到 resource.Service。
// 全程使用内存受控包，不读写任意磁盘路径、不修改旧目录，且无法满足旧权限语义时整体拒绝。
func MigrateAuthorizedEntries(ctx context.Context, req MigrationRequest) (*MigrationReport, error) {
	if req.Legacy == nil || req.Resource == nil {
		return nil, fmt.Errorf("%w: Legacy 与 Resource 服务不能为空", resource.ErrInvalidArgument)
	}
	if strings.TrimSpace(req.TargetSource) == "" || strings.TrimSpace(req.TargetWorkspaceID) == "" {
		return nil, fmt.Errorf("%w: TargetSource 与 TargetWorkspaceID 不能为空", resource.ErrInvalidArgument)
	}
	refs, err := normalizeRefs(req.EvidenceRefs)
	if err != nil {
		return nil, err
	}

	st, id, err := resolveLegacySession(req.Legacy, req.Token)
	if err != nil {
		return nil, err
	}

	// 逐条通过原知识服务的 Fetch 执行认证、授权、active 状态、有效期、摘要与预算校验；
	// 任一条不满足即整体中止，不留半成品。
	maxBytesPtr := migrationBudget(req.MaxBytes)
	prepared := make([]preparedMigrationItem, 0, len(refs))
	for _, ref := range refs {
		entry, ok := st.Entry(ref)
		if !ok {
			return nil, NewProblem("EvidenceUnavailable", "目录中不存在指定证据："+ref)
		}
		fetched, err := req.Legacy.Fetch(ctx, st, id, legacyFetchInput(req.TaskID, req.Purpose, ref, entry.Source.SpanDigest, maxBytesPtr))
		if err != nil {
			return nil, err
		}
		if len(req.ObjectScope) > 0 && !scopeMatches(entry.ObjectScope, nil, req.ObjectScope) {
			return nil, NewProblem("AccessDenied", "证据超出请求限定的对象范围："+ref)
		}
		grant, unmapped, warnings, err := buildStrictGrant(entry, req)
		if err != nil {
			return nil, err
		}
		pkgID := sanitizePackageID(entry.ContextItemID)
		grant.PackageID = pkgID

		fsys, docSHA, err := buildControlledPackageFS(entry, pkgID, fetched.Text, unmapped)
		if err != nil {
			return nil, err
		}
		pre, err := req.Resource.PreflightImportFS(ctx, req.AdminCaller, req.TargetSource, fsys, ".")
		if err != nil {
			return nil, err
		}
		if pre.Conflict {
			return nil, fmt.Errorf("%w: 目标包 %s@%d 已存在不同内容，拒绝覆盖", resource.ErrRevisionConflict, pkgID, entry.Revision)
		}
		prepared = append(prepared, preparedMigrationItem{
			entry:         entry,
			fsys:          fsys,
			docSHA256:     docSHA,
			grant:         grant,
			preflight:     pre,
			unmappedScope: unmapped,
			warnings:      warnings,
		})
	}

	report := &MigrationReport{
		Source:        req.TargetSource,
		WorkspaceID:   req.TargetWorkspaceID,
		CatalogDigest: st.Digest,
		DryRun:        req.DryRun,
		Mappings:      make([]MigrationMapping, 0, len(prepared)),
	}

	// 第二阶段：非 DryRun 时执行受控导入与授权，并生成原引用→新包和摘要映射。
	for _, item := range prepared {
		var receiptID string
		if !req.DryRun {
			idemKey := ""
			if strings.TrimSpace(req.IdempotencyPrefix) != "" {
				idemKey = fmt.Sprintf("%s:%s@%d", req.IdempotencyPrefix, item.preflight.PackageID, item.preflight.Revision)
			}
			rec, err := req.Resource.ImportFromFS(ctx, req.AdminCaller, resource.ImportRequest{
				Source:         req.TargetSource,
				IdempotencyKey: idemKey,
				Activate:       true,
			}, item.fsys, ".")
			if err != nil {
				return nil, err
			}
			receiptID = rec.ReceiptID
			if _, err := req.Resource.GrantAccess(ctx, req.AdminCaller, item.grant); err != nil {
				return nil, err
			}
		}
		report.Mappings = append(report.Mappings, MigrationMapping{
			LegacyEvidenceRef:   item.entry.EvidenceRef,
			LegacyContextItemID: item.entry.ContextItemID,
			LegacyRevision:      item.entry.Revision,
			LegacyContentDigest: item.entry.Source.ContentDigest,
			LegacySpanDigest:    item.entry.Source.SpanDigest,
			ResourceRef: resource.Ref{
				Source:    req.TargetSource,
				PackageID: item.preflight.PackageID,
				Revision:  item.preflight.Revision,
				RelPath:   "doc.md",
				SHA256:    item.docSHA256,
			},
			Grant:          item.grant,
			ReceiptID:      receiptID,
			ManifestDigest: item.preflight.ManifestDigest,
			UnmappedScope:  item.unmappedScope,
			Warnings:       item.warnings,
		})
	}
	return report, nil
}

// VerifyMigrationReplay 对迁移报告执行新旧服务可重放对照，校验内容与摘要一致。
func VerifyMigrationReplay(ctx context.Context, req ReplayRequest) (*ReplayReport, error) {
	if req.Legacy == nil || req.Resource == nil || req.Report == nil || len(req.Report.Mappings) == 0 {
		return nil, fmt.Errorf("%w: 回放对照参数不完整", resource.ErrInvalidArgument)
	}
	st, id, err := resolveLegacySession(req.Legacy, req.Token)
	if err != nil {
		return nil, err
	}

	maxBytesPtr := migrationBudget(req.MaxBytes)
	out := &ReplayReport{Items: make([]ReplayItem, 0, len(req.Report.Mappings))}
	for _, m := range req.Report.Mappings {
		legacyOut, err := req.Legacy.Fetch(ctx, st, id, legacyFetchInput(req.TaskID, req.Purpose, m.LegacyEvidenceRef, m.LegacySpanDigest, maxBytesPtr))
		if err != nil {
			return nil, err
		}
		resOut, err := req.Resource.Fetch(ctx, req.ReaderCaller, resource.FetchRequest{
			Ref:            m.ResourceRef,
			ExpectedDigest: m.ResourceRef.SHA256,
			MaxBytes:       req.MaxBytes,
		})
		if err != nil {
			return nil, err
		}
		gotDigest := Digest(resOut.Content)
		matched := string(resOut.Content) == legacyOut.Text && gotDigest == legacyOut.Source.SpanDigest
		if !matched {
			return nil, fmt.Errorf("%w: 引用 %s 内容或摘要与新资源 %s@%d 不一致",
				ErrMigrationReplayMismatch, m.LegacyEvidenceRef, m.ResourceRef.PackageID, m.ResourceRef.Revision)
		}
		out.Items = append(out.Items, ReplayItem{
			LegacyEvidenceRef: m.LegacyEvidenceRef,
			ResourceRef:       m.ResourceRef,
			LegacySpanDigest:  legacyOut.Source.SpanDigest,
			ResourceSHA256:    resOut.SHA256,
			Matched:           true,
		})
	}
	return out, nil
}

func migrationBudget(maxBytes int) *int {
	if maxBytes <= 0 {
		return nil
	}
	return &maxBytes
}

func normalizeRefs(refs []string) ([]string, error) {
	if len(refs) == 0 {
		return nil, fmt.Errorf("%w: 必须明确指定至少一条可迁移的 evidence_ref", resource.ErrInvalidArgument)
	}
	seen := make(map[string]bool, len(refs))
	out := make([]string, 0, len(refs))
	for _, raw := range refs {
		ref := strings.TrimSpace(raw)
		if ref == "" {
			return nil, fmt.Errorf("%w: evidence_ref 不能为空", resource.ErrInvalidArgument)
		}
		if !seen[ref] {
			seen[ref] = true
			out = append(out, ref)
		}
	}
	return out, nil
}

func buildStrictGrant(entry Entry, req MigrationRequest) (resource.GrantRequest, map[string]string, []string, error) {
	if len(entry.AllowedSubjects) > 0 || len(entry.AllowedRecipients) > 0 {
		return resource.GrantRequest{}, nil, nil, fmt.Errorf("%w: 条目 %s 包含主体或接收端白名单限制，不能降级为空间级授权",
			ErrMigrationPermissionLoss, entry.EvidenceRef)
	}
	if strings.TrimSpace(entry.ValidUntil) != "" {
		return resource.GrantRequest{}, nil, nil, fmt.Errorf("%w: 条目 %s 包含过期时间 valid_until，新资源服务不支持自动过期",
			ErrMigrationPermissionLoss, entry.EvidenceRef)
	}

	grant := resource.GrantRequest{
		WorkspaceID: strings.TrimSpace(req.TargetWorkspaceID),
		Source:      strings.TrimSpace(req.TargetSource),
		StoreID:     strings.TrimSpace(req.StoreID),
		BrandID:     strings.TrimSpace(req.BrandID),
		TeamID:      strings.TrimSpace(req.TeamID),
	}

	unmapped := map[string]string{}
	scopeFields := map[string]*string{"store_id": &grant.StoreID, "brand_id": &grant.BrandID, "team_id": &grant.TeamID}
	for k, v := range entry.ObjectScope {
		if unmappableScopeKeys[k] {
			return resource.GrantRequest{}, nil, nil, fmt.Errorf("%w: 条目 %s 包含用户/租户级范围键 %q，不能降级为公共授权",
				ErrMigrationPermissionLoss, entry.EvidenceRef, k)
		}
		target := scopeFields[k]
		if target == nil {
			unmapped[k] = v
			continue
		}
		if *target != "" && *target != v {
			return resource.GrantRequest{}, nil, nil, fmt.Errorf("%w: 条目 %s 要求 %s=%q，与请求 %q 冲突",
				ErrMigrationPermissionLoss, entry.EvidenceRef, k, v, *target)
		}
		*target = v
	}

	var warnings []string
	if len(unmapped) > 0 {
		keys := make([]string, 0, len(unmapped))
		for k := range unmapped {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		warnings = append(warnings, "object_scope 中非店/品牌/团队维度已转为只读标签保存："+strings.Join(keys, ","))
	} else {
		unmapped = nil
	}
	return grant, unmapped, warnings, nil
}

func sanitizePackageID(itemID string) string {
	id := strings.Trim(strings.Map(func(r rune) rune {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.':
			return r
		default:
			return '_'
		}
	}, strings.TrimSpace(itemID)), ".")
	if id == "" {
		return "migrated_item"
	}
	if len(id) > 128 {
		return id[:128]
	}
	return id
}

func buildControlledPackageFS(entry Entry, pkgID, text string, unmappedScope map[string]string) (fstest.MapFS, string, error) {
	tags := flattenMigrationTags(entry.Tags, unmappedScope)
	manifest := resource.Manifest{
		ID:       pkgID,
		Revision: entry.Revision,
		Title:    entry.Title,
		Summary:  fmt.Sprintf("迁移自 %s", entry.EvidenceRef),
		Tags:     tags,
		Document: "doc.md",
	}
	rawManifest, err := yaml.Marshal(&manifest)
	if err != nil {
		return nil, "", err
	}
	docBytes := []byte(text)
	docSHA := strings.TrimPrefix(Digest(docBytes), "sha256:")
	fsys := fstest.MapFS{
		"resource.yaml": &fstest.MapFile{Data: rawManifest},
		"doc.md":        &fstest.MapFile{Data: docBytes},
	}
	return fsys, docSHA, nil
}

func flattenMigrationTags(tagMap map[string][]string, unmappedScope map[string]string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(t string) {
		if t != "" && !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	for dim, vals := range tagMap {
		for _, v := range vals {
			add(dim + ":" + v)
		}
	}
	for k, v := range unmappedScope {
		add("scope:" + k + "=" + v)
	}
	sort.Strings(out)
	return out
}
