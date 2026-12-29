package session

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// reExitCode 匹配工具回执里的纯文本退出码。
var reExitCode = regexp.MustCompile(`Process exited with code (-?\d+)`)

type parseState struct {
	turn int
	// allocated 是已分配过的最大回合序号，只增不减；晚到的旧 turn_id 记录把 turn
	// 改回旧序号时，新回合仍然从最大已分配序号之后取号，不会复用已有序号。
	allocated   int
	turnHasUser bool
	turnClosed  bool
	// turnIDs 把记录上显式的 turn_id 映射到回合序号，相同 turn_id 永远归同一回合。
	turnIDs map[string]int
	// opened 表示已经开启过回合；头部与孤立记录归入第 1 回合但不占用序号。
	opened bool
	// lastUserLine 与 activeSinceUser 只在缺少 turn_id 的旧日志里用来区分
	// “同一条用户输入的镜像”和“真实的新用户输入”。
	lastUserLine    int
	lastUserSource  string
	lastUserDigest  [sha256.Size]byte
	activeSinceUser bool
	sawHead         bool
	rawBudget       int
	// unknownTypeGaps 把「回合 + 类别 + 类型名」映射到 unknownTypeOrder 的下标，
	// 同一回合的同一种未知类型只保留一条缺口。
	unknownTypeGaps  map[unknownTypeKey]int
	unknownTypeOrder []unknownTypeGap
}

// unknownTypeKey 标识一条可合并的未知类型缺口：回合、类别（顶层或 payload）与类型名。
type unknownTypeKey struct {
	turn     int
	category string
	typeName string
}

// unknownTypeGap 记录一条已合并缺口在 s.Gaps 中的下标及其出现范围。
type unknownTypeGap struct {
	index     int
	category  string
	typeName  string
	count     int
	firstLine int
	lastLine  int
}

const (
	gapTopType     = "top"
	gapPayloadType = "payload"
)

// parse 把冻结的字节切成行并生成事件。行号从 1 开始，与原文件一致。
func (s *Snapshot) parse(buf []byte) {
	_ = s.parseCtx(context.Background(), buf)
}

// parseCtx 与 parse 相同，但在解析循环中响应 ctx 取消；取消时返回错误，调用方必须丢弃该快照。
func (s *Snapshot) parseCtx(ctx context.Context, buf []byte) error {
	s.byLine = []int32{-1}
	st := parseState{rawBudget: rawBudgetBytes, turnIDs: map[string]int{}}
	line := 0
	rest := buf
	for len(rest) > 0 {
		line++
		if line%256 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		s.byLine = append(s.byLine, -1)
		idx := bytes.IndexByte(rest, '\n')
		unterminated := idx < 0
		var raw []byte
		if unterminated {
			raw = bytes.TrimSuffix(rest, []byte("\r"))
			rest = nil
		} else {
			raw = bytes.TrimSuffix(rest[:idx], []byte("\r"))
			rest = rest[idx+1:]
		}
		if len(raw) > MaxLineBytes {
			s.Gaps = append(s.Gaps, Gap{
				Ref:     EvidenceRef{SnapshotID: s.ID, Line: line},
				Message: fmt.Sprintf("第 %d 行超过单行上限 %d 字节，未解析", line, MaxLineBytes),
			})
			continue
		}
		if len(bytes.TrimSpace(raw)) == 0 {
			continue
		}
		var top map[string]any
		if err := json.Unmarshal(raw, &top); err != nil {
			msg := fmt.Sprintf("第 %d 行不是合法 JSON，已跳过", line)
			if unterminated {
				msg = fmt.Sprintf("第 %d 行没有以换行结束且不是完整 JSON，按半行处理，未解析", line)
			}
			s.Gaps = append(s.Gaps, Gap{Ref: EvidenceRef{SnapshotID: s.ID, Line: line}, Message: msg})
			continue
		}
		if unterminated {
			s.Gaps = append(s.Gaps, Gap{
				Ref:     EvidenceRef{SnapshotID: s.ID, Line: line},
				Message: fmt.Sprintf("第 %d 行没有以换行结束，内容是完整 JSON，已保留有效事实并标记为读取边界", line),
			})
		}
		ev := s.buildEvent(line, top, raw, &st)
		s.Events = append(s.Events, ev)
		s.byLine[line] = int32(len(s.Events) - 1)
	}
	s.Lines = line
	// 合并后的缺口在全部行读完后定稿：只有出现多次的才改写文案，单次缺口保持原状。
	for _, e := range st.unknownTypeOrder {
		if e.count > 1 {
			s.Gaps[e.index].Message = unknownTypeMessage(e.category, e.typeName, e.firstLine, e.lastLine, e.count)
		}
	}
	if !st.sawHead {
		ref := EvidenceRef{SnapshotID: s.ID}
		if len(s.Events) > 0 {
			ref = s.Events[0].Ref
		}
		s.Gaps = append(s.Gaps, Gap{Ref: ref, Message: "文件缺少 session_meta 头记录，会话身份与工作目录等头部事实可能不完整；已保留其余记录的事实"})
	}
	s.resolveCalls()
	return nil
}

func (s *Snapshot) buildEvent(line int, top map[string]any, raw []byte, st *parseState) Event {
	typ, _ := top["type"].(string)
	payload, _ := top["payload"].(map[string]any)
	ptyp := typ
	if payload != nil {
		if v, ok := payload["type"].(string); ok && v != "" {
			ptyp = v
		}
	} else {
		payload = top
	}
	kind, name := classify(typ, ptyp, payload)
	tool := name
	name = SafeText(Redact(name))
	callID := callIDOf(payload, top)
	turnID := turnIDOf(payload, top)
	unknownTop := !knownTopType(typ)
	unknownPayload := ptyp != typ && !knownPayloadType(ptyp)

	// 回合归属：显式 turn_id 优先，同一 turn_id 的记录（task_started、turn_context、
	// 用户消息镜像、调用与回执、task_complete）必须落在同一回合，不能各自计数。
	mirrorOf := 0
	userSource := ""
	var userDigest [sha256.Size]byte
	if kind == User {
		userSource = mirrorSourceOf(typ, ptyp, payload)
		userDigest = userContentDigest(payload)
	}
	switch {
	case turnID != "":
		if n, ok := st.turnIDs[turnID]; ok {
			st.turn, st.opened = n, true
		} else {
			st.turn = st.next()
			st.turnIDs[turnID] = st.turn
			st.turnHasUser, st.turnClosed = false, false
		}
		if kind == User {
			st.turnHasUser = true
		}
	case isTurnStart(typ, ptyp):
		st.turn = st.next()
		st.turnHasUser, st.turnClosed = false, false
	case kind == User:
		switch {
		case !st.opened:
			st.turn = st.next()
		case st.turnClosed || (st.turnHasUser && st.activeSinceUser):
			// 回合已结束，或上一条用户输入之后已有活动，这是真实的新用户输入。
			st.turn = st.next()
			st.turnClosed = false
		case st.turnHasUser && userSource != "" && st.lastUserSource != "" &&
			userSource != st.lastUserSource && userDigest == st.lastUserDigest:
			// 只有两种已知来源、内容相同的相邻用户记录才是同一条输入的镜像。
			mirrorOf = st.lastUserLine
		case st.turnHasUser:
			// 来源相同或内容不同的相邻用户记录无法确证为镜像，按真实的新输入开启回合。
			st.turn = st.next()
			st.turnClosed = false
		}
		st.turnHasUser = true
	}
	// 回合尚未开启时的记录（头部、孤立记录）归入第 1 回合，但不占用回合序号。
	turn := st.turn
	if turn == 0 {
		turn = 1
	}
	if isTurnEnd(ptyp) {
		st.turnClosed = true
	}
	if kind == User {
		st.lastUserLine, st.activeSinceUser = line, false
		st.lastUserSource, st.lastUserDigest = userSource, userDigest
	} else if kind != Meta {
		st.activeSinceUser = true
	}
	if typ == "session_meta" || ptyp == "session_meta" {
		st.sawHead = true
	}

	if kind == Meta {
		s.absorbMeta(typ, ptyp, payload, top)
	}

	var code *int
	status := Status("")
	noOutput := false
	switch kind {
	case Result:
		code = exitCodeOf(payload)
		status = resultStatus(payload, code)
		noOutput = outputIsEmpty(payload)
	case Call:
		status = Pending
	case Error:
		status = Failed
	case Interrupted:
		status = Cancelled
	}
	if kind == Call || kind == Result {
		switch {
		case hasAny(ptyp, "aborted", "interrupt", "cancel"):
			status = Cancelled
		case hasAny(ptyp, "denied", "rejected"):
			status = Denied
		case hasAny(ptyp, "timeout", "timed_out"):
			status = TimedOut
		}
	}

	recovery := ""
	if kind == Call {
		ref := commandOf(payload)
		// 有效工作目录优先取调用参数里解码出的 workdir/cwd，其次取记录外层，最后回退快照工作区。
		cwd := ref.workdir
		if cwd == "" {
			cwd = firstString(payload, payloadWorkdirKeys)
		}
		if cwd == "" {
			cwd = s.CWD
		}
		recovery = recoveryKey(tool, ref, cwd)
	}

	summary := summarize(payloadText(payload))
	rawText := SafeText(Redact(string(raw)))
	limit := MaxRawBytes
	if st.rawBudget <= 0 {
		limit = rawShortBytes
	}
	rawText = truncateBytes(rawText, limit)
	st.rawBudget -= len(rawText)
	if excludesBody(kind, name, typ, ptyp, payload) {
		rawText, summary = "", ""
	}

	ev := Event{
		Ref:         EvidenceRef{SnapshotID: s.ID, Line: line, Turn: turn, CallID: callID},
		Kind:        kind,
		Name:        name,
		Summary:     summary,
		Raw:         rawText,
		Status:      status,
		ExitCode:    code,
		RecoveryKey: recovery,
		NoOutput:    noOutput,
		SourceType:  sourceType(typ, ptyp),
	}
	s.noteGaps(ev, typ, ptyp, unknownTop, unknownPayload, mirrorOf, st)
	return ev
}

// noteGaps 记录快照无法完整解释的覆盖边界；记录本身的事实仍保留在事件里。
func (s *Snapshot) noteGaps(ev Event, typ, ptyp string, unknownTop, unknownPayload bool, mirrorOf int, st *parseState) {
	ref := ev.Ref
	switch {
	case unknownTop:
		s.noteUnknownTypeGap(st, ref, gapTopType, typ)
	case unknownPayload:
		s.noteUnknownTypeGap(st, ref, gapPayloadType, ptyp)
	}
	if ev.Kind == Compaction {
		s.Gaps = append(s.Gaps, Gap{Ref: ref, Message: fmt.Sprintf(
			"第 %d 行是压缩记录，压缩前的上下文不在本文件内，无法完整解释此前的对话", ref.Line)})
	}
	if mirrorOf > 0 {
		s.Gaps = append(s.Gaps, Gap{Ref: ref, Message: fmt.Sprintf(
			"第 %d 行与第 %d 行是旧格式同一条用户输入在两种已知来源下的镜像（缺少 turn_id），按同一回合计入并保留两条独立证据", ref.Line, mirrorOf)})
	}
}

// noteUnknownTypeGap 把同一回合、同一类别、同一类型名的未知类型缺口并成一条：
// 首次出现照常追加缺口并保留其有效 Ref，之后只累计次数与最后一次出现的行号。
func (s *Snapshot) noteUnknownTypeGap(st *parseState, ref EvidenceRef, category, typeName string) {
	if st.unknownTypeGaps == nil {
		st.unknownTypeGaps = map[unknownTypeKey]int{}
	}
	key := unknownTypeKey{turn: ref.Turn, category: category, typeName: typeName}
	if i, ok := st.unknownTypeGaps[key]; ok {
		e := &st.unknownTypeOrder[i]
		e.count++
		e.lastLine = ref.Line
		return
	}
	s.Gaps = append(s.Gaps, Gap{Ref: ref, Message: unknownTypeMessage(category, typeName, ref.Line, ref.Line, 1)})
	st.unknownTypeGaps[key] = len(st.unknownTypeOrder)
	st.unknownTypeOrder = append(st.unknownTypeOrder, unknownTypeGap{
		index: len(s.Gaps) - 1, category: category, typeName: typeName,
		count: 1, firstLine: ref.Line, lastLine: ref.Line,
	})
}

// unknownTypeMessage 生成未知类型缺口文案；类型名一律经 SafeText+Redact 后才进入文案。
// 只出现一次时保持原有逐行文案。
func unknownTypeMessage(category, typeName string, firstLine, lastLine, count int) string {
	label := "未知顶层类型"
	if category == gapPayloadType {
		label = "未知 payload 类型"
	}
	name := displayType(typeName)
	if count <= 1 {
		return fmt.Sprintf("第 %d 行是%s %s，本快照无法完整解释其语义，已保留原始记录", firstLine, label, name)
	}
	return fmt.Sprintf("第 %d 行至第 %d 行之间共出现 %d 条%s %s，本快照无法完整解释其语义，已保留原始记录；这里只给出首次与最后一次出现的行号，中间各行不保证都是此类型",
		firstLine, lastLine, count, label, name)
}

// next 分配下一个回合序号：始终取最大已分配序号加一，与当前归属的 turn 无关。
func (st *parseState) next() int {
	st.opened = true
	st.allocated++
	return st.allocated
}

// displayType 让进入缺口文案的类型名可安全显示，不带终端控制序列与凭据。
func displayType(s string) string { return SafeText(Redact(s)) }

// mirrorSourceOf 只认两种已知来源的用户记录，其余来源返回空串，不能参与镜像合并。
func mirrorSourceOf(typ, ptyp string, p map[string]any) string {
	switch {
	case typ == "response_item" && ptyp == "message":
		if role, _ := p["role"].(string); role == "user" {
			return "response_item/message"
		}
	case typ == "event_msg" && ptyp == "user_message":
		return "event_msg/user_message"
	}
	return ""
}

// userContentDigest 让镜像比较的私有状态只保存内容摘要。
func userContentDigest(p map[string]any) [sha256.Size]byte {
	return sha256.Sum256([]byte(payloadText(p)))
}

// turnIDOf 取出记录上显式的回合标识。
func turnIDOf(p, top map[string]any) string {
	for _, m := range []map[string]any{p, top} {
		for _, k := range []string{"turn_id", "turnId", "turnID", "turn"} {
			v, ok := m[k]
			if !ok {
				continue
			}
			if s, ok := v.(string); ok {
				if s = strings.TrimSpace(s); s != "" {
					return s
				}
				continue
			}
			if n, ok := toInt(v); ok {
				return strconv.Itoa(n)
			}
		}
	}
	return ""
}

// knownTopTypes 是本解析器能解释的顶层类型。
var knownTopTypes = map[string]bool{
	"session_meta": true, "meta": true, "event_msg": true,
	"response_item": true, "turn_context": true,
	"compacted": true, "compaction": true, "context_compacted": true,
}

// knownPayloadTypes 是本解析器能解释的 payload 类型。
var knownPayloadTypes = map[string]bool{
	"session_meta": true, "turn_context": true, "message": true, "user_message": true,
	"agent_message": true, "agent_reasoning": true, "reasoning": true,
	"function_call": true, "local_shell_call": true, "custom_tool_call": true,
	"web_search_call": true, "exec_command_begin": true, "mcp_tool_call_begin": true,
	"patch_apply_begin": true, "tool_call": true,
	"function_call_output": true, "custom_tool_call_output": true,
	"local_shell_call_output": true, "exec_command_end": true, "mcp_tool_call_end": true,
	"patch_apply_end": true, "tool_result": true,
	"task_started": true, "turn_started": true, "turn_start": true,
	"task_complete": true, "turn_complete": true, "turn_end": true,
	"turn_aborted": true, "turn_failed": true, "interrupted": true, "abort": true,
	"error": true, "stream_error": true, "background_event_error": true,
	"compaction": true, "context_compacted": true,
}

func knownTopType(typ string) bool {
	return typ == "" || knownTopTypes[typ] || strings.Contains(typ, "compact")
}

func knownPayloadType(ptyp string) bool {
	return ptyp == "" || knownPayloadTypes[ptyp] ||
		strings.HasSuffix(ptyp, "_begin") || strings.HasSuffix(ptyp, "_end") ||
		strings.Contains(ptyp, "compact")
}

func (s *Snapshot) absorbMeta(typ, ptyp string, p, top map[string]any) {
	if typ == "session_meta" || ptyp == "session_meta" {
		if s.SessionID == "" {
			s.SessionID = firstString(p, []string{"id", "session_id", "conversation_id"})
			if s.SessionID == "" {
				if v, ok := top["id"].(string); ok {
					s.SessionID = v
				}
			}
		}
		if s.ParentID == "" {
			s.ParentID = firstString(p, []string{"parent_id", "parent_session_id", "parent"})
		}
	}
	if s.CWD == "" {
		if v, ok := p["cwd"].(string); ok {
			s.CWD = v
		}
	}
}

// resolveCalls 只按确切调用 ID 配对调用与回执，支持乱序、多条回执、缺回执和歧义。
func (s *Snapshot) resolveCalls() {
	type group struct{ calls, results []int }
	groups := map[string]*group{}
	var order []string
	for i := range s.Events {
		ev := &s.Events[i]
		if ev.Ref.CallID == "" || (ev.Kind != Call && ev.Kind != Result) {
			continue
		}
		g := groups[ev.Ref.CallID]
		if g == nil {
			g = &group{}
			groups[ev.Ref.CallID] = g
			order = append(order, ev.Ref.CallID)
		}
		if ev.Kind == Call {
			g.calls = append(g.calls, i)
		} else {
			g.results = append(g.results, i)
		}
	}
	for _, id := range order {
		g := groups[id]
		switch {
		case len(g.calls) == 0:
			s.Gaps = append(s.Gaps, Gap{
				Ref:     s.Events[g.results[0]].Ref,
				Message: fmt.Sprintf("调用 ID %s 有回执但没有对应的调用记录", id),
			})
		case len(g.results) == 0:
			for _, i := range g.calls {
				s.Events[i].Status = Pending
			}
			s.Gaps = append(s.Gaps, Gap{
				Ref:     s.Events[g.calls[0]].Ref,
				Message: fmt.Sprintf("调用 ID %s 发出后没有回执", id),
			})
		default:
			consistent := len(g.calls) == 1
			first := s.Events[g.results[0]]
			for _, i := range g.results[1:] {
				e := s.Events[i]
				if e.Status != first.Status || !sameInt(e.ExitCode, first.ExitCode) {
					consistent = false
				}
			}
			if !consistent {
				for _, i := range g.calls {
					s.Events[i].Status = Unknown
					s.Events[i].ExitCode = nil
				}
				s.Gaps = append(s.Gaps, Gap{
					Ref:     s.Events[g.calls[0]].Ref,
					Message: fmt.Sprintf("调用 ID %s 有 %d 条调用记录和 %d 条回执且内容不一致，无法唯一判定结果", id, len(g.calls), len(g.results)),
				})
				continue
			}
			for _, i := range g.calls {
				s.Events[i].Status = first.Status
				s.Events[i].ExitCode = first.ExitCode
				s.Events[i].NoOutput = first.NoOutput
			}
		}
	}
}

func classify(typ, ptyp string, p map[string]any) (Kind, string) {
	switch {
	case typ == "session_meta" || ptyp == "session_meta" || typ == "meta":
		return Meta, "session_meta"
	case typ == "turn_context" || ptyp == "turn_context":
		return Meta, "turn_context"
	case typ == "compacted" || hasAny(ptyp, "compaction", "context_compacted") || strings.Contains(typ, "compact"):
		return Compaction, "compaction"
	}
	switch ptyp {
	case "message":
		role, _ := p["role"].(string)
		switch role {
		case "user":
			return User, "user"
		case "assistant":
			return Assistant, "assistant"
		default:
			return Other, role
		}
	case "user_message":
		return User, "user"
	case "agent_message", "agent_reasoning":
		return Assistant, "assistant"
	case "function_call", "local_shell_call", "custom_tool_call", "web_search_call",
		"exec_command_begin", "mcp_tool_call_begin", "patch_apply_begin", "tool_call":
		return Call, toolName(p, ptyp)
	case "function_call_output", "custom_tool_call_output", "local_shell_call_output",
		"exec_command_end", "mcp_tool_call_end", "patch_apply_end", "tool_result":
		return Result, toolName(p, ptyp)
	case "reasoning":
		return Other, "reasoning"
	case "task_started", "turn_started", "turn_start":
		return TurnStart, ptyp
	case "task_complete", "turn_complete", "turn_end":
		return TurnEnd, ptyp
	case "turn_aborted", "turn_failed", "interrupted", "abort":
		return Interrupted, ptyp
	case "error", "stream_error", "background_event_error":
		return Error, ptyp
	}
	switch {
	case strings.HasSuffix(ptyp, "_begin"):
		return Call, toolName(p, ptyp)
	case strings.HasSuffix(ptyp, "_end"):
		return Result, toolName(p, ptyp)
	case typ == "response_item":
		return Other, ptyp
	}
	return Other, sourceType(typ, ptyp)
}

func toolName(p map[string]any, ptyp string) string {
	if name := firstString(p, []string{"name", "tool", "tool_name", "server"}); name != "" {
		return name
	}
	switch ptyp {
	case "exec_command_begin", "exec_command_end", "local_shell_call", "local_shell_call_output":
		return "shell"
	case "patch_apply_begin", "patch_apply_end":
		return "apply_patch"
	case "mcp_tool_call_begin", "mcp_tool_call_end":
		return "mcp"
	}
	return ptyp
}

func isTurnStart(typ, ptyp string) bool {
	return typ == "turn_context" || ptyp == "task_started" || ptyp == "turn_started" || ptyp == "turn_start"
}

func isTurnEnd(ptyp string) bool {
	return ptyp == "task_complete" || ptyp == "turn_complete" || ptyp == "turn_end" ||
		ptyp == "turn_aborted" || ptyp == "turn_failed"
}

func sourceType(typ, ptyp string) string {
	if ptyp == "" || ptyp == typ {
		if typ == "" {
			return "unknown"
		}
		return typ
	}
	if typ == "" {
		return ptyp
	}
	return typ + "/" + ptyp
}

func callIDOf(p, top map[string]any) string {
	if id := firstString(p, []string{"call_id", "callID", "callId", "tool_call_id"}); id != "" {
		return id
	}
	return firstString(top, []string{"call_id"})
}

func exitCodeOf(p map[string]any) *int {
	if n := exitCodeField(p); n != nil {
		return n
	}
	if md, ok := p["metadata"].(map[string]any); ok {
		if n := exitCodeField(md); n != nil {
			return n
		}
	}
	for _, k := range []string{"output", "result", "stdout", "stderr", "text", "message", "aggregated_output"} {
		s, ok := p[k].(string)
		if !ok || s == "" {
			continue
		}
		if n, ok := exitCodeFromText(s); ok {
			return &n
		}
		if trimmed := strings.TrimSpace(s); strings.HasPrefix(trimmed, "{") {
			var m map[string]any
			if json.Unmarshal([]byte(trimmed), &m) == nil {
				if n := exitCodeOf(m); n != nil {
					return n
				}
			}
		}
	}
	return nil
}

// exitCodeField 读取对象自身的 exit_code，缺失或不是整数时返回 nil。
func exitCodeField(p map[string]any) *int {
	if v, ok := p["exit_code"]; ok {
		if n, ok := toInt(v); ok {
			return &n
		}
	}
	return nil
}

// outputIsEmpty 判断回执是否没有输出，包括嵌套 JSON 里 output 字段为空的情况。
func outputIsEmpty(p map[string]any) bool {
	if strings.TrimSpace(payloadText(p)) == "" {
		return true
	}
	for _, k := range []string{"output", "result", "stdout", "aggregated_output"} {
		s, ok := p[k].(string)
		if !ok {
			continue
		}
		trimmed := strings.TrimSpace(s)
		if !strings.HasPrefix(trimmed, "{") {
			continue
		}
		var m map[string]any
		if json.Unmarshal([]byte(trimmed), &m) != nil {
			continue
		}
		if inner, ok := m["output"].(string); ok && strings.TrimSpace(inner) == "" {
			return true
		}
	}
	return false
}

func exitCodeFromText(s string) (int, bool) {
	m := reExitCode.FindStringSubmatch(s)
	if m == nil {
		return 0, false
	}
	n, err := strconv.Atoi(m[1])
	if err != nil {
		return 0, false
	}
	return n, true
}

func toInt(v any) (int, bool) {
	switch t := v.(type) {
	case float64:
		return int(t), true
	case json.Number:
		n, err := t.Int64()
		if err != nil {
			return 0, false
		}
		return int(n), true
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(t))
		if err != nil {
			return 0, false
		}
		return n, true
	}
	return 0, false
}

// resultStatus 只依据结构字段和可观察退出码判断，不对正文做 contains(error) 猜测。
func resultStatus(p map[string]any, code *int) Status {
	if v, ok := p["success"].(bool); ok && !v {
		return Failed
	}
	if s, ok := p["status"].(string); ok {
		switch strings.ToLower(strings.TrimSpace(s)) {
		case "failed", "error", "failure":
			return Failed
		case "denied", "rejected", "declined":
			return Denied
		case "timed_out", "timeout":
			return TimedOut
		case "cancelled", "canceled", "aborted", "interrupted":
			return Cancelled
		case "success", "ok", "completed":
			if code != nil && *code != 0 {
				return Failed
			}
			return Success
		}
	}
	if v, ok := p["error"]; ok && !isEmptyValue(v) {
		return Failed
	}
	if code != nil {
		if *code == 0 {
			return Success
		}
		return Failed
	}
	return Unknown
}

func isEmptyValue(v any) bool {
	switch t := v.(type) {
	case nil:
		return true
	case string:
		return strings.TrimSpace(t) == ""
	case map[string]any:
		return len(t) == 0
	case []any:
		return len(t) == 0
	}
	return false
}

// excludesBody 判断记录是否属于推理或加密正文，这类正文不进入快照，也不进入模型摘录。
func excludesBody(kind Kind, name, typ, ptyp string, p map[string]any) bool {
	lower := strings.ToLower(name + " " + typ + " " + ptyp)
	if strings.Contains(lower, "reasoning") || strings.Contains(lower, "encrypted") {
		return true
	}
	for _, k := range []string{"encrypted_content", "encrypted_reasoning", "reasoning"} {
		if v, ok := p[k]; ok && !isEmptyValue(v) {
			return true
		}
	}
	return false
}

// 命令形态：shell 表示原始 shell 命令字符串，argv 表示保留参数边界的数组。
const (
	formShell = "shell"
	formArgv  = "argv"
)

// 嵌套参数里先认 workdir 再认 cwd；记录外层保持原有的 cwd 优先顺序。
var (
	nestedWorkdirKeys  = []string{"workdir", "cwd"}
	payloadWorkdirKeys = []string{"cwd", "workdir"}
)

// commandRef 是一次调用可确证的身份：命令形态、确切命令内容与参数内声明的工作目录。
// form 为空表示无法提取确切命令，此时不生成恢复键。
type commandRef struct {
	form    string
	shell   string
	argv    []any
	workdir string
}

// exact 报告是否拿到了确切命令。
func (c commandRef) exact() bool { return c.form != "" }

// commandOf 只提取确切命令，不做任何会改变字符串值的规整。
// arguments/input 是 JSON 对象时继续向内解码，并沿途收集参数声明的工作目录。
func commandOf(p map[string]any) commandRef {
	for _, k := range []string{"command", "cmd", "arguments", "input"} {
		v, ok := p[k]
		if !ok {
			continue
		}
		switch t := v.(type) {
		case string:
			if strings.TrimSpace(t) == "" {
				continue
			}
			if strings.HasPrefix(strings.TrimSpace(t), "{") {
				var m map[string]any
				if json.Unmarshal([]byte(t), &m) != nil {
					continue
				}
				if inner, ok := descend(m); ok {
					return inner
				}
				continue
			}
			return commandRef{form: formShell, shell: t}
		case map[string]any:
			if inner, ok := descend(t); ok {
				return inner
			}
		case []any:
			if len(t) == 0 {
				continue
			}
			return commandRef{form: formArgv, argv: t}
		}
	}
	return commandRef{}
}

// descend 解码一层嵌套参数；更内层声明的工作目录优先于本层。
func descend(m map[string]any) (commandRef, bool) {
	inner := commandOf(m)
	if !inner.exact() {
		return commandRef{}, false
	}
	if inner.workdir == "" {
		inner.workdir = firstString(m, nestedWorkdirKeys)
	}
	return inner, true
}

func firstString(p map[string]any, keys []string) string {
	for _, k := range keys {
		if v, ok := p[k].(string); ok && v != "" {
			return v
		}
	}
	return ""
}

// normalizeCommand 生成不改变字符串值的规范命令串：shell 形态原样保留原始命令字符串
// （引号内的空格与连续空格都算语义），argv 形态按 JSON 数组编码以保留参数边界。
func normalizeCommand(c commandRef) string {
	switch c.form {
	case formShell:
		if strings.TrimSpace(c.shell) == "" {
			return ""
		}
		return c.shell
	case formArgv:
		data, err := json.Marshal(c.argv)
		if err != nil {
			return ""
		}
		return string(data)
	}
	return ""
}

// recoveryKey 由工具名、命令形态、确切命令串与有效工作目录共同决定。
// 拿不到确切命令时返回空键，不为提高命中率合并语义不同的调用。
func recoveryKey(tool string, c commandRef, cwd string) string {
	cmd := normalizeCommand(c)
	if cmd == "" {
		return ""
	}
	identity, err := json.Marshal([]string{tool, c.form, cmd, cwd})
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(identity)
	return "rk-" + hex.EncodeToString(sum[:6])
}

func payloadText(p map[string]any) string {
	var parts []string
	for _, k := range []string{"command", "cmd", "arguments", "input", "message", "text", "content", "summary", "output", "stdout", "stderr", "aggregated_output", "reason"} {
		if s := textOf(p[k], 0); s != "" {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, "\n")
}

func textOf(v any, depth int) string {
	switch t := v.(type) {
	case string:
		return t
	case []any:
		var parts []string
		for _, e := range t {
			if s := textOf(e, depth+1); s != "" {
				parts = append(parts, s)
			}
		}
		return strings.Join(parts, " ")
	case map[string]any:
		if depth > 4 {
			return ""
		}
		var parts []string
		for _, k := range []string{"text", "message", "output", "stdout", "stderr", "command", "cmd", "content", "summary"} {
			if e, ok := t[k]; ok {
				if s := textOf(e, depth+1); s != "" {
					parts = append(parts, s)
				}
			}
		}
		return strings.Join(parts, " ")
	}
	return ""
}

func summarize(text string) string {
	return ClipText(SafeText(Redact(text)), MaxSummaryRunes)
}

// ClipText 压平空白并按字符数截断，超出时以省略号结尾；maxRunes 不为正表示不截断。
// 它只做规整，不做安全过滤：调用方须先经过 SafeText（需要时连同 Redact）。
func ClipText(s string, maxRunes int) string {
	flat := strings.Join(strings.Fields(s), " ")
	r := []rune(flat)
	if maxRunes > 0 && len(r) > maxRunes {
		return string(r[:maxRunes]) + "…"
	}
	return flat
}

func truncateBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}

func sameInt(a, b *int) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func hasAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}
