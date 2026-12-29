package backend

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"teda/internal/sessioncatalog"
	"teda/internal/uiprotocol"
)

// 来源登记的内部形态。
const (
	kindAllowFile   = "allow_file"
	kindProvider    = "provider"
	kindRootFile    = "root_file"
	kindSkill       = "skill"
	kindChatHistory = "chat_history"
)

type source struct {
	ref          string
	resource     string
	provider     string
	nativeID     string
	title        string
	label        string
	capabilities []string
	openable     bool

	kind     string
	handle   *os.File
	root     string
	rel      string
	path     string
	size     int64
	scope    *os.Root
	identity os.FileInfo
}

func (s *source) publicNativeID() string {
	if s.kind == kindChatHistory {
		return chatHistoryPublicID(s.nativeID)
	}
	return safeText(s.nativeID)
}

func (s *source) item() uiprotocol.SourceItem {
	return uiprotocol.SourceItem{
		SourceRef:    s.ref,
		Resource:     s.resource,
		Provider:     safeText(s.provider),
		NativeID:     s.publicNativeID(),
		Title:        safeText(s.title),
		Label:        safeText(s.label),
		Capabilities: s.capabilities,
		Openable:     s.openable,
	}
}

// registerAllowFile 登记一个启动时已核验的精确单文件授权，不授权其父目录。
func (s *Service) registerAllowFile(handle *os.File, abs string, size int64) {
	resource := uiprotocol.ResourceFile
	caps := []string{"view"}
	if sessionResource(abs) {
		resource = uiprotocol.ResourceSession
		caps = []string{"open", "timeline", "evidence", "diagnose"}
	}
	name := filepath.Base(abs)
	s.addSource(&source{
		resource:     resource,
		provider:     "allow_file",
		nativeID:     name,
		title:        name,
		label:        name,
		capabilities: caps,
		openable:     true,
		kind:         kindAllowFile,
		handle:       handle,
		path:         abs,
		size:         size,
	})
}

// sourceKey 是稳定来源身份；同一来源重复列举时复用同一个 source_ref。
func sourceKey(src *source) string {
	return strings.Join([]string{src.kind, src.provider, src.nativeID, src.path, src.root, src.rel}, "\x00")
}

// addSource 分配不可猜的 source_ref；同一稳定身份复用既有引用，登记满额时拒绝新增。
func (s *Service) addSource(src *source) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := sourceKey(src)
	if ref, ok := s.sourceIndex[key]; ok {
		if _, alive := s.sources[ref]; alive {
			src.ref = ref
			return ref
		}
		delete(s.sourceIndex, key)
	}
	if s.closed || len(s.sources) >= MaxSources {
		return ""
	}
	if src.kind == kindProvider && src.provider != "mcode" && src.openable {
		dir := filepath.Dir(src.path)
		scope := s.scopes[dir]
		if scope == nil {
			var err error
			scope, err = os.OpenRoot(dir)
			if err != nil {
				return ""
			}
			s.scopes[dir] = scope
		}
		handle, err := scope.Open(filepath.Base(src.path))
		if err != nil {
			return ""
		}
		identity, err := handle.Stat()
		handle.Close()
		if err != nil || !identity.Mode().IsRegular() {
			return ""
		}
		src.scope, src.identity = scope, identity
	}
	src.ref = "src-" + randomHex(12)
	s.sources[src.ref] = src
	s.sourceIndex[key] = src.ref
	return src.ref
}

func (s *Service) lookupSource(ref string) (*source, bool) {
	return lockedLookup(&s.mu, s.sources, ref)
}

// initialSourceRefs 返回启动时登记的 allow-file 引用。
func (s *Service) initialSourceRefs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []string{}
	for _, src := range s.sources {
		if src.kind == kindAllowFile {
			out = append(out, src.ref)
		}
	}
	return out
}

// listSources 列举某一类资源。query 只是字面匹配数据，后台不解析其中的命令语义。
func (s *Service) listSources(ctx context.Context, in uiprotocol.SourcesListArgs) (uiprotocol.SourcesListOut, *uiprotocol.Problem) {
	needle := strings.ToLower(strings.TrimSpace(in.Query))
	var items []uiprotocol.SourceItem
	var providers []uiprotocol.ProviderStatus
	partial := false
	reason := ""

	filter := in.Resource + "|" + needle
	var state *cursorState
	if in.Cursor != "" {
		// 续页只读同一冻结候选页，不再重新枚举，避免来源修订导致跳项或重复。
		st, ok := s.takeCursor(in.Cursor, "sources", filter, "")
		if !ok {
			return uiprotocol.SourcesListOut{}, problem(uiprotocol.CodeCursorStale, "游标已失效，请重新列举。", false)
		}
		state = st
		items, providers, partial, reason = st.items, st.providers, st.partial, st.reason
	} else {
		switch in.Resource {
		case uiprotocol.ResourceSession:
			list, statuses, p, r := s.listSessions(ctx, needle)
			items, providers, partial, reason = list, statuses, p, r
		case uiprotocol.ResourceFile:
			list, p, r := s.listFiles(ctx, needle)
			items, partial, reason = list, p, r
		case uiprotocol.ResourceSkill:
			list, p, r := s.listSkills(ctx, needle)
			items, partial, reason = list, p, r
		default:
			return uiprotocol.SourcesListOut{}, problem(uiprotocol.CodeInvalidArgument, "resource 只接受 session、file 或 skill。", false)
		}

		// 启动授权的精确文件始终参与 session 与 file 列举。
		if in.Resource == uiprotocol.ResourceSession || in.Resource == uiprotocol.ResourceFile {
			s.mu.Lock()
			for _, src := range s.sources {
				if src.kind == kindAllowFile && src.resource == in.Resource && matches(needle, src.label) {
					items = append(items, src.item())
				}
			}
			s.mu.Unlock()
		}
		if items == nil {
			items = []uiprotocol.SourceItem{}
		}
	}

	offset := 0
	if state != nil {
		offset = state.offset
	}
	limit := pageLimit(in.Limit)
	if offset > len(items) {
		return uiprotocol.SourcesListOut{}, problem(uiprotocol.CodeCursorStale, "游标已失效，请重新列举。", false)
	}
	end := offset + limit
	next := ""
	if end < len(items) {
		next = s.putCursor(&cursorState{
			owner:     "sources",
			filter:    filter,
			offset:    end,
			items:     items,
			providers: providers,
			partial:   partial,
			reason:    reason,
		})
	} else {
		end = len(items)
	}
	return uiprotocol.SourcesListOut{
		Items:         items[offset:end],
		Providers:     providers,
		Partial:       partial,
		PartialReason: reason,
		NextCursor:    next,
	}, nil
}

func (s *Service) sessionProviders() []sessioncatalog.Provider {
	if len(s.cfg.Providers) > 0 {
		return s.cfg.Providers
	}
	return sessioncatalog.Default().Providers
}

func (s *Service) listSessions(ctx context.Context, needle string) ([]uiprotocol.SourceItem, []uiprotocol.ProviderStatus, bool, string) {
	catalog := &sessioncatalog.Catalog{Providers: s.sessionProviders(), Timeout: sessioncatalog.DefaultTimeout}
	result := catalog.List(ctx, s.cfg.Workspace)

	items := []uiprotocol.SourceItem{}
	statuses := make([]uiprotocol.ProviderStatus, 0, len(result.Statuses))
	partial := false
	for _, st := range result.Statuses {
		status := "ok"
		message := st.Note
		if st.Err != nil {
			status = "unavailable"
			message = "来源当前不可用，未取得条目。"
			partial = true
		}
		statuses = append(statuses, uiprotocol.ProviderStatus{
			Provider: safeText(st.Provider),
			Status:   status,
			Message:  safeText(message),
			Partial:  st.Err != nil,
		})
	}
	for _, entry := range result.Entries {
		if strings.TrimSpace(entry.ID) == "" || (entry.CWD != "" && filepath.Clean(entry.CWD) != filepath.Clean(s.cfg.Workspace)) {
			continue
		}
		// query 对 provider 条目同样生效，过滤发生在排序与分页之前。
		if !matches(needle, entry.Title) && !matches(needle, entry.ID) && !matches(needle, filepath.Base(entry.Path)) {
			continue
		}
		label := entry.Title
		if entry.Path != "" {
			label = filepath.Base(entry.Path)
		}
		src := &source{
			resource:     uiprotocol.ResourceSession,
			provider:     entry.Provider,
			nativeID:     entry.ID,
			title:        entry.Title,
			label:        label,
			capabilities: []string{"open", "timeline", "evidence", "diagnose"},
			openable:     entry.Openable,
			kind:         kindProvider,
			path:         entry.Path,
		}
		if entry.CWD == "" && entry.Provider != "mcode" {
			src.openable = false
		}
		if entry.Provider == "mcode" {
			src.path = ""
		}
		ref := s.addSource(src)
		if ref == "" {
			partial = true
			continue
		}
		items = append(items, src.item())
	}
	localItems, localStatus, localPartial := s.listChatHistorySources(needle)
	items = append(items, localItems...)
	if len(localItems) > 0 || localStatus.Partial || localStatus.Status == "unavailable" {
		statuses = append(statuses, localStatus)
	}
	partial = partial || localPartial
	reason := ""
	if partial {
		reason = "部分来源不可用或登记已满，结果可能不全。"
	}
	return items, statuses, partial, reason
}

func (s *Service) listFiles(ctx context.Context, needle string) ([]uiprotocol.SourceItem, bool, string) {
	items := []uiprotocol.SourceItem{}
	partial := false
	reason := ""
	for _, root := range s.roots {
		result, err := sessioncatalog.SearchFiles(ctx, root, needle)
		if err != nil {
			if ctx.Err() != nil {
				return nil, false, ""
			}
			partial = true
			reason = "部分授权根不可读，结果可能不全。"
			continue
		}
		if result.Truncated {
			partial = true
			reason = result.Partial
		}
		for _, entry := range result.Entries {
			src := &source{
				resource:     uiprotocol.ResourceFile,
				provider:     "workspace",
				nativeID:     entry.Rel,
				title:        filepath.Base(entry.Rel),
				label:        filepath.Base(entry.Rel),
				capabilities: []string{"view"},
				openable:     true,
				kind:         kindRootFile,
				root:         root,
				rel:          entry.Rel,
				size:         entry.Size,
			}
			ref := s.addSource(src)
			if ref == "" {
				partial = true
				return items, partial, reason
			}
			items = append(items, src.item())
		}
	}
	return items, partial, reason
}

func (s *Service) listSkills(ctx context.Context, needle string) ([]uiprotocol.SourceItem, bool, string) {
	items := []uiprotocol.SourceItem{}
	if len(s.skillRoots) == 0 {
		return items, false, ""
	}
	result, err := sessioncatalog.ListSkills(ctx, s.skillRoots)
	if err != nil {
		if ctx.Err() != nil {
			return nil, false, ""
		}
		return items, true, "技能根目录当前不可读，结果可能不全。"
	}
	for _, entry := range result.Entries {
		if !matches(needle, entry.Name) {
			continue
		}
		rel, relErr := filepath.Rel(entry.Root, entry.Path)
		if relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		src := &source{
			resource:     uiprotocol.ResourceSkill,
			provider:     "skill",
			nativeID:     entry.Name,
			title:        entry.Name,
			label:        entry.Name,
			capabilities: []string{"view"},
			openable:     true,
			kind:         kindSkill,
			root:         entry.Root,
			rel:          rel,
		}
		ref := s.addSource(src)
		if ref == "" {
			return items, true, "登记已满，结果可能不全。"
		}
		items = append(items, src.item())
	}
	return items, result.Truncated, result.Partial
}

func matches(needle, value string) bool {
	if needle == "" {
		return true
	}
	return strings.Contains(strings.ToLower(value), needle)
}

func pageLimit(limit int) int {
	if limit <= 0 {
		return DefaultPageLimit
	}
	if limit > MaxPageLimit {
		return MaxPageLimit
	}
	return limit
}
