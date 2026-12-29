package diagnostic

import (
	"fmt"
	"sort"
	"strings"

	"teda/internal/session"
)

// Level 标注一条发现的证据强度。
type Level string

const (
	Fact      Level = "fact"
	Inference Level = "inference"
	Gap       Level = "gap"
)

// Finding 是一条诊断结论，Refs 指向支撑它的快照证据。
type Finding struct {
	Level  Level
	Title  string
	Detail string
	Refs   []session.EvidenceRef
}

// Report 是某个回合或整个快照的诊断结果。
type Report struct {
	Turn     int
	Findings []Finding
	Summary  string
}

// Entry 是时间线上的一条记录，Related 是按确切调用 ID 关联的其它记录。
type Entry struct {
	Event   session.Event
	Related []session.Event
	Status  session.Status
}

// maxSemanticRefs 是允许交给模型的证据处数上限。
const maxSemanticRefs = 12

// BuildTimeline 按行号顺序展开事件，并按确切调用 ID 关联调用与回执。
func BuildTimeline(s *session.Snapshot) []Entry {
	if s == nil {
		return nil
	}
	byCall := map[string][]int{}
	for i, ev := range s.Events {
		if ev.Ref.CallID != "" {
			byCall[ev.Ref.CallID] = append(byCall[ev.Ref.CallID], i)
		}
	}
	groupStatus := map[string]session.Status{}
	for id, idxs := range byCall {
		callIdx := -1
		calls := 0
		for _, i := range idxs {
			if s.Events[i].Kind == session.Call {
				calls++
				if callIdx < 0 {
					callIdx = i
				}
			}
		}
		// 调用记录不唯一时无法判定哪一次调用对应哪条回执，整组标为 Unknown。
		status := session.Unknown
		if calls == 1 {
			status = s.Events[callIdx].Status
		}
		groupStatus[id] = status
	}
	out := make([]Entry, 0, len(s.Events))
	for i, ev := range s.Events {
		e := Entry{Event: ev, Status: ev.Status}
		if ev.Ref.CallID != "" {
			e.Status = groupStatus[ev.Ref.CallID]
			for _, j := range byCall[ev.Ref.CallID] {
				if j != i {
					e.Related = append(e.Related, s.Events[j])
				}
			}
		}
		out = append(out, e)
	}
	return out
}

// Analyze 只依据快照内可观察的记录给出结论。turn 为 0 表示整个快照。
func Analyze(s *session.Snapshot, turn int) Report {
	rep := Report{Turn: turn}
	if s == nil {
		rep.Summary = "没有可分析的快照"
		return rep
	}
	inScope := func(ref session.EvidenceRef) bool { return turn == 0 || ref.Turn == turn }

	calls := map[string][]session.Event{}
	results := map[string][]session.Event{}
	var order []string
	seen := map[string]bool{}
	for _, ev := range s.Events {
		if !inScope(ev.Ref) || ev.Ref.CallID == "" {
			continue
		}
		if ev.Kind != session.Call && ev.Kind != session.Result {
			continue
		}
		if !seen[ev.Ref.CallID] {
			seen[ev.Ref.CallID] = true
			order = append(order, ev.Ref.CallID)
		}
		if ev.Kind == session.Call {
			calls[ev.Ref.CallID] = append(calls[ev.Ref.CallID], ev)
		} else {
			results[ev.Ref.CallID] = append(results[ev.Ref.CallID], ev)
		}
	}

	for _, id := range order {
		cs, rs := calls[id], results[id]
		switch {
		case len(cs) == 0:
			rep.add(Gap, "回执没有对应调用",
				fmt.Sprintf("调用 ID %s 有 %d 条回执，但快照内没有对应的调用记录，无法确认它属于哪个动作。", id, len(rs)),
				refsOf(rs))
		case len(rs) == 0:
			rep.add(Gap, "调用没有回执",
				fmt.Sprintf("调用 ID %s（%s）发出后没有回执，无法判断是否执行成功。", id, cs[0].Name),
				refsOf(cs))
		default:
			refs := append(refsOf(cs), refsOf(rs)...)
			st := cs[0].Status
			detail := fmt.Sprintf("调用 ID %s（%s）", id, cs[0].Name)
			if cs[0].ExitCode != nil {
				detail += fmt.Sprintf("，可观察退出码 %d", *cs[0].ExitCode)
			}
			switch st {
			case session.Failed:
				rep.add(Fact, "调用失败", detail+"。", refs)
			case session.Denied:
				rep.add(Fact, "调用被拒绝", detail+"。", refs)
			case session.TimedOut:
				rep.add(Fact, "调用超时", detail+"。", refs)
			case session.Cancelled:
				rep.add(Fact, "调用被取消", detail+"。", refs)
			case session.Unknown:
				rep.add(Gap, "回执不足以判断结果", detail+"，回执没有结构化状态也没有退出码。", refs)
			}
			if len(rs) > 1 {
				rep.add(Gap, "同一调用有多条回执",
					fmt.Sprintf("调用 ID %s 有 %d 条回执，按确切调用 ID 配对后仍需人工确认。", id, len(rs)), refs)
			}
		}
	}

	for _, ev := range s.Events {
		if !inScope(ev.Ref) {
			continue
		}
		switch ev.Kind {
		case session.Interrupted:
			rep.add(Fact, "回合被中断", fmt.Sprintf("第 %d 行记录了中断事件（%s）。", ev.Ref.Line, ev.SourceType), []session.EvidenceRef{ev.Ref})
		case session.Error:
			rep.add(Fact, "记录了错误事件", fmt.Sprintf("第 %d 行记录了错误事件（%s）。", ev.Ref.Line, ev.SourceType), []session.EvidenceRef{ev.Ref})
		case session.Compaction:
			rep.add(Fact, "发生上下文压缩", fmt.Sprintf("第 %d 行记录了压缩事件（%s）。", ev.Ref.Line, ev.SourceType), []session.EvidenceRef{ev.Ref})
		}
		if ev.Kind == session.Result && ev.NoOutput {
			rep.add(Fact, "回执没有输出", fmt.Sprintf("第 %d 行的回执正文为空。", ev.Ref.Line), []session.EvidenceRef{ev.Ref})
		}
		if ev.Kind == session.TurnEnd {
			if pending := pendingCalls(s, ev.Ref.Turn); len(pending) > 0 {
				rep.add(Gap, "回合结束不代表调用成功",
					fmt.Sprintf("回合 %d 已结束，但仍有 %d 个调用没有回执；回合或提示结束本身不能证明函数执行成功。", ev.Ref.Turn, len(pending)),
					append([]session.EvidenceRef{ev.Ref}, refsOf(pending)...))
			}
		}
	}

	rep.addScopeState(s, inScope)

	for _, f := range recoveryFindings(s, inScope) {
		rep.Findings = append(rep.Findings, f)
	}

	for _, g := range s.Gaps {
		if turn != 0 && g.Ref.Line != 0 && g.Ref.Turn != turn {
			continue
		}
		rep.add(Gap, "快照资料缺口", g.Message, []session.EvidenceRef{g.Ref})
	}

	rep.Summary = summarizeCounts(rep.Findings)
	return rep
}

// recoveryFindings 只在四处证据齐全时报告可观察恢复：失败调用、失败回执、重试调用、成功回执。
// 重试调用必须严格晚于失败回执出现，且命令与工作目录键一致；工具同名或并行调用不算恢复。
func recoveryFindings(s *session.Snapshot, inScope func(session.EvidenceRef) bool) []Finding {
	var out []Finding
	for _, failedCall := range s.Events {
		if !inScope(failedCall.Ref) || failedCall.Kind != session.Call || failedCall.Status != session.Failed || failedCall.RecoveryKey == "" {
			continue
		}
		failedResult, ok := resultAfter(s, failedCall.Ref.CallID, failedCall.Ref.Line)
		if !ok || failedResult.Status != session.Failed {
			continue
		}
		for _, retry := range s.Events {
			if !inScope(retry.Ref) || retry.Kind != session.Call || retry.RecoveryKey != failedCall.RecoveryKey {
				continue
			}
			if retry.Ref.Line <= failedResult.Ref.Line {
				continue
			}
			okResult, ok := resultAfter(s, retry.Ref.CallID, retry.Ref.Line)
			if !ok || okResult.Status != session.Success {
				continue
			}
			out = append(out, Finding{
				Level: Inference,
				Title: "同一动作在失败回执之后重试成功",
				Detail: fmt.Sprintf("第 %d 行的调用在第 %d 行收到失败回执；第 %d 行以相同命令和工作目录再次发起调用，并在第 %d 行收到成功回执。这只证明这一次重试成功，不代表整个任务成功。",
					failedCall.Ref.Line, failedResult.Ref.Line, retry.Ref.Line, okResult.Ref.Line),
				Refs: []session.EvidenceRef{failedCall.Ref, failedResult.Ref, retry.Ref, okResult.Ref},
			})
			break
		}
	}
	return out
}

// resultAfter 返回同一调用 ID 中晚于调用行的第一条回执。
func resultAfter(s *session.Snapshot, callID string, callLine int) (session.Event, bool) {
	if callID == "" {
		return session.Event{}, false
	}
	for _, ev := range s.Events {
		if ev.Kind == session.Result && ev.Ref.CallID == callID && ev.Ref.Line > callLine {
			return ev, true
		}
	}
	return session.Event{}, false
}

// addScopeState 记录范围内首个明确失败、最终可观察状态和下一步验证建议。
func (r *Report) addScopeState(s *session.Snapshot, inScope func(session.EvidenceRef) bool) {
	var firstFail *session.Event
	var last *session.Event
	var pending []session.Event
	for i := range s.Events {
		ev := s.Events[i]
		if !inScope(ev.Ref) {
			continue
		}
		if ev.Kind == session.Call || ev.Kind == session.Result {
			last = &s.Events[i]
		}
		if firstFail == nil && ev.Kind == session.Result && ev.Status == session.Failed {
			firstFail = &s.Events[i]
		}
		if ev.Kind == session.Call && ev.Status == session.Pending {
			pending = append(pending, ev)
		}
	}
	if firstFail != nil {
		refs := []session.EvidenceRef{firstFail.Ref}
		if firstFail.Ref.CallID != "" {
			for _, ev := range s.Events {
				if ev.Kind == session.Call && ev.Ref.CallID == firstFail.Ref.CallID {
					refs = append([]session.EvidenceRef{ev.Ref}, refs...)
					break
				}
			}
		}
		r.add(Fact, "首个明确失败",
			fmt.Sprintf("范围内第一条失败回执在第 %d 行（调用 ID %s）；它之后的成功只说明后续动作，不说明这次失败已被处理。", firstFail.Ref.Line, firstFail.Ref.CallID),
			refs)
	}
	if last != nil {
		r.add(Fact, "最终可观察状态",
			fmt.Sprintf("范围内最后一条调用或回执记录是第 %d 行（%s，状态 %s）；快照到此为止，不代表其后的任务已经成功。", last.Ref.Line, last.Kind, statusText(last.Status)),
			[]session.EvidenceRef{last.Ref})
	}
	detail := "需要人工核对后续回合或原会话，确认失败是否已被处理。"
	if len(pending) > 0 {
		detail = fmt.Sprintf("仍有 %d 个调用没有回执，需要在后续记录中确认其结果。", len(pending))
	}
	r.add(Gap, "下一步验证", detail, refsOf(pending))
}

func statusText(st session.Status) string {
	switch st {
	case session.Success:
		return "成功"
	case session.Failed:
		return "失败"
	case session.Pending:
		return "无回执"
	case session.Unknown:
		return "无法判定"
	default:
		return string(st)
	}
}

func pendingCalls(s *session.Snapshot, turn int) []session.Event {
	var out []session.Event
	for _, ev := range s.Events {
		if ev.Kind == session.Call && ev.Ref.Turn == turn && ev.Status == session.Pending {
			out = append(out, ev)
		}
	}
	return out
}

func refsOf(evs []session.Event) []session.EvidenceRef {
	out := make([]session.EvidenceRef, 0, len(evs))
	for _, ev := range evs {
		out = append(out, ev.Ref)
	}
	return out
}

func (r *Report) add(level Level, title, detail string, refs []session.EvidenceRef) {
	r.Findings = append(r.Findings, Finding{Level: level, Title: title, Detail: detail, Refs: refs})
}

func summarizeCounts(findings []Finding) string {
	var fact, inference, gap int
	for _, f := range findings {
		switch f.Level {
		case Fact:
			fact++
		case Inference:
			inference++
		case Gap:
			gap++
		}
	}
	return fmt.Sprintf("共 %d 条发现：事实 %d、推断 %d、缺口 %d", len(findings), fact, inference, gap)
}

// sendable 只允许有正文的工具记录与异常证据进入模型摘录。
func sendable(ev session.Event) bool {
	if strings.TrimSpace(ev.Raw) == "" && strings.TrimSpace(ev.Summary) == "" {
		return false
	}
	switch ev.Kind {
	case session.Call, session.Result, session.Error, session.Interrupted:
		return true
	case session.TurnEnd:
		return ev.Status == session.Failed
	}
	return false
}

// SemanticRefs 从规则发现中挑出最多 12 处工具或异常证据，按行号升序且去重。
func SemanticRefs(s *session.Snapshot, turn int) []session.EvidenceRef {
	if s == nil {
		return nil
	}
	rep := Analyze(s, turn)
	seen := map[int]bool{}
	var out []session.EvidenceRef
	for _, f := range rep.Findings {
		for _, r := range f.Refs {
			if r.Line < 1 || seen[r.Line] {
				continue
			}
			if ev, ok := s.EventAt(r); !ok || !sendable(ev) {
				continue
			}
			seen[r.Line] = true
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Line < out[j].Line })
	if len(out) > maxSemanticRefs {
		out = out[:maxSemanticRefs]
	}
	return out
}

func levelName(l Level) string { return strings.TrimSpace(string(l)) }
