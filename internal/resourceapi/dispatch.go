package resourceapi

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"teda/internal/resource"
)

const (
	defaultMaxFetchBytes = 64 * 1024
	defaultInlineHintMax = 1024
)

// Dispatcher 是 HTTP /api/func_routes、MCP Streamable HTTP 与 MCP stdio 共用的唯一业务分发器。
type Dispatcher struct {
	projectFiles         *ProjectFileConfig
	projectFileSession   projectFileSession
	projectFileState     os.FileInfo
	projectFileWorkspace os.FileInfo
	resources            *resource.Service
	authorizer           Authorizer
	importAliases        map[string]ImportSource
	importRevisions      map[packageRevision]ImportSource
	suiteEntitlement     resource.SuiteEntitlementCheck
	suiteTerms           resource.SuiteTermsLookup
	suiteNow             func() time.Time
	suiteConfirmationKey [32]byte
	readOnlyDir          string
	defaultMaxFetchBytes int
	maxInlineHintBytes   int
	enableResources      bool
	enableSkills         bool
	suiteHooks           []SuiteToolHook
	askUserHandler       func(ctx context.Context, binding Binding, in AskUserInput) (*AskUserOutput, error)
	askObserver          func(AskInitiation)
	resolveAskRoute      AskRouteResolver
	askObservationKey    [32]byte
	recordAskActivity    func(context.Context, AskActivity) error
	logger               *slog.Logger
	routes               []boundRoute

	adminMu    sync.Mutex
	activeRevs map[string]int
}

// NewDispatcher 按依赖注入装配资源服务与授权边界，不自建存储、不发起外部网络访问。
func NewDispatcher(cfg Config) (*Dispatcher, error) {
	if cfg.Resources == nil {
		return nil, NewProblem("DependencyUnavailable", "必须注入 internal/resource.Service。")
	}
	for _, h := range cfg.SuiteHooks {
		if h.Tool == nil {
			continue
		}
		switch h.Tool.Name {
		case ToolAskUser, ToolAskL2, ToolAskL3, ToolAskL4:
			return nil, NewProblem("InvalidQuery", "套件工具不能占用网关提问工具名。")
		}
	}
	aliases := make(map[string]ImportSource, len(cfg.ImportAliases))
	revisions := make(map[packageRevision]ImportSource)
	for k, v := range cfg.ImportAliases {
		if alias := strings.TrimSpace(k); alias != "" {
			if strings.TrimSpace(v.Source) == resource.BuiltinSource || strings.TrimSpace(v.PublisherID) == resource.BuiltinPublisher {
				return nil, NewProblem("AccessDenied", "导入别名不能使用 TEDA 内置来源或发布方。")
			}
			aliases[alias] = v
			if v.PackageID != "" && v.Revision > 0 {
				key := packageRevision{v.Source, v.PackageID, v.Revision}
				if _, exists := revisions[key]; exists {
					return nil, NewProblem("InvalidQuery", "导入来源重复登记同一固定修订。")
				}
				revisions[key] = v
			}
		}
	}
	cleanRO, err := resolveConfiguredReadOnlyDir(cfg.ReadOnlyDir)
	if err != nil {
		return nil, err
	}
	enableRes := boolDefault(cfg.EnableResources, true)
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(os.Stderr, nil))
	}
	d := &Dispatcher{
		resources:            cfg.Resources,
		authorizer:           cfg.Authorizer,
		importAliases:        aliases,
		importRevisions:      revisions,
		suiteEntitlement:     cfg.SuiteEntitlement,
		suiteTerms:           cfg.SuiteTerms,
		suiteNow:             time.Now,
		readOnlyDir:          cleanRO,
		defaultMaxFetchBytes: defaultPositiveInt(cfg.DefaultMaxFetchBytes, defaultMaxFetchBytes),
		maxInlineHintBytes:   defaultPositiveInt(cfg.MaxInlineHintBytes, defaultInlineHintMax),
		enableResources:      enableRes,
		enableSkills:         boolDefault(cfg.EnableSkills, true) && enableRes,
		suiteHooks:           append(slices.Clone(cfg.SuiteHooks), cfg.PersonVerifyHooks...),
		askUserHandler:       cfg.AskUserHandler,
		askObserver:          cfg.AskObserver,
		askObservationKey:    cfg.AskObservationKey,
		recordAskActivity:    cfg.RecordAskActivity,
		resolveAskRoute:      cfg.ResolveAskRoute,
		logger:               logger,
		activeRevs:           make(map[string]int),
	}
	if _, err := rand.Read(d.suiteConfirmationKey[:]); err != nil {
		return nil, err
	}
	if d.observesAsk() && d.askObservationKey == ([32]byte{}) {
		if _, err := rand.Read(d.askObservationKey[:]); err != nil {
			return nil, err
		}
	}
	if cfg.ProjectFiles != nil {
		projectFiles := *cfg.ProjectFiles
		state, err := prepareProjectFileConfig(projectFiles)
		if err != nil {
			return nil, err
		}
		d.projectFiles = &projectFiles
		d.projectFileState = state
		if projectFiles.WorkspaceRoot != "" {
			root, err := projectFileWorkspaceIdentity(projectFiles.WorkspaceRoot)
			if err != nil {
				return nil, err
			}
			d.projectFileWorkspace = root
		}
	}
	d.routes = d.buildRoutes()
	return d, nil
}

func resolveConfiguredReadOnlyDir(dir string) (string, error) {
	if strings.TrimSpace(dir) == "" {
		return "", nil
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", NewProblem("InvalidQuery", "ReadOnlyDir 路径非法。")
	}
	realPath, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", NewProblem("InvalidQuery", "ReadOnlyDir 不可访问。")
	}
	if fi, err := os.Stat(realPath); err != nil || !fi.IsDir() {
		return "", NewProblem("InvalidQuery", "ReadOnlyDir 必须是有效目录。")
	}
	return realPath, nil
}

func defaultPositiveInt(v, fallback int) int {
	if v <= 0 {
		return fallback
	}
	return v
}

// ResourcesEnabled 返回服务端是否启用了 MCP resources 能力。
func (d *Dispatcher) ResourcesEnabled() bool { return d.enableResources }

// SkillsEnabled 返回服务端是否启用了 io.modelcontextprotocol/skills 扩展。
func (d *Dispatcher) SkillsEnabled() bool { return d.enableSkills }

// HasReadOnlyDir 返回是否配置了受控只读目录工具。
func (d *Dispatcher) HasReadOnlyDir() bool { return d.readOnlyDir != "" }

// Authorizer 返回当前注入的授权解析器。
func (d *Dispatcher) Authorizer() Authorizer { return d.authorizer }

func (d *Dispatcher) effectiveMaxBytes(binding Binding, requested int) (int, error) {
	if requested < 0 {
		return 0, NewProblem("InvalidQuery", "max_bytes 不能为负数。")
	}
	capLimit := d.defaultMaxFetchBytes
	if binding.MaxFetchBytes > 0 && binding.MaxFetchBytes < capLimit {
		capLimit = binding.MaxFetchBytes
	}
	if requested > capLimit {
		return 0, NewProblem("BudgetExceeded", fmt.Sprintf("请求预算 %d 字节超出授权上限 %d 字节。", requested, capLimit))
	}
	if requested > 0 {
		return requested, nil
	}
	return capLimit, nil
}

func checkPackageAccess(binding Binding, source, packageID string, rev int, subject string) error {
	if !binding.AllowsPackage(source, packageID) {
		return NewProblem("AccessDenied", subject+"不在当前授权或目标允许范围内。")
	}
	if pinned := binding.PinnedRevision(source, packageID); pinned > 0 && rev != pinned {
		return NewProblem("RevisionConflict", fmt.Sprintf("当前目标已固定修订 %d，禁止读取修订 %d。", pinned, rev))
	}
	return nil
}

// Search 执行受控检索，返回目录、章节与附件实际摘要（不含正文），并按目标范围过滤。
func (d *Dispatcher) Search(ctx context.Context, binding Binding, in SearchInput) (*SearchOutput, error) {
	if in.Source != "" && !binding.AllowsSource(in.Source) {
		return nil, NewProblem("AccessDenied", "请求的资源来源不在当前目标允许范围内。")
	}
	if in.Source != "" && in.PackageID != "" && !binding.AllowsPackage(in.Source, in.PackageID) {
		return nil, NewProblem("AccessDenied", "请求的资源包不在当前目标允许范围内。")
	}
	if in.Limit < 0 {
		return nil, NewProblem("InvalidQuery", "limit 不能为负数。")
	}
	req := in
	req.Limit = 0 // 先在目标边界过滤后再截断，避免底层限流误裁合法项。
	rawItems, err := d.resources.Search(ctx, binding.Caller, req)
	if err != nil {
		return nil, MapError(err)
	}
	entries := make([]SearchEntry, 0, len(rawItems))
	for _, item := range rawItems {
		if !binding.AllowsPackage(item.Ref.Source, item.Ref.PackageID) {
			continue
		}
		if pinned := binding.PinnedRevision(item.Ref.Source, item.Ref.PackageID); pinned > 0 && item.Ref.Revision != pinned {
			continue
		}
		entries = append(entries, SearchEntry{
			SearchItem:  item,
			ResourceURI: ResourceURI(item.Ref.Source, item.Ref.PackageID, item.Ref.Revision, "", ""),
			SkillURI:    SkillURI(item.Ref.Source, item.Ref.Revision, item.Ref.PackageID),
		})
		if in.Limit > 0 && len(entries) >= in.Limit {
			break
		}
	}
	hint := "精读时请固定传入 source、package_id 与 revision；读章节或附件时 expected_digest 须使用该章节/附件自身的 sha256。"
	if len(entries) == 0 {
		hint = "当前授权与目标范围内没有匹配条目，可放宽筛选条件或调用 teda_guide 查看使用说明。"
	}
	return &SearchOutput{
		APIVersion: APIVersion,
		GoalID:     binding.GoalID,
		Total:      len(entries),
		Items:      entries,
		Hint:       hint,
	}, nil
}

// Fetch 按固定引用、目标绑定、摘要与预算读取主文、章节、HTML 静态正文或同版附件。
func (d *Dispatcher) Fetch(ctx context.Context, binding Binding, in FetchInput) (*FetchOutput, error) {
	if strings.TrimSpace(in.Source) == "" || strings.TrimSpace(in.PackageID) == "" || in.Revision <= 0 {
		return nil, NewProblem("InvalidQuery", "source、package_id 与正整数 revision 均不可省略。")
	}
	if err := checkPackageAccess(binding, in.Source, in.PackageID, in.Revision, "目标资源包"); err != nil {
		return nil, err
	}
	maxBytes, err := d.effectiveMaxBytes(binding, in.MaxBytes)
	if err != nil {
		return nil, err
	}
	res, err := d.resources.Fetch(ctx, binding.Caller, resource.FetchRequest{
		Ref: resource.Ref{
			Source:    in.Source,
			PackageID: in.PackageID,
			Revision:  in.Revision,
			SectionID: in.SectionID,
			RelPath:   in.RelPath,
		},
		ExpectedDigest: in.ExpectedDigest,
		MaxBytes:       maxBytes,
	})
	if err != nil {
		return nil, MapError(err)
	}
	return fetchOutput(binding, in, res), nil
}

func fetchOutput(binding Binding, in FetchInput, res *resource.FetchResult) *FetchOutput {
	ct := res.ContentType
	if ct == "" || ct == "application/octet-stream" {
		if inferred := detectSimpleContentType(res.RelPath); inferred != "application/octet-stream" {
			ct = inferred
		}
	}
	content, encoding := encodeContent(ct, res.Content)
	relForURI := ""
	if in.SectionID == "" && in.RelPath != "" {
		relForURI = res.RelPath
	}
	return &FetchOutput{
		APIVersion:  APIVersion,
		GoalID:      binding.GoalID,
		Ref:         res.Ref,
		ResourceURI: ResourceURI(res.Ref.Source, res.Ref.PackageID, res.Ref.Revision, in.SectionID, relForURI),
		RelPath:     res.RelPath,
		ContentType: ct,
		Encoding:    encoding,
		SHA256:      res.SHA256,
		ByteSize:    res.ByteSize,
		Content:     content,
		StaticOnly:  res.StaticOnly,
	}
}

// ListSkills 返回当前身份与目标下获准的 Skill 清单（含系统内置与业务包映射 Skill）。
func (d *Dispatcher) ListSkills(ctx context.Context, binding Binding, in SkillListInput) (*SkillListOutput, error) {
	skills := make([]SkillSummary, 0, 4)
	if (in.Source == "" || in.Source == "system") && (in.PackageID == "" || in.PackageID == "resource-usage") {
		skills = append(skills, buildSystemSkill().SkillSummary)
	}
	if in.Source != "system" {
		searched, err := d.Search(ctx, binding, SearchInput{Source: in.Source, PackageID: in.PackageID})
		if err != nil {
			return nil, err
		}
		for _, item := range searched.Items {
			skills = append(skills, buildPackageSkill(item.SearchItem).SkillSummary)
		}
	}
	return &SkillListOutput{
		APIVersion: APIVersion,
		GoalID:     binding.GoalID,
		Skills:     skills,
	}, nil
}

func (d *Dispatcher) resolveSkillTarget(ctx context.Context, binding Binding, in SkillGetInput) (parsedURI, error) {
	if uri := strings.TrimSpace(in.URI); uri != "" {
		p, err := parseTedaURI(uri)
		if err != nil {
			return parsedURI{}, err
		}
		if p.Scheme != "skill" {
			return parsedURI{}, NewProblem("InvalidQuery", "skills/get 仅接受 skill:// URI。")
		}
		return p, nil
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return parsedURI{}, NewProblem("InvalidQuery", "请提供 name 或 uri。")
	}
	if name == "resource-usage" || name == "system/resource-usage" {
		return parsedURI{Scheme: "skill", System: true, Topic: "resource-usage"}, nil
	}
	listed, err := d.ListSkills(ctx, binding, SkillListInput{})
	if err != nil {
		return parsedURI{}, err
	}
	var matched []SkillSummary
	for _, sk := range listed.Skills {
		if sk.Name == name || sk.PackageID == name || sk.Source+"/"+sk.PackageID == name {
			matched = append(matched, sk)
		}
	}
	if len(matched) == 0 {
		return parsedURI{}, NewProblem("EvidenceUnavailable", "未找到获准的 Skill。")
	}
	if len(matched) > 1 {
		return parsedURI{}, NewProblem("InvalidQuery", "Skill 名称存在歧义，请传完整的固定修订 skill:// URI。")
	}
	return parseTedaURI(matched[0].URI)
}

// GetSkill 按名称或固定修订 URI 获取 Skill 详情，实时复核原包权限、停用状态与摘要。
func (d *Dispatcher) GetSkill(ctx context.Context, binding Binding, in SkillGetInput) (*SkillDetail, error) {
	parsed, err := d.resolveSkillTarget(ctx, binding, in)
	if err != nil {
		return nil, err
	}
	var detail SkillDetail
	if parsed.System {
		detail = buildSystemSkill()
	} else {
		if err := checkPackageAccess(binding, parsed.Source, parsed.PackageID, parsed.Revision, "目标 Skill 所属资源包"); err != nil {
			return nil, err
		}
		fetched, err := d.resources.Fetch(ctx, binding.Caller, resource.FetchRequest{
			Ref: resource.Ref{
				Source:    parsed.Source,
				PackageID: parsed.PackageID,
				Revision:  parsed.Revision,
			},
			MaxBytes: d.defaultMaxFetchBytes,
		})
		if err != nil {
			return nil, MapError(err)
		}
		searchItem := resource.SearchItem{
			Ref: resource.Ref{
				Source:    parsed.Source,
				PackageID: parsed.PackageID,
				Revision:  parsed.Revision,
				RelPath:   fetched.RelPath,
				SHA256:    fetched.SHA256,
			},
			Title:    parsed.PackageID,
			Summary:  fmt.Sprintf("历史固定修订 %s/%s@%d 只读说明入口", parsed.Source, parsed.PackageID, parsed.Revision),
			Document: fetched.RelPath,
		}
		items, sErr := d.resources.Search(ctx, binding.Caller, resource.SearchRequest{
			Source:    parsed.Source,
			PackageID: parsed.PackageID,
		})
		if sErr == nil {
			for _, it := range items {
				if it.Ref.Revision == parsed.Revision {
					searchItem = it
					break
				}
			}
		}
		detail = buildPackageSkill(searchItem)
	}
	if err := verifySkillDigest(in.ExpectedDigest, parsed.Digest, detail.Digest, detail.SourceDigest); err != nil {
		return nil, err
	}
	maxBytes, err := d.effectiveMaxBytes(binding, in.MaxBytes)
	if err != nil {
		return nil, err
	}
	if in.IncludeContent && int(detail.ByteSize) > maxBytes {
		return nil, NewProblem("BudgetExceeded", "Skill 正文超出本次预算限制。")
	}
	if !in.IncludeContent {
		detail.Content = ""
	}
	return &detail, nil
}

// ReadURI 解析并读取 resource:// 或 skill:// URI，复用于 MCP resources/read。
func (d *Dispatcher) ReadURI(ctx context.Context, binding Binding, rawURI string) (contentType, text string, blob []byte, digest string, err error) {
	parsed, err := parseTedaURI(rawURI)
	if err != nil {
		return "", "", nil, "", err
	}
	if parsed.Scheme == "resource" && parsed.System {
		guide, gErr := d.Guide(GuideInput{Topic: parsed.Topic})
		if gErr != nil {
			return "", "", nil, "", gErr
		}
		if parsed.Digest != "" && !strings.EqualFold(parsed.Digest, guide.SHA256) {
			return "", "", nil, "", NewProblem("DigestMismatch", "系统指南摘要校验不匹配。")
		}
		return guide.ContentType, guide.Content, nil, guide.SHA256, nil
	}
	if parsed.Scheme == "skill" {
		detail, sErr := d.GetSkill(ctx, binding, SkillGetInput{
			URI:            rawURI,
			ExpectedDigest: parsed.Digest,
			IncludeContent: true,
		})
		if sErr != nil {
			return "", "", nil, "", sErr
		}
		return detail.ContentType, detail.Content, nil, detail.Digest, nil
	}
	out, fErr := d.Fetch(ctx, binding, FetchInput{
		Source:         parsed.Source,
		PackageID:      parsed.PackageID,
		Revision:       parsed.Revision,
		SectionID:      parsed.SectionID,
		RelPath:        parsed.RelPath,
		ExpectedDigest: parsed.Digest,
	})
	if fErr != nil {
		return "", "", nil, "", fErr
	}
	if out.Encoding == "base64" {
		raw, decErr := base64.StdEncoding.DecodeString(out.Content)
		if decErr != nil {
			return "", "", nil, "", NewProblem("DependencyUnavailable", "附件解码失败。")
		}
		return out.ContentType, "", raw, out.SHA256, nil
	}
	return out.ContentType, out.Content, nil, out.SHA256, nil
}

// Guide 返回通用、只读、不含私密信息的系统使用指南。
func (d *Dispatcher) Guide(in GuideInput) (*GuideOutput, error) {
	topic := strings.TrimSpace(in.Topic)
	if topic == "" {
		topic = "usage"
	}
	content, ok := systemGuides[topic]
	if !ok {
		return nil, NewProblem("EvidenceUnavailable", "未知系统指南主题，可用主题：usage、errors。")
	}
	return &GuideOutput{
		Topic:       topic,
		URI:         fmt.Sprintf("resource://teda/system/guide/1/%s.md", topic),
		ContentType: "text/markdown",
		SHA256:      sha256Hex([]byte(content)),
		Content:     content,
	}, nil
}

// NormalizePlainAskKind 校验普通澄清题型（仅允许 text/single/multi，禁止 secret/score），供各层共用。
func NormalizePlainAskKind(raw string, hasOptions bool) (string, error) {
	switch kind := strings.ToLower(strings.TrimSpace(raw)); kind {
	case "":
		if hasOptions {
			return "single", nil
		}
		return "text", nil
	case "text", "single", "multi":
		return kind, nil
	case "secret", "score":
		return "", NewProblem("AccessDenied", "普通澄清工具禁止发起凭据或评分题，凭据与授权仅限受信宿主发起。")
	default:
		return "", NewProblem("InvalidQuery", "不支持的普通澄清题型，仅支持 text、single 或 multi。")
	}
}

// CleanNonEmpty 过滤空字符串并去除首尾空白。
func CleanNonEmpty(in []string) []string {
	var out []string
	for _, s := range in {
		if v := strings.TrimSpace(s); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// MatchesAnyTerm 检查任意文本（忽略大小写）是否包含给定词表中的词条。
func MatchesAnyTerm(texts, terms []string) bool {
	return slices.ContainsFunc(texts, func(s string) bool {
		return strings.TrimSpace(s) != "" && matchesAnyTerm(strings.ToLower(s), terms)
	})
}

// AskUser 处理普通业务澄清问题，严格拦截索取密码、凭据、密钥或伪造审批的非法提问。
func (d *Dispatcher) AskUser(ctx context.Context, binding Binding, in AskUserInput) (*AskUserOutput, error) {
	if err := validatePlainAsk(in); err != nil {
		return nil, err
	}
	if d.askUserHandler != nil {
		out, err := d.askUserHandler(ctx, binding, in)
		return out, wrapError(err)
	}
	return &AskUserOutput{
		Status:        "needs_clarification",
		GoalID:        binding.GoalID,
		Question:      strings.TrimSpace(in.Question),
		MissingFields: in.MissingFields,
		Options:       in.Options,
		Notice:        "仅用于普通业务条件澄清；宿主不会经此工具收集凭据或授予额外权限。",
	}, nil
}

func validatePlainAsk(in AskUserInput) error {
	q := strings.TrimSpace(in.Question)
	if q == "" {
		return NewProblem("InvalidQuery", "question 不能为空。")
	}
	if len(q) > 1000 {
		return NewProblem("BudgetExceeded", "question 长度超出限制。")
	}
	if _, err := NormalizePlainAskKind(in.Kind, len(CleanNonEmpty(in.Options)) > 0); err != nil {
		return err
	}
	texts := append(append([]string{q, in.Subject}, in.MissingFields...), in.Options...)
	if slices.ContainsFunc(texts, func(s string) bool { return strings.TrimSpace(s) != "" && isDisallowedAskText(s) }) {
		return NewProblem("AccessDenied", "普通澄清工具禁止索取密码、密钥、凭据、令牌或替代敏感审批。")
	}
	return nil
}

// FSList 在启动器显式配置的 ReadOnlyDir 内列举目录（不暴露宿主绝对路径）。
func (d *Dispatcher) FSList(_ context.Context, _ Binding, in FSListInput) (*FSListOutput, error) {
	root, rel, _, err := d.openReadOnlyRoot(in.RelDir, true)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	dirFile, err := root.Open(rel)
	if err != nil {
		return nil, NewProblem("EvidenceUnavailable", "无法读取目标子目录。")
	}
	defer func() { _ = dirFile.Close() }()
	dirEntries, err := dirFile.ReadDir(-1)
	if err != nil {
		return nil, NewProblem("EvidenceUnavailable", "无法读取目标子目录。")
	}
	entries := make([]FSEntry, 0, len(dirEntries))
	for _, de := range dirEntries {
		name := de.Name()
		if isBlockedSecretFile(name) || de.Type()&os.ModeSymlink != 0 {
			continue
		}
		info, iErr := de.Info()
		if iErr != nil {
			continue
		}
		entryRel := name
		if rel != "." {
			entryRel = path.Join(rel, name)
		}
		entries = append(entries, FSEntry{
			RelPath:  entryRel,
			IsDir:    de.IsDir(),
			ByteSize: info.Size(),
		})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].RelPath < entries[j].RelPath })
	return &FSListOutput{RelDir: rel, Entries: entries}, nil
}

// FSRead 在启动器显式配置的 ReadOnlyDir 内只读单个文件，严格校验预算与防逃逸。
func (d *Dispatcher) FSRead(_ context.Context, binding Binding, in FSReadInput) (*FSReadOutput, error) {
	root, rel, fi, err := d.openReadOnlyRoot(in.RelPath, false)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	if isBlockedSecretFile(path.Base(rel)) {
		return nil, NewProblem("AccessDenied", "禁止读取敏感凭据或私钥文件。")
	}
	maxBytes, err := d.effectiveMaxBytes(binding, in.MaxBytes)
	if err != nil {
		return nil, err
	}
	if fi == nil || fi.IsDir() {
		return nil, NewProblem("EvidenceUnavailable", "目标只读文件不存在或不可读取。")
	}
	if fi.Size() > int64(maxBytes) {
		return nil, NewProblem("BudgetExceeded", fmt.Sprintf("文件大小 %d 字节超出预算上限 %d 字节。", fi.Size(), maxBytes))
	}
	f, err := root.Open(rel)
	if err != nil {
		return nil, NewProblem("EvidenceUnavailable", "读取文件失败。")
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, int64(maxBytes)+1))
	if err != nil {
		return nil, NewProblem("EvidenceUnavailable", "读取文件失败。")
	}
	if len(data) > maxBytes {
		return nil, NewProblem("BudgetExceeded", "文件内容超出预算上限。")
	}
	ct := detectSimpleContentType(rel)
	text, _ := encodeContent(ct, data)
	return &FSReadOutput{
		RelPath:     rel,
		ContentType: ct,
		SHA256:      sha256Hex(data),
		ByteSize:    int64(len(data)),
		Content:     text,
	}, nil
}

// openReadOnlyRoot 基于 os.OpenRoot 打开限定只读目录，并逐级拒绝符号链接与路径越界。
func (d *Dispatcher) openReadOnlyRoot(raw string, allowRoot bool) (*os.Root, string, os.FileInfo, error) {
	if d.readOnlyDir == "" {
		return nil, "", nil, NewProblem("AccessDenied", "当前服务未开放限定只读目录。")
	}
	trimmed := strings.TrimSpace(raw)
	if strings.Contains(trimmed, `\`) || strings.HasPrefix(trimmed, "/") {
		return nil, "", nil, NewProblem("InvalidQuery", "只允许使用限定目录内的相对路径。")
	}
	cleaned := "."
	if trimmed != "" {
		cleaned = path.Clean(trimmed)
	}
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return nil, "", nil, NewProblem("InvalidQuery", "路径越界，已拒绝。")
	}
	if cleaned == "." && !allowRoot {
		return nil, "", nil, NewProblem("InvalidQuery", "rel_path 不能为空或目录根。")
	}
	root, err := os.OpenRoot(d.readOnlyDir)
	if err != nil {
		return nil, "", nil, NewProblem("EvidenceUnavailable", "限定只读目录不可访问。")
	}
	var lastInfo os.FileInfo
	if cleaned != "." {
		cur := ""
		for _, seg := range strings.Split(cleaned, "/") {
			cur = path.Join(cur, seg)
			fi, sErr := root.Lstat(cur)
			if sErr != nil {
				_ = root.Close()
				if errors.Is(sErr, os.ErrNotExist) {
					return nil, "", nil, NewProblem("EvidenceUnavailable", "路径不存在。")
				}
				return nil, "", nil, NewProblem("InvalidQuery", "路径不可访问。")
			}
			if fi.Mode()&os.ModeSymlink != 0 {
				_ = root.Close()
				return nil, "", nil, NewProblem("AccessDenied", "禁止通过符号链接访问限定目录。")
			}
			lastInfo = fi
		}
	}
	return root, cleaned, lastInfo, nil
}

// --- T24 受信管理操作（严格校验 binding.IsAdmin()，仅按受信别名导入） ---

func adminExec[Out any](d *Dispatcher, binding Binding, lock bool, fn func(resource.Caller) (Out, error)) (Out, error) {
	var zero Out
	if !binding.IsAdmin() {
		return zero, NewProblem("AccessDenied", "当前身份无管理权限，普通模型或只读身份禁止执行管理操作。")
	}
	if lock {
		d.adminMu.Lock()
		defer d.adminMu.Unlock()
	}
	out, err := fn(binding.Caller)
	return out, wrapError(err)
}

func (d *Dispatcher) lookupAlias(alias string) (ImportSource, error) {
	key := strings.TrimSpace(alias)
	if key == "" {
		return ImportSource{}, NewProblem("InvalidQuery", "alias 不能为空；禁止传入任意宿主路径。")
	}
	if strings.ContainsAny(key, `/\`) || strings.Contains(key, "..") {
		return ImportSource{}, NewProblem("AccessDenied", "导入来源只接受受信启动器登记的别名，不接受宿主路径。")
	}
	src, ok := d.importAliases[key]
	if !ok {
		return ImportSource{}, NewProblem("AccessDenied", fmt.Sprintf("未登记的导入来源别名 %q。", key))
	}
	return src, nil
}

type packageRevision struct {
	source    string
	packageID string
	revision  int
}

func (d *Dispatcher) prepareImport(src ImportSource) resource.ImportRequest {
	return resource.ImportRequest{Source: src.Source, SrcDir: src.Dir, PublisherID: src.PublisherID, SuiteAccess: src.SuiteAccess,
		ExpectedPackageID: src.PackageID, ExpectedPackageRevision: src.Revision,
		LoadDependency: func(_ context.Context, dep resource.SuiteDependency) (resource.SuiteImportSource, error) {
			found, ok := d.importRevisions[packageRevision{dep.Source, dep.Package, dep.Revision}]
			if !ok {
				return resource.SuiteImportSource{}, resource.ErrNotFound
			}
			return resource.SuiteImportSource{FS: found.FS, SubDir: found.SubDir, Dir: found.Dir, PublisherID: found.PublisherID, Access: found.SuiteAccess}, nil
		},
	}
}

func (d *Dispatcher) preflight(ctx context.Context, caller resource.Caller, src ImportSource) (*resource.PreflightReport, error) {
	req := d.prepareImport(src)
	if src.FS != nil {
		return d.resources.PreflightRegisteredFS(ctx, caller, req, src.FS, src.SubDir)
	}
	return d.resources.PreflightImport(ctx, caller, req)
}

func (d *Dispatcher) importFrom(ctx context.Context, caller resource.Caller, src ImportSource, in AdminImportInput) (*resource.Receipt, error) {
	req := d.prepareImport(src)
	req.IdempotencyKey = in.IdempotencyKey
	req.Activate = in.Activate
	if src.FS != nil {
		return d.resources.ImportFromFS(ctx, caller, req, src.FS, src.SubDir)
	}
	return d.resources.ImportFromRoot(ctx, caller, req)
}

// AdminPreflight 按受信来源别名执行只读预检，不写入磁盘或数据库。
func (d *Dispatcher) AdminPreflight(ctx context.Context, binding Binding, in AdminPreflightInput) (*resource.PreflightReport, error) {
	return adminExec(d, binding, false, func(caller resource.Caller) (*resource.PreflightReport, error) {
		src, err := d.lookupAlias(in.Alias)
		if err != nil {
			return nil, err
		}
		return d.preflight(ctx, caller, src)
	})
}

// AdminImport 按受信来源别名登记资源包修订，支持幂等键与预期生效修订乐观检查。
func (d *Dispatcher) AdminImport(ctx context.Context, binding Binding, in AdminImportInput) (*resource.Receipt, error) {
	return adminExec(d, binding, true, func(caller resource.Caller) (*resource.Receipt, error) {
		src, err := d.lookupAlias(in.Alias)
		if err != nil {
			return nil, err
		}
		if in.IdempotencyKey != "" {
			if _, rErr := d.resources.GetReceipt(ctx, caller, in.IdempotencyKey); rErr == nil {
				return d.importFrom(ctx, caller, src, in)
			}
		}
		if in.ExpectedRevision > 0 {
			rep, err := d.preflight(ctx, caller, src)
			if err != nil {
				return nil, err
			}
			if err := d.checkExpectedRevisionLocked(ctx, caller, rep.Source, rep.PackageID, in.ExpectedRevision); err != nil {
				return nil, err
			}
		}
		rcpt, err := d.importFrom(ctx, caller, src, in)
		if err != nil {
			return nil, err
		}
		key := rcpt.Source + "/" + rcpt.PackageID
		if _, exists := d.activeRevs[key]; !exists || in.Activate {
			d.activeRevs[key] = rcpt.Revision
		}
		return rcpt, nil
	})
}

func (d *Dispatcher) adminWrite(ctx context.Context, binding Binding, source, packageID string, expected int,
	write func(resource.Caller) (*resource.Receipt, error)) (*resource.Receipt, error) {
	return adminExec(d, binding, true, func(caller resource.Caller) (*resource.Receipt, error) {
		if expected > 0 {
			if err := d.checkExpectedRevisionLocked(ctx, caller, source, packageID, expected); err != nil {
				return nil, err
			}
		}
		rcpt, err := write(caller)
		if err != nil {
			return nil, err
		}
		if rcpt.Revision > 0 {
			d.activeRevs[rcpt.Source+"/"+rcpt.PackageID] = rcpt.Revision
		}
		return rcpt, nil
	})
}

// AdminUpdateTags 更新资源包标签覆盖，支持预期修订检查。
func (d *Dispatcher) AdminUpdateTags(ctx context.Context, binding Binding, in AdminUpdateTagsInput) (*resource.Receipt, error) {
	return d.adminWrite(ctx, binding, in.Source, in.PackageID, in.ExpectedRevision, func(caller resource.Caller) (*resource.Receipt, error) {
		return d.resources.UpdateTags(ctx, caller, resource.TagUpdateRequest{
			Source:            in.Source,
			PackageID:         in.PackageID,
			Industries:        in.Industries,
			Professions:       in.Professions,
			Tags:              in.Tags,
			AddIndustries:     in.AddIndustries,
			AddProfessions:    in.AddProfessions,
			AddTags:           in.AddTags,
			RemoveIndustries:  in.RemoveIndustries,
			RemoveProfessions: in.RemoveProfessions,
			RemoveTags:        in.RemoveTags,
		})
	})
}

// AdminSetEnabled 启停资源包，支持预期修订检查。
func (d *Dispatcher) AdminSetEnabled(ctx context.Context, binding Binding, in AdminSetEnabledInput) (*resource.Receipt, error) {
	return d.adminWrite(ctx, binding, in.Source, in.PackageID, in.ExpectedRevision, func(caller resource.Caller) (*resource.Receipt, error) {
		return d.resources.SetEnabled(ctx, caller, in.Source, in.PackageID, in.Enabled)
	})
}

// AdminRollback 回退生效修订，不恢复已撤销权限；支持预期修订乐观并发检查。
func (d *Dispatcher) AdminRollback(ctx context.Context, binding Binding, in AdminRollbackInput) (*resource.Receipt, error) {
	return d.adminWrite(ctx, binding, in.Source, in.PackageID, in.ExpectedRevision, func(caller resource.Caller) (*resource.Receipt, error) {
		return d.resources.Rollback(ctx, caller, in.Source, in.PackageID, in.TargetRevision)
	})
}

// AdminGrant 授予空间及可选业务对象对指定资源包的访问权限。
func (d *Dispatcher) AdminGrant(ctx context.Context, binding Binding, in AdminGrantInput) (*resource.Receipt, error) {
	return adminExec(d, binding, false, func(caller resource.Caller) (*resource.Receipt, error) {
		return d.resources.GrantAccess(ctx, caller, in)
	})
}

// AdminRevoke 撤销空间及可选业务对象对指定资源包的访问权限。
func (d *Dispatcher) AdminRevoke(ctx context.Context, binding Binding, in AdminGrantInput) (*resource.Receipt, error) {
	return adminExec(d, binding, false, func(caller resource.Caller) (*resource.Receipt, error) {
		return d.resources.RevokeAccess(ctx, caller, in)
	})
}

// AdminGetReceipt 查询管理操作回执。
func (d *Dispatcher) AdminGetReceipt(ctx context.Context, binding Binding, in AdminReceiptInput) (*resource.Receipt, error) {
	return adminExec(d, binding, false, func(caller resource.Caller) (*resource.Receipt, error) {
		return d.resources.GetReceipt(ctx, caller, in.IDOrKey)
	})
}

// AdminRebuildIndex 重建可重建关系索引，不动授权与生效修订指针。
func (d *Dispatcher) AdminRebuildIndex(ctx context.Context, binding Binding) (*resource.Receipt, error) {
	return adminExec(d, binding, true, func(caller resource.Caller) (*resource.Receipt, error) {
		return d.resources.RebuildIndex(ctx, caller)
	})
}

func (d *Dispatcher) checkExpectedRevisionLocked(ctx context.Context, caller resource.Caller, source, packageID string, expected int) error {
	key := source + "/" + packageID
	cur, cached := d.activeRevs[key]
	if !cached {
		if caller.WorkspaceID == "" {
			return nil
		}
		items, err := d.resources.Search(ctx, caller, resource.SearchRequest{
			Source:    source,
			PackageID: packageID,
		})
		if err != nil || len(items) != 1 {
			return nil
		}
		cur = items[0].Ref.Revision
		d.activeRevs[key] = cur
	}
	if cur != expected {
		return NewProblem("RevisionConflict", fmt.Sprintf("预期生效修订 %d 与当前生效修订 %d 不一致，已拒绝覆盖。", expected, cur))
	}
	return nil
}

// --- Skill 与内置指南视图构造 ---

const systemUsageGuideMarkdown = `# TEDA 资源与能力使用指南

1. **先查目录再精读**：调用 ` + "`teda_resource_search`" + ` 按来源、标签或关键词获取获准目录、固定修订与章节/附件摘要。
2. **按固定修订读取**：调用 ` + "`teda_resource_fetch`" + ` 或 MCP ` + "`resources/read`" + `，必须传入明确修订号。读取章节或附件时，` + "`expected_digest`" + ` 应使用该章节或附件自身的 SHA-256。
3. **只读 Skill 说明**：支持扩展的客户端可通过 ` + "`skills/list`" + ` 与 ` + "`skills/get`" + ` 发现说明，再用 ` + "`resources/read`" + ` 读正文；仅工具客户端可调用 ` + "`teda_skill_list`" + ` 与 ` + "`teda_skill_get`" + ` 获取同源说明。阅读 Skill 不会激活流程或扩大权限。
4. **普通澄清**：缺少业务条件（如预算、范围）时调用 ` + "`teda_ask_user`" + `；禁止借此索取密码、密钥、令牌或替代审批。
`

const systemErrorsGuideMarkdown = `# TEDA 错误码与处置说明

- ` + "`AccessDenied`" + ` (401/403)：身份未认证、已撤权、已过期、跨店铺/跨目标越权，或普通身份尝试管理操作。请停止重试并核对授权。
- ` + "`EvidenceUnavailable`" + ` (404)：资源包、固定修订、章节、附件或回执不存在。请重新搜索目录。
- ` + "`RevisionConflict`" + ` (409)：同版本内容冲突、预期修订过期，或请求修订与目标固定修订不符。请读取最新状态后再决策。
- ` + "`DigestMismatch`" + ` (409)：期望摘要与实际文件/章节摘要不一致。请重新检查目录摘要，禁止忽略校验。
- ` + "`BudgetExceeded`" + ` (422)：读取范围超出字节预算上限。请改读单个章节或缩小选择范围。
`

var systemGuides = map[string]string{
	"usage":  systemUsageGuideMarkdown,
	"errors": systemErrorsGuideMarkdown,
}

func makeSkillDetail(sum SkillSummary, content string, refs []SkillReference) SkillDetail {
	sum.Digest = sha256Hex([]byte(content))
	if sum.SourceDigest == "" {
		sum.SourceDigest = sum.Digest
	}
	sum.ReadOnly = true
	return SkillDetail{
		SkillSummary: sum,
		ContentType:  "text/markdown",
		ByteSize:     int64(len(content)),
		Content:      content,
		References:   refs,
	}
}

func buildSystemSkill() SkillDetail {
	content := strings.TrimSpace(`---
name: resource-usage
description: 指导如何通过 teda-mcp 按固定修订和摘要安全检索、精读资源与发起普通业务澄清。
source: system
package_id: resource-usage
revision: 1
read_only: true
---

# resource-usage

本 Skill 仅提供只读使用说明，不会激活执行流程或增加权限。

## 推荐步骤
1. 调用 `+"`teda_resource_search`"+` 获取当前工作区、店铺与目标下获准的目录、固定修订与章节摘要。
2. 选择目标章节或静态附件，调用 `+"`teda_resource_fetch`"+` 或 `+"`resources/read`"+` 并核对 SHA-256 摘要。
3. 业务条件缺失时，调用 `+"`teda_ask_user`"+` 提出普通澄清问题；严禁索取任何密码、密钥或凭据。
`) + "\n"
	refs := make([]SkillReference, 0, 2)
	for _, g := range []struct{ id, title, body string }{
		{"usage", "使用指南", systemUsageGuideMarkdown},
		{"errors", "错误处置说明", systemErrorsGuideMarkdown},
	} {
		refs = append(refs, SkillReference{
			Kind:        "guide",
			ID:          g.id,
			RelPath:     g.id + ".md",
			Title:       g.title,
			SHA256:      sha256Hex([]byte(g.body)),
			ByteSize:    int64(len(g.body)),
			ResourceURI: "resource://teda/system/guide/1/" + g.id + ".md",
		})
	}
	return makeSkillDetail(SkillSummary{
		Name:        "resource-usage",
		Title:       "TEDA 资源检索与受控澄清指南",
		Description: "指导如何按固定修订、摘要与预算安全检索和精读资源，并遵守普通提问边界。",
		URI:         "skill://teda/system/1/resource-usage/SKILL.md",
		Source:      "system",
		PackageID:   "resource-usage",
		Revision:    1,
		ResourceURI: "resource://teda/system/guide/1/usage.md",
	}, content, refs)
}

func buildPackageSkill(item resource.SearchItem) SkillDetail {
	title := item.Title
	if title == "" {
		title = item.Ref.PackageID
	}
	desc := item.Summary
	if desc == "" {
		desc = fmt.Sprintf("只读说明入口：%s/%s（修订 %d）", item.Ref.Source, item.Ref.PackageID, item.Ref.Revision)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "---\nname: %s\ndescription: %q\nsource: %s\npackage_id: %s\nrevision: %d\nsource_digest: %s\nread_only: true\n---\n\n# %s\n\n%s\n\n注意：本 Skill 视图仅用于只读指引，阅读本文件不会激活流程、授予额外权限或替代业务核验。\n",
		item.Ref.PackageID, desc, item.Ref.Source, item.Ref.PackageID, item.Ref.Revision, item.Ref.SHA256, title, desc)

	refs := make([]SkillReference, 0, len(item.Sections)+len(item.Assets))
	if len(item.Sections) > 0 {
		b.WriteString("\n## 可按需精读的章节\n")
		for _, sec := range item.Sections {
			uri := ResourceURI(item.Ref.Source, item.Ref.PackageID, item.Ref.Revision, sec.ID, "")
			fmt.Fprintf(&b, "- %s (`%s`, sha256: `%s`) -> `%s`\n", sec.Title, sec.ID, sec.SHA256, uri)
			refs = append(refs, SkillReference{
				Kind:        "section",
				ID:          sec.ID,
				RelPath:     sec.RelPath,
				Title:       sec.Title,
				SHA256:      sec.SHA256,
				ByteSize:    sec.ByteSize,
				ResourceURI: uri,
			})
		}
	}
	if len(item.Assets) > 0 {
		b.WriteString("\n## 同版静态附件\n")
		for _, a := range item.Assets {
			uri := ResourceURI(item.Ref.Source, item.Ref.PackageID, item.Ref.Revision, "", a.RelPath)
			fmt.Fprintf(&b, "- `%s` (%s, sha256: `%s`) -> `%s`\n", a.RelPath, a.Kind, a.SHA256, uri)
			refs = append(refs, SkillReference{
				Kind:        "asset",
				RelPath:     a.RelPath,
				SHA256:      a.SHA256,
				ByteSize:    a.ByteSize,
				ResourceURI: uri,
			})
		}
	}
	if len(item.Requires) > 0 {
		b.WriteString("\n## 所需外部绑定声明\n")
		for _, req := range item.Requires {
			fmt.Fprintf(&b, "- `%s`\n", req)
		}
	}
	return makeSkillDetail(SkillSummary{
		Name:         item.Ref.PackageID,
		Title:        title,
		Description:  desc,
		URI:          SkillURI(item.Ref.Source, item.Ref.Revision, item.Ref.PackageID),
		Source:       item.Ref.Source,
		PackageID:    item.Ref.PackageID,
		Revision:     item.Ref.Revision,
		SourceDigest: item.Ref.SHA256,
		ResourceURI:  ResourceURI(item.Ref.Source, item.Ref.PackageID, item.Ref.Revision, "", ""),
		Requires:     item.Requires,
	}, b.String(), refs)
}

func verifySkillDigest(explicitDigest, queryDigest, viewDigest, sourceDigest string) error {
	want := strings.TrimSpace(explicitDigest)
	if want == "" {
		want = strings.TrimSpace(queryDigest)
	}
	if want == "" || strings.EqualFold(want, viewDigest) || (sourceDigest != "" && strings.EqualFold(want, sourceDigest)) {
		return nil
	}
	return NewProblem("DigestMismatch", "Skill 摘要校验不匹配，已拒绝返回。")
}

func encodeContent(contentType string, raw []byte) (string, string) {
	if isTextContentType(contentType) && utf8.Valid(raw) {
		return string(raw), "utf-8"
	}
	return base64.StdEncoding.EncodeToString(raw), "base64"
}

var (
	extContentTypes = map[string]string{
		".md":       "text/markdown",
		".markdown": "text/markdown",
		".json":     "application/json",
		".yaml":     "application/yaml",
		".yml":      "application/yaml",
		".txt":      "text/plain",
		".html":     "text/html",
		".htm":      "text/html",
		".svg":      "image/svg+xml",
		".png":      "image/png",
		".jpg":      "image/jpeg",
		".jpeg":     "image/jpeg",
	}
	blockedSecretExts = []string{".pem", ".key", ".p12", ".pfx", ".jks"}
)

func isTextContentType(ct string) bool {
	media, _, _ := strings.Cut(ct, ";")
	ct = strings.ToLower(strings.TrimSpace(media))
	if strings.HasPrefix(ct, "text/") {
		return true
	}
	switch ct {
	case "application/json", "application/xml", "application/yaml", "application/x-yaml", "image/svg+xml":
		return true
	}
	return false
}

func detectSimpleContentType(relPath string) string {
	if ct, ok := extContentTypes[strings.ToLower(path.Ext(relPath))]; ok {
		return ct
	}
	return "application/octet-stream"
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// 普通澄清边界词表：secretTerms 识别凭据种类；grantVerbs 与 authorityObjects 按字符距离识别索取批准。
var (
	secretTerms = []string{
		"password", "passwd", "passphrase", "secret", "api_key", "apikey", "access_token",
		"bearer", "token", "cookie", "credential", "private key", "ssh key", "otp",
		"密码", "口令", "密钥", "秘钥", "令牌", "凭据", "凭证", "验证码", "私钥",
	}
	grantVerbs = []string{
		"批准", "审批", "授权", "同意", "允许", "许可", "授予", "给予", "确认", "跳过", "绕过", "放行",
		"approv", "authoriz", "grant", "allow", "permit", "confirm", "consent", "skip", "bypass",
	}
	authorityObjects = []string{
		"批准", "审批", "授权", "权限", "许可", "特权", "管理员",
		"执行", "继续", "进行", "操作", "删除", "提交", "发送", "发布", "部署",
		"approv", "authoriz", "permission", "privilege", "admin",
		"execut", "proceed", "continu", "delet", "submit", "deploy", "send", "skip", "bypass",
	}
)

const approvalWindow = 6

func isDisallowedAskText(text string) bool {
	low := strings.ToLower(text)
	if matchesAnyTerm(low, secretTerms) {
		return true
	}
	verbs, objects := termStarts(low, grantVerbs), termStarts(low, authorityObjects)
	for _, v := range verbs {
		for _, o := range objects {
			if v-o <= approvalWindow && o-v <= approvalWindow {
				return true
			}
		}
	}
	return false
}

func matchesAnyTerm(low string, terms []string) bool {
	return slices.ContainsFunc(terms, func(term string) bool { return strings.Contains(low, term) })
}

func termStarts(low string, terms []string) []int {
	var starts []int
	for _, term := range terms {
		for from := 0; ; {
			idx := strings.Index(low[from:], term)
			if idx < 0 {
				break
			}
			from += idx
			starts = append(starts, utf8.RuneCountInString(low[:from]))
			from += len(term)
		}
	}
	return starts
}

func isBlockedSecretFile(base string) bool {
	low := strings.ToLower(base)
	return low == ".env" || strings.HasPrefix(low, ".env.") ||
		strings.Contains(low, "id_rsa") || strings.Contains(low, "id_ed25519") ||
		slices.ContainsFunc(blockedSecretExts, func(ext string) bool { return strings.HasSuffix(low, ext) })
}
