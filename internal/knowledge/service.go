package knowledge

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"maps"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Identity 是由受信凭据解析出的主体与接收端画像，请求自报的名称一律不采信。
type Identity struct {
	SubjectID        string
	RecipientProfile string
}

// Service 是共享检索内核，HTTP 与 MCP 两个入口都调用同一实现。
type Service struct {
	store  *Store
	secret []byte
	now    func() time.Time
}

// NewService 创建内核，游标签名密钥为进程内随机值，重启后旧游标自动失效。
func NewService(store *Store) (*Service, error) {
	secret, err := newSecret()
	if err != nil {
		return nil, err
	}
	return &Service{store: store, secret: secret, now: time.Now}, nil
}

// Store 返回内核绑定的目录存储。
func (s *Service) Store() *Store { return s.store }

// Current 返回当前目录快照。
func (s *Service) Current() (*State, error) { return s.store.Current() }

var digestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

func tokenShapeOK(token string) bool {
	if len(token) < 12 || len(token) > 24 {
		return false
	}
	for _, r := range token {
		if r <= ' ' || r > '~' {
			return false
		}
	}
	return true
}

// ValidateCredentials 在启动时确认每条授权记录的环境变量都提供了合规凭据，不输出值本身。
func ValidateCredentials(st *State) error {
	for _, auth := range st.Catalog.Authorizations {
		value := os.Getenv(auth.TokenEnv)
		if value == "" {
			return NewProblem("DependencyUnavailable", "环境变量 "+auth.TokenEnv+" 未设置，无法绑定本机受控凭据。")
		}
		if !tokenShapeOK(value) {
			return NewProblem("DependencyUnavailable", "环境变量 "+auth.TokenEnv+" 的值不是 12 至 24 位不透明随机值。")
		}
	}
	return nil
}

// ResolveToken 用当前目录把不透明凭据解析成主体与接收端。
func (s *Service) ResolveToken(st *State, presented string) (Identity, error) {
	if !tokenShapeOK(presented) {
		return Identity{}, NewProblem("AccessDenied", "凭据无效。").WithStatus(401, "未认证")
	}
	return s.resolveCredential(st, credentialDigest(presented))
}

// resolveCredential 按凭据摘要解析身份，全程只比较摘要，调用方无需持有或传递凭据原文。
func (s *Service) resolveCredential(st *State, digest [32]byte) (Identity, error) {
	denied := NewProblem("AccessDenied", "凭据无效。").WithStatus(401, "未认证")
	for _, auth := range st.Catalog.Authorizations {
		expected := osGetenv(auth.TokenEnv)
		if expected == "" || !tokenShapeOK(expected) {
			continue
		}
		expectedDigest := credentialDigest(expected)
		if subtle.ConstantTimeCompare(expectedDigest[:], digest[:]) == 1 {
			return Identity{SubjectID: auth.SubjectID, RecipientProfile: auth.RecipientProfile}, nil
		}
	}
	return Identity{}, denied
}

func contains(list []string, value string) bool { return slices.Contains(list, value) }

// authorize 只允许收窄：任务与用途必须同时落在授权记录和任务绑定之内。
func (s *Service) authorize(st *State, id Identity, taskID, purpose string) (Authorization, TaskBinding, error) {
	denied := NewProblem("AccessDenied", "当前主体没有该任务或用途的读取权限。")
	index, ok := st.authIndex[id.SubjectID]
	if !ok {
		return Authorization{}, TaskBinding{}, denied
	}
	auth := st.Catalog.Authorizations[index]
	if auth.RecipientProfile != id.RecipientProfile || !slices.Contains(auth.TaskIDs, taskID) || !slices.Contains(auth.Purposes, purpose) {
		return Authorization{}, TaskBinding{}, denied
	}
	bindingIndex, ok := st.bindingIndex[taskID]
	if !ok {
		return Authorization{}, TaskBinding{}, denied
	}
	binding := st.Catalog.TaskBindings[bindingIndex]
	if !slices.Contains(binding.AllowedPurposes, purpose) {
		return Authorization{}, TaskBinding{}, denied
	}
	return auth, binding, nil
}

func newRequestID() string { return "req_" + rand.Text() }

func textLen(value string, min, max int) bool {
	n := utf8.RuneCountInString(value)
	return n >= min && n <= max
}

func scopeMatches(entryScope, bindingScope, requestScope map[string]string) bool {
	for key, value := range bindingScope {
		if entryScope[key] != value {
			return false
		}
	}
	for key, value := range requestScope {
		if entryScope[key] != value {
			return false
		}
	}
	return true
}

func entryDimValues(entry Entry, dim string) []string {
	if dim == DimensionResourceKind {
		return []string{entry.EffectiveResourceKind()}
	}
	return entry.Tags[dim]
}

func dimensionValuesMatch(entry Entry, dim string, values []string) bool {
	have := entryDimValues(entry, dim)
	for _, value := range values {
		if !slices.Contains(have, value) {
			return false
		}
	}
	return true
}

func dimensionsMatch(entry Entry, requested map[string][]string) bool {
	for dim, values := range requested {
		if !dimensionValuesMatch(entry, dim, values) {
			return false
		}
	}
	for _, dim := range entry.RequiredDimensions {
		if _, ok := requested[dim]; !ok {
			return false
		}
	}
	return true
}

func businessDimMatchCount(entry Entry, requested map[string][]string) int {
	count := 0
	for dim, values := range requested {
		if dim == DimensionResourceKind || len(values) == 0 {
			continue
		}
		if dimensionValuesMatch(entry, dim, values) {
			count++
		}
	}
	return count
}

func timeValid(entry Entry, now time.Time) bool {
	from, err := time.Parse(time.RFC3339, entry.ValidFrom)
	if err != nil || now.Before(from) {
		return false
	}
	if entry.ValidUntil == "" {
		return true
	}
	until, err := time.Parse(time.RFC3339, entry.ValidUntil)
	return err == nil && now.Before(until)
}

// queryTokens 生成确定性检索词；含非 ASCII 的词额外拆成相邻双字符，便于中文短语匹配。
func queryTokens(query string) []string {
	seen := map[string]bool{}
	out := []string{}
	add := func(token string) {
		if token != "" && !seen[token] {
			seen[token] = true
			out = append(out, token)
		}
	}
	for _, field := range strings.Fields(strings.ToLower(query)) {
		add(field)
		runes := []rune(field)
		if len(runes) >= 2 && !isASCII(field) {
			for i := 0; i+1 < len(runes); i++ {
				add(string(runes[i : i+2]))
			}
		}
	}
	return out
}

func isASCII(value string) bool {
	for _, r := range value {
		if r > 127 {
			return false
		}
	}
	return true
}

type scored struct {
	hit   Hit
	score int
}

func scoreEntry(entry Entry, tokens []string) (int, int, int, int) {
	title := strings.ToLower(entry.Title)
	body := strings.ToLower(entry.Text)
	tags := strings.ToLower(strings.Join(flattenTags(entry), " "))
	titleHits, bodyHits, tagHits := 0, 0, 0
	for _, token := range tokens {
		if strings.Contains(title, token) {
			titleHits++
		}
		if strings.Contains(body, token) {
			bodyHits++
		}
		if strings.Contains(tags, token) {
			tagHits++
		}
	}
	return titleHits*3 + bodyHits*2 + tagHits*2, titleHits, bodyHits, tagHits
}

func flattenTags(entry Entry) []string {
	out := []string{}
	for _, values := range entry.Tags {
		out = append(out, values...)
	}
	sort.Strings(out)
	return out
}

func matchedDimensions(entry Entry, requested map[string][]string, tokens []string) []string {
	set := map[string]bool{}
	for dim, values := range requested {
		if len(values) > 0 && dimensionValuesMatch(entry, dim, values) {
			set[dim] = true
		}
	}
	for dim, values := range entry.Tags {
		for _, value := range values {
			lowered := strings.ToLower(value)
			for _, token := range tokens {
				if strings.Contains(lowered, token) {
					set[dim] = true
				}
			}
		}
	}
	out := make([]string, 0, len(set))
	for dim := range set {
		out = append(out, dim)
	}
	sort.Strings(out)
	if len(out) > 16 {
		out = out[:16]
	}
	return out
}

func excerptOf(text string) (string, bool) {
	runes := []rune(text)
	if len(runes) <= 4096 {
		return text, false
	}
	return string(runes[:4096]), true
}

// entryVerified 校验条目的验证状态：任一维度为 fail 均不进入召回或精读；
// 经验类型条目必须三项验证全部 pass 且具备非空验证记录，未核验经验严禁复用。
func entryVerified(entry Entry) bool {
	v := entry.Validation
	if v.SourceFaithfulness == "fail" || v.ProfessionalCorrectness == "fail" || v.TaskApplicability == "fail" {
		return false
	}
	if entry.IsExperience() {
		return v.SourceFaithfulness == "pass" &&
			v.ProfessionalCorrectness == "pass" &&
			v.TaskApplicability == "pass" &&
			strings.TrimSpace(v.RecordRef) != ""
	}
	return true
}

func entryAllowed(entry Entry, auth Authorization, binding TaskBinding, purpose string, requestScope map[string]string) bool {
	recipientOK := len(entry.AllowedRecipients) == 0 || slices.Contains(entry.AllowedRecipients, auth.RecipientProfile)
	scope := entry.ObjectScope
	if entry.ExperienceConditions != nil {
		scope = experienceObjectScope(entry, binding.TaskID)
		if !maps.Equal(scope, binding.ObjectScope) {
			return false
		}
	}
	if !recipientOK || !scopeMatches(scope, binding.ObjectScope, requestScope) {
		return false
	}
	if entry.IsExperience() {
		if entry.ExperienceConditions != nil && (entry.ExperiencePurpose != purpose || !entry.ExperienceConditions.Allows(binding.ContextDimensions)) {
			return false
		}
		// 经验禁止默认跨用户或跨任务复用：必须显式授权当前主体，且必须属于当前任务或显式纳入 allowed_task_ids。
		if len(entry.AllowedSubjects) == 0 || !slices.Contains(entry.AllowedSubjects, auth.SubjectID) {
			return false
		}
		taskAuthorized := (entry.OriginTaskID != "" && entry.OriginTaskID == binding.TaskID) ||
			slices.Contains(entry.AllowedTaskIDs, binding.TaskID)
		if entry.ExperienceConditions == nil {
			return entry.OriginTaskID != "" && entry.OriginTaskID == binding.TaskID
		}
		return taskAuthorized
	}
	subjectOK := len(entry.AllowedSubjects) == 0 || slices.Contains(entry.AllowedSubjects, auth.SubjectID)
	taskOK := len(entry.AllowedTaskIDs) == 0 || slices.Contains(entry.AllowedTaskIDs, binding.TaskID)
	return subjectOK && taskOK
}

func (s *Service) collect(st *State, auth Authorization, binding TaskBinding, in SearchInput, tokens []string, contextVerified bool) []scored {
	now := s.now()
	visible := map[string]bool{}
	for _, ref := range binding.VisibleEvidenceRefs {
		visible[ref] = true
	}
	excluded := map[string]bool{}
	for _, id := range in.ExcludeIDs {
		excluded[id] = true
	}
	out := []scored{}
	for _, entry := range st.Catalog.Entries {
		if !visible[entry.EvidenceRef] || excluded[entry.EvidenceRef] || excluded[entry.ContextItemID] {
			continue
		}
		if entry.FactStatus != "current" || entry.Lifecycle != "present" || !timeValid(entry, now) {
			continue
		}
		if entry.ExperienceConditions != nil && !contextVerified {
			continue
		}
		if !entryAllowed(entry, auth, binding, in.Purpose, in.ObjectScope) || !entryVerified(entry) || !dimensionsMatch(entry, in.RequiredDimensions) {
			continue
		}
		score, titleHits, bodyHits, tagHits := scoreEntry(entry, tokens)
		dimMatches := businessDimMatchCount(entry, in.RequiredDimensions)
		if score == 0 && dimMatches == 0 {
			continue
		}
		totalScore := score + dimMatches*4
		excerpt, truncated := excerptOf(entry.Text)
		out = append(out, scored{hit: Hit{
			EvidenceRef: entry.EvidenceRef, ContextItemID: entry.ContextItemID, Revision: entry.Revision,
			Title: entry.Title, Excerpt: excerpt, ExcerptTruncated: truncated, Source: entry.Source,
			MatchedDimensions: matchedDimensions(entry, in.RequiredDimensions, tokens),
			Reason:            reasonText(dimMatches, titleHits, bodyHits, tagHits),
			Validation:        entry.Validation, Eligibility: "current",
		}, score: totalScore})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].score != out[j].score {
			return out[i].score > out[j].score
		}
		return out[i].hit.EvidenceRef < out[j].hit.EvidenceRef
	})
	return out
}

func reasonText(dimMatches, titleHits, bodyHits, tagHits int) string {
	base := "标题命中 " + strconv.Itoa(titleHits) + " 个检索词，正文命中 " + strconv.Itoa(bodyHits) + " 个，标签命中 " + strconv.Itoa(tagHits) + " 个。"
	if dimMatches > 0 {
		return "维度命中 " + strconv.Itoa(dimMatches) + " 项；" + base
	}
	return base
}

func (s *Service) view(st *State, id Identity, task, purpose, fingerprint string, contextVerified bool) (View, error) {
	grant := s.newGrant("view", st, id, task, purpose, fingerprint, 0)
	grant.ContextVerified = contextVerified
	token, err := s.seal(grant)
	if err != nil {
		return View{}, NewProblem("DependencyUnavailable", "无法生成查询视图。")
	}
	binding := st.Catalog.TaskBindings[st.bindingIndex[task]]
	return View{
		QueryView: token, ReleaseRef: st.Catalog.ReleaseRef, IndexRevision: st.Catalog.IndexRevision,
		GovernanceRevision: st.Catalog.GovernanceRevision, AuthorizationRevision: st.Catalog.AuthorizationRevision,
		TaskBindingRevision: binding.BindingRevision, CheckedAt: s.now().Format(time.RFC3339),
		DeliveryPolicyRevision: st.Catalog.DeliveryPolicyRevision,
	}, nil
}

// validateAndRecheck 校验输出合同并在返回前复核目录文件摘要，变化即丢弃结果。
func (s *Service) validateAndRecheck(tool string, st *State, encoded []byte) error {
	if err := ValidateOutput(tool, encoded); err != nil {
		return NewProblem("DependencyUnavailable", "结果超出输出合同，已拒绝返回。")
	}
	digest, err := s.store.FileDigest()
	if err != nil || digest != st.Digest {
		return NewProblem("CursorStale", "目录在本次请求期间发生变化，结果已丢弃，请重新查询。")
	}
	return nil
}

func outputBudget(value *int) (int, error) {
	budget := 65536
	if value != nil {
		budget = *value
	}
	if budget < 4096 || budget > 65536 {
		return 0, NewProblem("InvalidQuery", "max_output_bytes 必须在 4096 到 65536 之间。")
	}
	return budget, nil
}

func normalizeSearch(in *SearchInput) (int, int, error) {
	if in.APIVersion != APIVersion {
		return 0, 0, NewProblem("InvalidQuery", "api_version 必须为 \"1\"。")
	}
	if !textLen(in.TaskID, 1, 128) || !textLen(in.Purpose, 1, 64) || !textLen(in.Query, 1, 4096) {
		return 0, 0, NewProblem("InvalidQuery", "task_id、purpose 或 query 长度不合法。")
	}
	limit := 10
	if in.Limit != nil {
		limit = *in.Limit
	}
	if limit < 1 || limit > 50 {
		return 0, 0, NewProblem("InvalidQuery", "limit 必须在 1 到 50 之间。")
	}
	budget, err := outputBudget(in.MaxOutputBytes)
	if err != nil {
		return 0, 0, err
	}
	if len(in.RequiredDimensions) > 16 || len(in.ObjectScope) > 16 || len(in.ExcludeIDs) > 100 {
		return 0, 0, NewProblem("InvalidQuery", "维度、对象范围或排除列表超出上限。")
	}
	for dim, values := range in.RequiredDimensions {
		if !textLen(dim, 1, 128) || len(values) > 16 {
			return 0, 0, NewProblem("InvalidQuery", "维度名称或取值数量不合法。")
		}
		for _, value := range values {
			if !textLen(value, 1, 128) {
				return 0, 0, NewProblem("InvalidQuery", "维度取值长度不合法。")
			}
		}
	}
	for key, value := range in.ObjectScope {
		if !textLen(key, 1, 256) || !textLen(value, 1, 256) {
			return 0, 0, NewProblem("InvalidQuery", "对象范围键值长度不合法。")
		}
	}
	if in.AsOf != nil {
		return 0, 0, NewProblem("InvalidQuery", "本版本未实现历史时间查询，as_of 必须省略。")
	}
	return limit, budget, nil
}

// Search 在当前任务与用途的获准范围内检索，只报告允许公开的内容。
func (s *Service) Search(ctx context.Context, st *State, id Identity, in SearchInput) (*SearchOutput, error) {
	limit, budget, err := normalizeSearch(&in)
	if err != nil {
		return nil, err
	}
	auth, binding, err := s.authorize(st, id, in.TaskID, in.Purpose)
	if err != nil {
		return nil, err
	}
	for dim := range in.RequiredDimensions {
		if !st.DimensionKnown(dim) {
			return nil, NewProblem("InvalidQuery", "目录中没有维度 \""+dim+"\"，查询被拒绝。")
		}
	}
	for key, value := range in.ObjectScope {
		if binding.ObjectScope[key] != value {
			return nil, NewProblem("AccessDenied", "请求的对象范围超出任务绑定允许的范围。")
		}
	}
	fingerprint := searchFingerprint(in, limit)
	offset := 0
	if in.Cursor != nil {
		g, err := s.open(*in.Cursor, "cursor", st, id, in.TaskID, in.Purpose, fingerprint, true)
		if err != nil {
			return nil, err
		}
		offset = g.Offset
	}
	if err := ctx.Err(); err != nil {
		return nil, NewProblem("DependencyUnavailable", "请求已取消或超时。")
	}
	contextVerified := taskContextMatches(binding.ContextDimensions, in.RequiredDimensions)
	all := s.collect(st, auth, binding, in, queryTokens(in.Query), contextVerified)
	if offset > len(all) {
		offset = len(all)
	}
	rest := all[offset:]
	page := rest
	more := false
	if len(page) > limit {
		page = page[:limit]
		more = true
	}
	items := make([]Hit, 0, len(page))
	for _, item := range page {
		items = append(items, item.hit)
	}
	limitations := []string{
		"结果只包含当前任务绑定与授权记录允许的已批准条目。",
		"本服务不抓取外网，也不写入任务记忆。",
	}
	budgetCut := false
	for {
		view, err := s.view(st, id, in.TaskID, in.Purpose, fingerprint, contextVerified)
		if err != nil {
			return nil, err
		}
		out := SearchOutput{
			APIVersion: APIVersion, RequestID: newRequestID(), View: view, Items: items,
			NextCursor: nil, PartialReasons: []string{}, Limitations: limitations,
		}
		if len(items) == 0 && more {
			return nil, NewOutputBudgetProblem("单条命中已超出 max_output_bytes 预算。")
		}
		switch {
		case len(items) == 0:
			out.Status = "empty"
		case budgetCut:
			out.Status = "partial"
			out.PartialReasons = []string{"output_budget"}
		default:
			out.Status = "ok"
		}
		if more && len(items) > 0 {
			token, err := s.seal(s.newGrant("cursor", st, id, in.TaskID, in.Purpose, fingerprint, offset+len(items)))
			if err != nil {
				return nil, NewProblem("DependencyUnavailable", "无法生成分页游标。")
			}
			out.NextCursor = &token
		}
		encoded, err := json.Marshal(out)
		if err != nil {
			return nil, NewProblem("DependencyUnavailable", "结果序列化失败。")
		}
		if len(encoded) <= budget {
			if err := s.validateAndRecheck(ToolSearch, st, encoded); err != nil {
				return nil, err
			}
			return &out, nil
		}
		if len(items) == 0 {
			return nil, NewOutputBudgetProblem("结果超出 max_output_bytes 预算。")
		}
		items = items[:len(items)-1]
		more = true
		budgetCut = true
	}
}

// Fetch 按确切引用与预期摘要精读，每次重新核验权限、来源资格与原字节。
func (s *Service) Fetch(ctx context.Context, st *State, id Identity, in FetchInput) (*FetchOutput, error) {
	if in.APIVersion != APIVersion {
		return nil, NewProblem("InvalidQuery", "api_version 必须为 \"1\"。")
	}
	if !textLen(in.TaskID, 1, 128) || !textLen(in.Purpose, 1, 64) || !textLen(in.EvidenceRef, 1, 256) {
		return nil, NewProblem("InvalidQuery", "task_id、purpose 或 evidence_ref 长度不合法。")
	}
	if !digestPattern.MatchString(in.ExpectedDigest) {
		return nil, NewProblem("InvalidQuery", "expected_digest 必须匹配 sha256 十六进制格式。")
	}
	budget, err := outputBudget(in.MaxOutputBytes)
	if err != nil {
		return nil, err
	}
	auth, binding, err := s.authorize(st, id, in.TaskID, in.Purpose)
	if err != nil {
		return nil, err
	}
	view := grant{}
	if in.QueryView != nil {
		view, err = s.open(*in.QueryView, "view", st, id, in.TaskID, in.Purpose, "", false)
		if err != nil {
			return nil, NewProblem("StaleSelection", "查询视图已失效，请重新检索后再精读。")
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, NewProblem("DependencyUnavailable", "请求已取消或超时。")
	}
	unavailable := NewProblem("EvidenceUnavailable", "该证据在当前任务和用途下不可用。")
	if !slices.Contains(binding.VisibleEvidenceRefs, in.EvidenceRef) {
		return nil, unavailable
	}
	entry, ok := st.Entry(in.EvidenceRef)
	if !ok {
		return nil, unavailable
	}
	if entry.ExperienceConditions != nil && !view.ContextVerified {
		return nil, unavailable
	}
	if !entryAllowed(entry, auth, binding, in.Purpose, nil) || !entryVerified(entry) {
		return nil, unavailable
	}
	switch entry.Lifecycle {
	case "archived", "quarantined":
		return nil, NewProblem("NeedsRestore", "该证据已归档或隔离，需要显式恢复后才能读取。")
	case "purged":
		return nil, unavailable
	}
	if entry.FactStatus != "current" || !timeValid(entry, s.now()) {
		return nil, unavailable
	}
	if entry.Source.SpanDigest != in.ExpectedDigest {
		return nil, NewProblem("InvalidQuery", "expected_digest 与当前片段摘要不一致，请重新检索获取当前摘要。")
	}
	out := FetchOutput{
		APIVersion: APIVersion, RequestID: newRequestID(), EvidenceRef: entry.EvidenceRef, Text: entry.Text,
		MimeType: "text/plain", Source: entry.Source, Validation: entry.Validation, Eligibility: "current",
		CheckedAt: s.now().Format(time.RFC3339),
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		return nil, NewProblem("DependencyUnavailable", "结果序列化失败。")
	}
	if len(encoded) > budget {
		return nil, NewOutputBudgetProblem("完整证据超出 max_output_bytes 预算，未返回截断内容。")
	}
	if err := s.validateAndRecheck(ToolFetch, st, encoded); err != nil {
		return nil, err
	}
	return &out, nil
}
