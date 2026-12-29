package backend

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"teda/internal/diagnostic"
	"teda/internal/session"
	"teda/internal/sessioncatalog"
	"teda/internal/uiprotocol"
)

type snapshotEntry struct {
	ref         string
	snap        *session.Snapshot
	src         *source
	lineKind    string
	entries     []diagnostic.Entry
	bytes       int64
	turnNumbers []int
}

type cursorState struct {
	owner       string
	filter      string
	snapshotRef string
	offset      int
	createdAt   time.Time

	// 来源游标冻结同一候选页，续页不再重新枚举。
	items     []uiprotocol.SourceItem
	providers []uiprotocol.ProviderStatus
	partial   bool
	reason    string
}

// putCursor 登记游标。游标有 TTL 与总数上限，超出时先回收过期项，再淘汰最旧项。
func (s *Service) putCursor(st *cursorState) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.putCursorLocked(st)
}

// takeCursor 取出仍绑定同一主体、同一过滤条件且未过期的游标；失配一律按失效处理。
func (s *Service) takeCursor(ref, owner, filter, snapshotRef string) (*cursorState, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.cursors[ref]
	if !ok || st.owner != owner || st.filter != filter || st.snapshotRef != snapshotRef {
		return nil, false
	}
	if time.Since(st.createdAt) > CursorTTL {
		delete(s.cursors, ref)
		return nil, false
	}
	return st, true
}

func (s *Service) lookupSnapshot(ref string) (*snapshotEntry, bool) {
	return lockedLookup(&s.mu, s.snapshots, ref)
}

// openSnapshot 冻结一个新快照并返回首屏时间线。
// 快照只在首屏成功构造、预算核对与取消检查全部通过后一次性提交；任何失败都不占配额。
func (s *Service) openSnapshot(ctx context.Context, in uiprotocol.SessionOpenArgs) (uiprotocol.SessionOpenOut, *uiprotocol.Problem) {
	if strings.TrimSpace(in.SourceRef) == "" {
		return uiprotocol.SessionOpenOut{}, problem(uiprotocol.CodeInvalidArgument, "source_ref 必填。", false)
	}
	src, ok := s.lookupSource(in.SourceRef)
	if !ok {
		return uiprotocol.SessionOpenOut{}, problem(uiprotocol.CodeNotFound, "来源引用在本实例中不存在或已失效。", false)
	}
	if src.resource != uiprotocol.ResourceSession || !src.openable {
		return uiprotocol.SessionOpenOut{}, problem(uiprotocol.CodeInvalidArgument, "该来源不是可打开的会话。", false)
	}
	if err := ctx.Err(); err != nil {
		return uiprotocol.SessionOpenOut{}, mapError(ctx, err, "请求已取消。")
	}

	s.mu.Lock()
	if s.opening > 0 {
		s.mu.Unlock()
		return uiprotocol.SessionOpenOut{}, problem(uiprotocol.CodeBusy, "已有打开操作在进行，请稍后重试。", true)
	}
	if len(s.snapshots) >= MaxSnapshots {
		s.mu.Unlock()
		return uiprotocol.SessionOpenOut{}, problem(uiprotocol.CodeBudgetExceeded, "已保留的快照达到上限，请先释放再打开。", false)
	}
	s.opening++
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.opening--
		s.mu.Unlock()
	}()

	snap, lineKind, prob := s.freezeSource(ctx, src)
	if prob != nil {
		return uiprotocol.SessionOpenOut{}, prob
	}
	if err := ctx.Err(); err != nil {
		return uiprotocol.SessionOpenOut{}, mapError(ctx, err, "请求已取消。")
	}
	entry := &snapshotEntry{
		ref:         "snap-" + randomHex(12),
		snap:        snap,
		src:         src,
		lineKind:    lineKind,
		entries:     diagnostic.BuildTimeline(snap),
		bytes:       snap.Bytes,
		turnNumbers: turnNumbers(snap),
	}
	// 首屏先构造，构造失败时快照尚未登记，调用者也不需要释放。
	page, nextOffset, more, prob := s.buildPage(ctx, entry, 0, "", 0, DefaultPageLimit)
	if prob != nil {
		return uiprotocol.SessionOpenOut{}, prob
	}
	if err := ctx.Err(); err != nil {
		return uiprotocol.SessionOpenOut{}, mapError(ctx, err, "请求已取消。")
	}

	gaps := make([]uiprotocol.Gap, 0, len(snap.Gaps))
	for _, gap := range snap.Gaps {
		if len(gaps) >= 256 {
			break
		}
		gaps = append(gaps, uiprotocol.Gap{Line: gap.Ref.Line, Message: safeText(gap.Message)})
	}
	out := uiprotocol.SessionOpenOut{
		SnapshotRef:   entry.ref,
		ContentDigest: snap.ID,
		LineKind:      lineKind,
		Bytes:         snap.Bytes,
		Lines:         snap.Lines,
		Turns:         snap.TurnCount(),
		TurnNumbers:   entry.turnNumbers,
		Source:        src.item(),
		Gaps:          gaps,
		GapCount:      len(snap.Gaps),
		GapsPartial:   len(snap.Gaps) > len(gaps),
		Page:          page,
	}
	provisional, err := json.Marshal(out)
	if err != nil || len(provisional) > (1<<20)-512 {
		return uiprotocol.SessionOpenOut{}, problem(uiprotocol.CodeBudgetExceeded, "首屏结果超过输出预算，未保留快照。", false)
	}
	s.mu.Lock()
	if err := ctx.Err(); err != nil {
		s.mu.Unlock()
		return uiprotocol.SessionOpenOut{}, mapError(ctx, err, "请求已取消。")
	}
	if s.closed || len(s.snapshots) >= MaxSnapshots || s.held+entry.bytes > MaxSnapshotBytes {
		s.mu.Unlock()
		return uiprotocol.SessionOpenOut{}, problem(uiprotocol.CodeBudgetExceeded, "快照预算不足，请先释放旧快照。", false)
	}
	s.snapshots[entry.ref] = entry
	s.held += entry.bytes
	page = s.finalizeTimelinePage(page, entry.ref, filterKey(0, ""), nextOffset, more, true)
	s.mu.Unlock()

	out.Page = page
	return out, nil
}

func (s *Service) finalizeTimelinePage(page uiprotocol.Page, snapRef, filter string, nextOffset int, more, locked bool) uiprotocol.Page {
	if !more {
		page.Complete = true
		return page
	}
	st := &cursorState{owner: "timeline", filter: filter, snapshotRef: snapRef, offset: nextOffset}
	if locked {
		page.NextCursor = s.putCursorLocked(st)
	} else {
		page.NextCursor = s.putCursor(st)
	}
	page.Complete = false
	return page
}

// turnNumbers 返回快照中真实出现的回合号，升序去重。
func turnNumbers(snap *session.Snapshot) []int {
	seen := map[int]bool{}
	for _, ev := range snap.Events {
		if ev.Ref.Turn > 0 {
			seen[ev.Ref.Turn] = true
		}
	}
	if len(seen) == 0 {
		return []int{}
	}
	return slices.Sorted(maps.Keys(seen))
}

// putCursorLocked 与 putCursor 相同，但要求调用方已持有 s.mu。
func (s *Service) putCursorLocked(st *cursorState) string {
	if s.closed {
		return ""
	}
	now := time.Now()
	evictBoundedMap(s.cursors, MaxCursors, CursorTTL, now, func(c *cursorState) time.Time { return c.createdAt })
	st.createdAt = now
	ref := "cur-" + randomHex(12)
	s.cursors[ref] = st
	return ref
}

// freezeSource 按来源类型读取冻结快照。
func (s *Service) freezeSource(ctx context.Context, src *source) (*session.Snapshot, string, *uiprotocol.Problem) {
	switch src.kind {
	case kindAllowFile:
		snap, err := session.FreezeHandle(ctx, src.handle, src.path)
		if err != nil {
			return nil, "", mapError(ctx, err, "会话文件当前不可读。")
		}
		return snap, "physical", nil
	case kindChatHistory:
		return s.freezeChatHistory(src)
	case kindProvider:
		if src.provider == "mcode" {
			opener := s.cfg.Mcode
			if opener == nil {
				opener = &sessioncatalog.McodeApp{}
			}
			snap, err := opener.Open(ctx, s.cfg.Workspace, src.nativeID)
			if err != nil {
				return nil, "", mapError(ctx, err, "mcode 只读通道当前不可用。")
			}
			return snap, "logical", nil
		}
		path, prob := s.providerPath(ctx, src)
		if prob != nil {
			return nil, "", prob
		}
		if src.scope == nil {
			return nil, "", problem(uiprotocol.CodeAccessDenied, "该来源尚未取得文件授权。", false)
		}
		handle, err := src.scope.Open(filepath.Base(path))
		if err != nil {
			return nil, "", problem(uiprotocol.CodeDependencyUnavailable, "会话文件当前不可读或已越出来源目录。", true)
		}
		defer handle.Close()
		st, err := handle.Stat()
		if err != nil || !st.Mode().IsRegular() || src.identity == nil || !os.SameFile(src.identity, st) {
			return nil, "", problem(uiprotocol.CodeDependencyUnavailable, "会话来源不是普通文件。", false)
		}
		snap, err := session.FreezeHandle(ctx, handle, path)
		if err != nil {
			return nil, "", mapError(ctx, err, "会话文件当前不可读。")
		}
		return snap, "physical", nil
	default:
		return nil, "", problem(uiprotocol.CodeInvalidArgument, "该来源不支持打开为会话。", false)
	}
}

// providerPath 重新向受控来源核对会话，路径只取来源自己给出的值，不接受请求参数。
func (s *Service) providerPath(ctx context.Context, src *source) (string, *uiprotocol.Problem) {
	for _, provider := range s.sessionProviders() {
		if provider.Name() != src.provider {
			continue
		}
		entries, err := provider.List(ctx, s.cfg.Workspace)
		if err != nil {
			return "", problem(uiprotocol.CodeDependencyUnavailable, "会话来源当前不可用。", true)
		}
		for _, entry := range entries {
			if entry.ID == src.nativeID {
				if !entry.Openable || entry.Path == "" || filepath.Clean(entry.Path) != filepath.Clean(src.path) ||
					filepath.Clean(entry.CWD) != filepath.Clean(s.cfg.Workspace) {
					return "", problem(uiprotocol.CodeAccessDenied, "来源身份、位置或授权已变化，请重新选择。", false)
				}
				return src.path, nil
			}
		}
		return "", problem(uiprotocol.CodeNotFound, "该会话已不在来源列表中。", false)
	}
	return "", problem(uiprotocol.CodeNotFound, "该会话来源已不在登记范围。", false)
}

func filterKey(turn int, query string) string {
	return fmt.Sprintf("%d|%s", turn, strings.ToLower(strings.TrimSpace(query)))
}

// entryMatches 保持旧 TUI 的搜索语义：名称、摘要、来源类型、种类、聚合状态、正文、
// 调用 ID 以及关联记录的名称、摘要、状态与调用 ID。
func entryMatches(needle string, item diagnostic.Entry) bool {
	if needle == "" {
		return true
	}
	fields := []string{
		item.Event.Name, item.Event.Summary, item.Event.SourceType,
		string(item.Event.Kind), string(item.Status), item.Event.Raw, item.Event.Ref.CallID,
	}
	for _, ev := range item.Related {
		fields = append(fields, ev.Name, ev.Summary, string(ev.Status), ev.Ref.CallID, ev.SourceType)
	}
	for _, field := range fields {
		if strings.Contains(strings.ToLower(field), needle) {
			return true
		}
	}
	return false
}

// buildPage 生成一页时间线；单项放不下预算时返回 BudgetExceeded，不制造空续页。
// 返回下一页起点与是否还有更多，游标由调用方在成功提交时登记。
func (s *Service) buildPage(ctx context.Context, entry *snapshotEntry, turn int, query string, offset, limit int) (uiprotocol.Page, int, bool, *uiprotocol.Problem) {
	needle := strings.ToLower(strings.TrimSpace(query))
	matched := make([]int, 0, len(entry.entries))
	for i, item := range entry.entries {
		if err := ctx.Err(); err != nil {
			return uiprotocol.Page{}, 0, false, mapError(ctx, err, "请求已取消。")
		}
		if turn != 0 && item.Event.Ref.Turn != turn {
			continue
		}
		if !entryMatches(needle, item) {
			continue
		}
		matched = append(matched, i)
	}
	if offset > len(matched) {
		return uiprotocol.Page{}, 0, false, problem(uiprotocol.CodeCursorStale, "游标已失效，请重新查询。", false)
	}
	page := uiprotocol.Page{Entries: []uiprotocol.Entry{}}
	used := 0
	end := offset
	for ; end < len(matched) && len(page.Entries) < limit; end++ {
		item := entry.entries[matched[end]]
		dto := entryDTO(entry, item)
		if entry.src != nil && entry.src.kind == kindChatHistory {
			dto.Summary = chatHistorySummaryText(item.Event.Summary)
			if messageTimeEnabled(ctx) {
				dto.CreatedAt = item.Event.CreatedAt
			}
		}
		size := encodedSize(dto)
		if used+size > MaxPageBytes {
			if len(page.Entries) == 0 {
				return uiprotocol.Page{}, 0, false, problem(uiprotocol.CodeBudgetExceeded, "单条记录超过单页字节上限。", false)
			}
			break
		}
		used += size
		page.Entries = append(page.Entries, dto)
	}
	return page, end, end < len(matched), nil
}

// maxFieldBytes 是单个对外文本字段的长度预算。
const (
	maxFieldBytes                = 4096
	chatHistoryMaxSummaryBytes   = 64 << 10
	chatHistorySummaryClipNotice = "\n…（单条正文超过 64KiB，已截断展示）"
)

func chatHistorySummaryText(value string) string {
	text, truncated := safeClip(redactChatHistoryText(value), chatHistoryMaxSummaryBytes)
	if !truncated {
		return text
	}
	bodyLimit := max(chatHistoryMaxSummaryBytes-len(chatHistorySummaryClipNotice), 0)
	text, _ = safeClip(text, bodyLimit)
	return text + chatHistorySummaryClipNotice
}

// safeClip 对对外字符串做结构凭据遮蔽、终端控制序列过滤并按字节上限安全截断。
func safeClip(value string, limit int) (string, bool) {
	out := session.SafeText(session.Redact(value))
	if len(out) > limit {
		return strings.ToValidUTF8(out[:limit], ""), true
	}
	return out, false
}

// safeText 对所有对外字符串做结构凭据遮蔽、终端控制序列过滤与长度预算。
func safeText(value string) string {
	out, _ := safeClip(value, maxFieldBytes)
	return out
}

// sensitiveID 判定一个标识是否可能承载凭据或控制字符；命中时 DTO 只给遮蔽值。
func sensitiveID(value string) bool {
	if value == "" {
		return false
	}
	if len(value) > 64 {
		return true
	}
	lower := strings.ToLower(value)
	for _, key := range []string{
		"token", "secret", "password", "apikey", "api_key", "private_key",
		"credential", "authorization", "cookie", "=",
	} {
		if strings.Contains(lower, key) {
			return true
		}
	}
	for _, r := range value {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

func entryID(ref session.EvidenceRef) string {
	return fmt.Sprintf("e-%d-%d", ref.Line, ref.Turn)
}

func relatedDTO(ev session.Event) uiprotocol.RelatedEntry {
	return uiprotocol.RelatedEntry{
		Ref:     refDTO(ev.Ref),
		Kind:    string(ev.Kind),
		Name:    safeText(ev.Name),
		Summary: safeText(ev.Summary),
		Status:  string(ev.Status),
	}
}

func refsDTO(refs []session.EvidenceRef) []uiprotocol.Ref {
	out := make([]uiprotocol.Ref, 0, len(refs))
	for _, ref := range refs {
		out = append(out, refDTO(ref))
	}
	return out
}

func findingsDTO(list []diagnostic.Finding) []uiprotocol.Finding {
	out := make([]uiprotocol.Finding, 0, len(list))
	for _, f := range list {
		out = append(out, uiprotocol.Finding{
			Level:  string(f.Level),
			Title:  safeText(f.Title),
			Detail: safeText(f.Detail),
			Refs:   refsDTO(f.Refs),
		})
	}
	return out
}

func entryDTO(entry *snapshotEntry, item diagnostic.Entry) uiprotocol.Entry {
	related := make([]uiprotocol.RelatedEntry, 0, len(item.Related))
	relatedRefs := make([]uiprotocol.Ref, 0, len(item.Related))
	for _, ev := range item.Related {
		rel := relatedDTO(ev)
		relatedRefs = append(relatedRefs, rel.Ref)
		related = append(related, rel)
	}
	return uiprotocol.Entry{
		EntryID:     entryID(item.Event.Ref),
		Ref:         refDTO(item.Event.Ref),
		Kind:        string(item.Event.Kind),
		Name:        safeText(item.Event.Name),
		Summary:     safeText(item.Event.Summary),
		Status:      string(item.Status),
		SourceType:  safeText(item.Event.SourceType),
		HasBody:     strings.TrimSpace(item.Event.Raw) != "",
		RelatedRefs: relatedRefs,
		Related:     related,
	}
}

// refDTO 输出证据引用。原生 ID 保留原值；敏感或含控制字符的 ID 只给遮蔽值并标记，
// 后台精确匹配改用 line 与 turn，不因遮蔽损坏索引。
func refDTO(ref session.EvidenceRef) uiprotocol.Ref {
	out := uiprotocol.Ref{Line: ref.Line, Turn: ref.Turn}
	if sensitiveID(ref.CallID) {
		out.CallID = safeText(ref.CallID)
		out.CallIDRedacted = true
		return out
	}
	out.CallID = ref.CallID
	return out
}

func encodedSize(value any) int {
	raw, err := json.Marshal(value)
	if err != nil {
		return 0
	}
	return len(raw) + 1
}

func (s *Service) requireSnapshotCtx(ctx context.Context, ref string) (*snapshotEntry, *uiprotocol.Problem) {
	entry, prob := s.requireSnapshot(ref)
	if err := ctx.Err(); err != nil {
		return nil, mapError(ctx, err, "请求已取消。")
	}
	if prob != nil {
		return nil, prob
	}
	return entry, nil
}

func (s *Service) timeline(ctx context.Context, in uiprotocol.SessionTimelineArgs) (uiprotocol.SessionTimelineOut, *uiprotocol.Problem) {
	entry, prob := s.requireSnapshotCtx(ctx, in.SnapshotRef)
	if prob != nil {
		return uiprotocol.SessionTimelineOut{}, prob
	}
	if in.Turn < 0 {
		return uiprotocol.SessionTimelineOut{}, problem(uiprotocol.CodeInvalidArgument, "turn 不能为负数。", false)
	}
	out := uiprotocol.SessionTimelineOut{
		SnapshotRef:     entry.ref,
		SourcePartial:   len(entry.snap.Gaps) > 0,
		SourceGapsCount: len(entry.snap.Gaps),
	}

	// 跨页定位：忽略旧筛选，在整份冻结时间线里找到 anchor_line 所在位置。
	if in.AnchorLine > 0 {
		idx := -1
		for i, item := range entry.entries {
			if item.Event.Ref.Line == in.AnchorLine {
				idx = i
				break
			}
		}
		if idx < 0 {
			return uiprotocol.SessionTimelineOut{}, problem(uiprotocol.CodeNotFound, "该引用在本快照的时间线中不存在。", false)
		}
		page, nextOffset, more, prob := s.buildPage(ctx, entry, 0, "", idx, pageLimit(in.Limit))
		if prob != nil {
			return uiprotocol.SessionTimelineOut{}, prob
		}
		selected := refDTO(entry.entries[idx].Event.Ref)
		out.SelectedRef = &selected
		out.Page = s.finalizeTimelinePage(page, entry.ref, filterKey(0, ""), nextOffset, more, false)
		return out, nil
	}

	offset := 0
	filter := filterKey(in.Turn, in.Query)
	if in.Cursor != "" {
		state, ok := s.takeCursor(in.Cursor, "timeline", filter, entry.ref)
		if !ok {
			return uiprotocol.SessionTimelineOut{}, problem(uiprotocol.CodeCursorStale, "游标已失效，请重新查询。", false)
		}
		offset = state.offset
	}
	page, nextOffset, more, prob := s.buildPage(ctx, entry, in.Turn, in.Query, offset, pageLimit(in.Limit))
	if prob != nil {
		return uiprotocol.SessionTimelineOut{}, prob
	}
	out.Page = s.finalizeTimelinePage(page, entry.ref, filter, nextOffset, more, false)
	return out, nil
}

func (s *Service) evidence(ctx context.Context, in uiprotocol.SessionEvidenceArgs) (uiprotocol.SessionEvidenceOut, *uiprotocol.Problem) {
	entry, prob := s.requireSnapshotCtx(ctx, in.SnapshotRef)
	if prob != nil {
		return uiprotocol.SessionEvidenceOut{}, prob
	}
	if in.Line < 1 {
		return uiprotocol.SessionEvidenceOut{}, problem(uiprotocol.CodeInvalidArgument, "line 必须是从 1 开始的原始行号。", false)
	}
	callID := in.CallID
	if in.CallIDRedacted {
		// 遮蔽后的 ID 无法还原，只按 line 与 turn 精确匹配。
		callID = ""
	}
	ev, ok := entry.snap.EventAt(session.EvidenceRef{
		SnapshotID: entry.snap.ID,
		Line:       in.Line,
		Turn:       in.Turn,
		CallID:     callID,
	})
	if !ok {
		return uiprotocol.SessionEvidenceOut{}, problem(uiprotocol.CodeEvidenceUnavailable, "该引用在快照中没有对应事件。", false)
	}
	if hidesBody(ev) {
		return uiprotocol.SessionEvidenceOut{}, problem(uiprotocol.CodeEvidenceUnavailable, "该行不提供正文。", false)
	}
	related := make([]uiprotocol.RelatedEntry, 0)
	for _, item := range entry.entries {
		if item.Event.Ref.Line != ev.Ref.Line {
			continue
		}
		for _, rel := range item.Related {
			related = append(related, relatedDTO(rel))
		}
		break
	}
	body, truncated := safeClip(ev.Raw, 32768)
	partialReason := ""
	if truncated {
		partialReason = "正文超过 32KiB，已截断展示。"
	}
	return uiprotocol.SessionEvidenceOut{
		SnapshotRef: entry.ref,
		Ref:         refDTO(ev.Ref),
		Locator: uiprotocol.Locator{
			Resource: entry.src.resource,
			Provider: safeText(entry.src.provider),
			NativeID: entry.src.publicNativeID(),
			LineKind: entry.lineKind,
			Line:     ev.Ref.Line,
		},
		Kind:              string(ev.Kind),
		Name:              safeText(ev.Name),
		Summary:           safeText(ev.Summary),
		Body:              body,
		Partial:           truncated,
		PartialReason:     partialReason,
		Status:            string(ev.Status),
		SourceType:        safeText(ev.SourceType),
		ExitCode:          ev.ExitCode,
		NoOutput:          ev.NoOutput,
		RecoveryAvailable: ev.RecoveryKey != "",
		RecoveryHint:      recoveryHint(ev.RecoveryKey),
		Related:           related,
	}, nil
}

// recoveryHint 只给不含宿主路径的只读说明；恢复身份本身不进入对外 DTO。
func recoveryHint(key string) string {
	if key == "" {
		return ""
	}
	if strings.ContainsAny(key, "/\\") {
		return "已记录恢复信息，宿主路径不随证据输出。"
	}
	return safeText(key)
}

// hidesBody 拒绝推理正文与加密内容进入证据输出。
func hidesBody(ev session.Event) bool {
	name := strings.ToLower(ev.Name + " " + ev.SourceType)
	return strings.Contains(name, "reasoning") || strings.Contains(name, "encrypted") || strings.Contains(name, "thinking")
}

func (s *Service) diagnose(ctx context.Context, in uiprotocol.DiagnosisLocalArgs) (uiprotocol.DiagnosisLocalOut, *uiprotocol.Problem) {
	entry, prob := s.requireSnapshotCtx(ctx, in.SnapshotRef)
	if prob != nil {
		return uiprotocol.DiagnosisLocalOut{}, prob
	}
	if in.Turn < 0 {
		return uiprotocol.DiagnosisLocalOut{}, problem(uiprotocol.CodeInvalidArgument, "turn 不能为负数。", false)
	}
	if in.Turn != 0 && !slices.Contains(entry.turnNumbers, in.Turn) {
		return uiprotocol.DiagnosisLocalOut{}, problem(uiprotocol.CodeInvalidArgument, "turn 在本快照中没有对应回合。", false)
	}
	report := diagnostic.Analyze(entry.snap, in.Turn)
	return uiprotocol.DiagnosisLocalOut{
		SnapshotRef:   entry.ref,
		SourceRef:     entry.src.ref,
		ContentDigest: entry.snap.ID,
		Turn:          report.Turn,
		Findings:      findingsDTO(report.Findings),
		Summary:       safeText(report.Summary),
	}, nil
}

// release 只释放本主体自己的快照与游标；不存在与旧句柄都返回 not_found，不区分他人是否存在。
func (s *Service) release(ctx context.Context, in uiprotocol.SessionReleaseArgs) (uiprotocol.SessionReleaseOut, *uiprotocol.Problem) {
	if strings.TrimSpace(in.SnapshotRef) == "" {
		return uiprotocol.SessionReleaseOut{}, problem(uiprotocol.CodeInvalidArgument, "snapshot_ref 必填。", false)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.snapshots[in.SnapshotRef]
	status := "not_found"
	if ok {
		delete(s.snapshots, in.SnapshotRef)
		s.held -= entry.bytes
		for ref, state := range s.cursors {
			if state.snapshotRef == in.SnapshotRef {
				delete(s.cursors, ref)
			}
		}
		status = "released"
	}
	return uiprotocol.SessionReleaseOut{SnapshotRef: in.SnapshotRef, Status: status}, nil
}

func (s *Service) requireSnapshot(ref string) (*snapshotEntry, *uiprotocol.Problem) {
	if strings.TrimSpace(ref) == "" {
		return nil, problem(uiprotocol.CodeInvalidArgument, "snapshot_ref 必填。", false)
	}
	entry, ok := s.lookupSnapshot(ref)
	if !ok {
		return nil, problem(uiprotocol.CodeSnapshotExpired, "快照已失效或不属于本实例，请重新打开。", false)
	}
	return entry, nil
}
