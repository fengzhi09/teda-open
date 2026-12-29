package tui

import (
	"context"
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"

	"teda/internal/uiprotocol"
)

// Candidate 是选择器里的一个候选条目。它只有协议身份与显示字段，不是执行授权。
type Candidate struct {
	Resource  Resource
	Provider  string
	ID        string
	Label     string
	Detail    string
	SourceRef string
	Openable  bool
	Hit       *uiprotocol.KnowledgeHit
	View      *uiprotocol.KnowledgeView
}

// Ref 是选中后记录的有类型引用；只交给只读查看，不是启动、安装或删除的授权。
type Ref struct {
	Operation Operation
	Resource  Resource
	Provider  string
	ID        string
	SourceRef string
}

// candidateMenu 是选择器与聊天即时候选层共用的代次与候选列表状态。
type candidateMenu struct {
	active     bool
	match      Match
	candidates []Candidate
	cursor     int
	offset     int
	gen        int
	loading    bool
	note       string
	gaps       []string
	cancel     context.CancelFunc
}

func (c *candidateMenu) cancelLookup() { cancelSlot(&c.cancel) }

func (c *candidateMenu) invalidate() {
	c.cancelLookup()
	c.gen++
	c.loading = false
}

func (c *candidateMenu) resetBase() {
	c.invalidate()
	c.active, c.match = false, Match{}
	c.candidates, c.gaps, c.note = nil, nil, ""
	c.cursor, c.offset = 0, 0
}

func (c *candidateMenu) beginLookup() (context.Context, context.CancelFunc, int) {
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	c.cancel = cancel
	c.gen++
	c.loading = true
	return ctx, cancel, c.gen
}

func (c *candidateMenu) clampCursor() {
	c.cursor = clampInt(c.cursor, 0, max(len(c.candidates)-1, 0))
}

func (c *candidateMenu) selected() (Candidate, bool) {
	if len(c.candidates) == 0 {
		return Candidate{}, false
	}
	return c.candidates[clampInt(c.cursor, 0, len(c.candidates)-1)], true
}

func (c *candidateMenu) move(delta int) bool {
	if len(c.candidates) == 0 {
		return false
	}
	c.cursor = clampInt(c.cursor+delta, 0, len(c.candidates)-1)
	return true
}

func (c *candidateMenu) renderRows(gapPrefix string, totalLimit, maxGaps, maxRows int) []string {
	lines := []string{}
	for _, gap := range c.gaps {
		if len(lines) >= maxGaps {
			break
		}
		lines = append(lines, gapPrefix+SafeText(gap))
	}
	avail := min(maxRows, max(totalLimit-len(lines), 0))
	if avail <= 0 || len(c.candidates) == 0 {
		return lines
	}
	c.offset = visibleOffset(c.offset, c.cursor, c.cursor, avail, len(c.candidates))
	for i := c.offset; i < len(c.candidates) && i < c.offset+avail; i++ {
		lines = append(lines, formatCandidateLine(c.candidates[i], i == c.cursor))
	}
	return lines
}

func formatCandidateLine(cand Candidate, selected bool) string {
	return selectMark(selected) + SafeText(cand.Provider+" "+cand.Label+"  "+cand.Detail)
}

type completionInput interface {
	Value() string
	SetValue(string)
	SetCursor(int)
}

func applyTypeCompletion(in completionInput, match Match, id string) bool {
	value := in.Value()
	start := match.Span[0] + 2
	end := start + len(match.TypePrefix)
	if start < 0 || end > len(value) || value[start:end] != match.TypePrefix {
		return false
	}
	next := value[:start] + id + value[end:]
	in.SetValue(next)
	in.SetCursor(len([]rune(next[:start+len(id)])))
	return true
}

// selectorState 是选择语法的运行状态。gen 是请求代次：取消、换类型、改写输入、关闭或退出都会让它失效。
type selectorState struct {
	candidateMenu
	errText string
	lastRef *Ref
}

type lookupMsg struct {
	gen        int
	candidates []Candidate
	gaps       []string
}

type contentMsg struct {
	gen int
	out uiprotocol.ContentViewOut
	err error
}

type fetchMsg struct {
	gen  int
	out  uiprotocol.KnowledgeFetchOut
	cand Candidate
	err  error
}

// byteOffset 把输入框的光标位置（按字符计）换算成字节偏移。
func byteOffset(text string, runePos int) int {
	if runePos <= 0 {
		return 0
	}
	count := 0
	for i := range text {
		if count == runePos {
			return i
		}
		count++
	}
	return len(text)
}

// invalidateSelector 取消在途请求并推进代次，使任何已排队的旧回执失效。
func (m *model) invalidateSelector() { m.picker.selector.invalidate() }

// closeSelector 只关闭搜索，保留输入草稿。
func (m *model) closeSelector(status string) {
	m.picker.selector.resetBase()
	m.picker.selector.errText = ""
	m.refilterPicker()
	m.status = status
}

// syncSelector 依据当前输入与光标重新匹配；返回是否处于打开状态以及可能的异步命令。
func (m *model) syncSelector() (bool, tea.Cmd) {
	value := m.picker.input.Value()
	match, ok := MatchCommand(value, byteOffset(value, m.picker.input.Position()))
	st := &m.picker.selector
	if !ok {
		if st.active {
			m.closeSelector("已退出选择语法搜索")
		}
		return false, nil
	}
	if st.active && st.match == match {
		return true, nil
	}
	st.resetBase()
	st.active, st.match, st.errText = true, match, ""
	m.refilterPicker()
	switch {
	case match.Resource == "" && match.TypePrefix != "":
		for _, def := range resourcesWithPrefix(match.TypePrefix) {
			st.candidates = append(st.candidates, Candidate{
				Resource: def.name, Provider: "对象", ID: string(def.name),
				Label: string(def.name), Detail: def.label,
			})
		}
		st.note = "补全对象名：↑↓ 选择，Enter 采纳"
	case match.Operation == OpHelp:
		st.note = helpNote(match.Resource)
	case match.Resource == "":
		st.note = "请先输入对象名：" + strings.Join(resourceNames(), " ")
	case !comboWired(match.Operation, match.Resource):
		st.note = notWiredNote(match.Operation, match.Resource)
	default:
		return true, m.startLookup(match)
	}
	m.status = st.note
	return true, nil
}

var protocolResources = map[Resource]string{
	ResSession: uiprotocol.ResourceSession,
	ResFile:    uiprotocol.ResourceFile,
	ResSkill:   uiprotocol.ResourceSkill,
	ResKg:      uiprotocol.ResourceKnowledge,
}

func protocolResource(res Resource) string { return protocolResources[res] }

func sourceCandidate(item uiprotocol.SourceItem) Candidate {
	label := firstNonEmpty(item.Title, item.Label, item.NativeID)
	detail := item.Label
	if item.Resource == uiprotocol.ResourceSession {
		parts := []string{}
		if item.Label != "" && item.Label != label {
			parts = append(parts, item.Label)
		}
		if item.NativeID != "" && item.NativeID != label && item.NativeID != item.Label {
			parts = append(parts, "#"+item.NativeID)
		}
		if !item.Openable || strings.TrimSpace(item.SourceRef) == "" {
			parts = append(parts, "仅元数据（不可直接打开）")
		} else {
			parts = append(parts, "可只读查看")
		}
		detail = strings.Join(parts, " · ")
	}
	return Candidate{
		Resource: Resource(item.Resource), Provider: item.Provider, ID: item.NativeID,
		Label: label, Detail: detail,
		SourceRef: item.SourceRef, Openable: item.Openable,
	}
}

func kgCandidate(hit uiprotocol.KnowledgeHit, view uiprotocol.KnowledgeView) Candidate {
	hitCopy, viewCopy := hit, view
	return Candidate{
		Resource: ResKg, Provider: "kg", ID: hit.EvidenceRef, Label: hit.Title,
		Detail: fmt.Sprintf("%s · 验证 %s/%s/%s · %s", hit.Source.Locator,
			hit.Validation.SourceFaithfulness, hit.Validation.ProfessionalCorrectness,
			hit.Validation.TaskApplicability, hit.Reason),
		Openable: true, Hit: &hitCopy, View: &viewCopy,
	}
}

// validateResourceLookup 统一做知识源与协议资源的前置校验，空关键词的知识检索不发请求。
func validateResourceLookup(res Resource, query string, kgConfigured bool) (protoRes, gap string) {
	if res == ResKg {
		if strings.TrimSpace(query) == "" {
			return "", "知识检索需要关键词，本轮不发起请求"
		}
		if !kgConfigured {
			return "", "知识源未接入：后台未登记知识服务"
		}
	}
	return protocolResource(res), ""
}

// fetchResourceCandidates 统一执行来源列举与知识检索，返回候选列表与缺口说明。
func fetchResourceCandidates(ctx context.Context, client caller, res Resource, protoRes, query string, noteNextCursor bool) ([]Candidate, []string) {
	out, gaps := []Candidate{}, []string{}
	if res == ResKg {
		var resp uiprotocol.KnowledgeSearchOut
		if err := client.Call(ctx, uiprotocol.FuncKnowledgeSearch, uiprotocol.KnowledgeSearchArgs{Query: query}, &resp); err != nil {
			return out, []string{"知识检索失败：" + err.Error()}
		}
		for _, hit := range resp.Result.Items {
			out = append(out, kgCandidate(hit, resp.Result.View))
		}
		if resp.Result.Status == "empty" {
			gaps = append(gaps, "知识检索没有命中")
		}
		if noteNextCursor && resp.Result.NextCursor != nil {
			gaps = append(gaps, "当前展示前 20 条知识候选，请缩小关键词继续检索。")
		}
		for _, reason := range resp.Result.PartialReasons {
			gaps = append(gaps, "知识结果缺口："+SafeText(reason))
		}
		for _, limit := range resp.Result.Limitations {
			gaps = append(gaps, "知识结果限制："+SafeText(limit))
		}
		return out, gaps
	}
	resp, err := listSourcePages(ctx, client, uiprotocol.SourcesListArgs{Resource: protoRes, Query: query, Limit: pageLimit})
	if err != nil {
		return out, []string{"来源列举失败：" + err.Error()}
	}
	for _, item := range resp.Items {
		out = append(out, sourceCandidate(item))
	}
	if resp.Partial {
		gaps = append(gaps, "结果可能不全："+SafeText(resp.PartialReason))
	}
	for _, status := range resp.Providers {
		if status.Partial {
			gaps = append(gaps, status.Provider+" 结果可能不全："+SafeText(status.Message))
		} else if status.Status != "" && status.Status != "ok" {
			gaps = append(gaps, status.Provider+" 状态异常："+SafeText(firstNonEmpty(status.Message, status.Status)))
		}
	}
	if res == ResSession && len(out) == 0 && len(gaps) == 0 {
		if summary := formatSessionProviderStatuses(resp.Providers); summary != "" {
			gaps = append(gaps, "当前工作区来源状态："+summary)
		} else {
			gaps = append(gaps, "当前工作区没有匹配的会话历史")
		}
	}
	return out, gaps
}

// startLookup 登记取消函数后异步向后台要候选；关键词为空的知识检索不发起任何请求。
func (m *model) startLookup(match Match) tea.Cmd {
	st := &m.picker.selector
	query := match.queryOrID()
	resource, gap := validateResourceLookup(match.Resource, query, m.caps.Knowledge.Configured)
	if gap != "" {
		st.gaps = append(st.gaps, gap)
		m.status = gap
		return nil
	}
	if resource == "" {
		st.note = notWiredNote(match.Operation, match.Resource)
		m.status = st.note
		return nil
	}
	ctx, cancel, gen := st.beginLookup()
	client := m.client
	return func() tea.Msg {
		defer cancel()
		out, gaps := fetchResourceCandidates(ctx, client, match.Resource, resource, query, true)
		return lookupMsg{gen: gen, candidates: out, gaps: gaps}
	}
}

func (m *model) applyLookup(msg lookupMsg) {
	st := &m.picker.selector
	if !st.active || msg.gen != st.gen {
		return
	}
	st.loading = false
	st.candidates = append(st.candidates, msg.candidates...)
	st.gaps = append(st.gaps, msg.gaps...)
	st.clampCursor()
	m.ensureSelectorVisible(m.selectorRows())
	m.status = fmt.Sprintf("%s %s 命中 %d 个候选", opLabel(st.match.Operation), st.match.Resource, len(st.candidates))
}

func (m *model) selectorRows() int {
	rows := max(m.listHeight()-4, 1)
	return max(rows-min(len(m.picker.selector.gaps), max(rows-1, 0)), 1)
}

func (m *model) ensureSelectorVisible(rows int) {
	st := &m.picker.selector
	st.offset = visibleOffset(st.offset, st.cursor, st.cursor, rows, len(st.candidates))
}

func (m *model) moveSelectorSelection(delta int) {
	if m.picker.selector.move(delta) {
		m.ensureSelectorVisible(m.selectorRows())
	}
}

func (m *model) setRef(ref Ref) {
	copied := ref
	m.picker.selector.lastRef = &copied
}

func refText(cand Candidate) string {
	return string(cand.Resource) + " " + cand.Provider + " " + cand.ID
}

// openSelectorSelection 按操作处理选中的候选：list 与 use 只记录引用，view 才只读查看。
func (m *model) openSelectorSelection() (tea.Model, tea.Cmd) {
	st := &m.picker.selector
	cand, ok := st.selected()
	if !ok {
		m.status = "没有可选的候选"
		return m, nil
	}
	if st.match.Resource == "" && st.match.TypePrefix != "" && cand.Provider == "对象" {
		return m.adoptTypeCompletion(cand)
	}
	switch st.match.Operation {
	case OpList, OpUse:
		m.setRef(Ref{Operation: st.match.Operation, Resource: cand.Resource, Provider: cand.Provider, ID: cand.ID, SourceRef: cand.SourceRef})
		if st.match.Operation == OpList {
			m.status = "已记录引用 " + refText(cand)
		} else {
			m.status = "已选用引用 " + refText(cand) + "；仅记录引用，不启动 Agent、不安装插件、不删除文件"
		}
		return m, nil
	case OpView:
		return m.viewCandidate(cand)
	}
	m.status = notWiredNote(st.match.Operation, cand.Resource)
	return m, nil
}

// adoptTypeCompletion 把选中的对象名写回输入框，只替换类型范围，光标右侧文本原样保留。
func (m *model) adoptTypeCompletion(cand Candidate) (tea.Model, tea.Cmd) {
	if !applyTypeCompletion(&m.picker.input, m.picker.selector.match, cand.ID) {
		m.status = "补全位置已失效，请重新输入"
		return m, nil
	}
	_, cmd := m.syncSelector()
	return m, cmd
}

// viewCandidate 对明确选中的条目做只读查看；文件与技能交给后台 content.view，知识交给后台 fetch 复核。
func (m *model) viewCandidate(cand Candidate) (tea.Model, tea.Cmd) {
	st := &m.picker.selector
	switch cand.Resource {
	case ResSession:
		if !cand.Openable || strings.TrimSpace(cand.SourceRef) == "" {
			m.status = cand.Provider + " 只提供元数据，没有可只读打开的来源引用"
			return m, nil
		}
		m.invalidateSelector()
		m.picker.input.Blur()
		m.mode = modeTimeline
		return m, m.startOpen(cand.SourceRef)
	case ResFile, ResSkill:
		if strings.TrimSpace(cand.SourceRef) == "" {
			m.status = "该候选没有后台授予的来源引用，无法只读查看"
			return m, nil
		}
		st.cancelLookup()
		ctx, cancel, gen := st.beginLookup()
		m.status = "正在只读查看 " + SafeText(cand.Label)
		return m, callRPC(ctx, cancel, m.client, uiprotocol.FuncContentView,
			uiprotocol.ContentViewArgs{SourceRef: cand.SourceRef},
			func(out uiprotocol.ContentViewOut, err error) tea.Msg {
				return contentMsg{gen: gen, out: out, err: err}
			})
	case ResKg:
		if cand.Hit == nil || cand.View == nil {
			m.status = "该知识条目缺少选中时的视图信息，无法精读"
			return m, nil
		}
		st.cancelLookup()
		ctx, cancel, gen := st.beginLookup()
		m.status = "正在精读并重新校验授权、版本与摘要"
		return m, callRPC(ctx, cancel, m.client, uiprotocol.FuncKnowledgeFetch,
			uiprotocol.KnowledgeFetchArgs{Hit: *cand.Hit, View: *cand.View},
			func(out uiprotocol.KnowledgeFetchOut, err error) tea.Msg {
				return fetchMsg{gen: gen, out: out, cand: cand, err: err}
			})
	}
	m.status = notWiredNote(OpView, cand.Resource)
	return m, nil
}

func (m *model) applyContent(msg contentMsg) {
	st := &m.picker.selector
	if msg.gen != st.gen {
		return
	}
	st.loading = false
	if msg.err != nil {
		m.status = "只读查看失败：" + msg.err.Error()
		return
	}
	origin := []string{
		fmt.Sprintf("标签：%s · 原文 %d 字节", SafeText(msg.out.Label), msg.out.SizeBytes),
		"本视图是界面过滤控制序列后的显示文本，字节数与原文不同",
	}
	if msg.out.Partial {
		origin = append(origin, "partial："+SafeText(msg.out.PartialReason))
	}
	m.openReader(msg.out.Label, origin, SafeText(msg.out.Body))
}

func (m *model) applyFetch(msg fetchMsg) {
	st := &m.picker.selector
	if msg.gen != st.gen {
		return
	}
	st.loading = false
	if msg.err != nil {
		m.status = "精读失败：" + msg.err.Error()
		return
	}
	out := msg.out.Result
	origin := []string{
		"出处：" + SafeText(out.Source.Locator) + " · 上游版本 " + SafeText(out.Source.UpstreamVersion),
		"摘要：span " + shortDigest(out.Source.SpanDigest) + " · content " + shortDigest(out.Source.ContentDigest),
		"验证：" + SafeText(out.Validation.SourceFaithfulness) + "/" + SafeText(out.Validation.ProfessionalCorrectness) + "/" + SafeText(out.Validation.TaskApplicability) + " · 资格 " + SafeText(out.Eligibility),
		"校验时间：" + SafeText(out.CheckedAt) + " · 记录 " + SafeText(out.Validation.RecordRef),
	}
	m.openReader(msg.cand.Label, origin, SafeText(out.Text))
}

func shortDigest(digest string) string {
	if len(digest) > 19 {
		return digest[:19] + "…"
	}
	return digest
}

func (m *model) selectorHeader() string {
	st := &m.picker.selector
	if st.note != "" {
		return st.note
	}
	prefix := opLabel(st.match.Operation) + " " + string(st.match.Resource)
	if st.loading {
		return prefix + " 正在读取候选…"
	}
	if len(st.candidates) == 0 {
		return prefix + " 没有匹配的候选"
	}
	return fmt.Sprintf("%s %d 个候选，↑↓ 选择，Enter 采纳", prefix, len(st.candidates))
}

func (m *model) selectorBodyLines(limit int) []string {
	limit = max(limit, 1)
	return m.picker.selector.renderRows("缺口：", limit, max(limit-1, 0), m.selectorRows())
}
