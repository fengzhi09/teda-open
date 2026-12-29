package execution

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/caelis-labs/acp-go-sdk"

	"teda/internal/runmodel"
)

type projector struct {
	spec         runmodel.RunSpec
	obs          runmodel.Observer
	redact       func(string) string
	artifactDir  string
	textLimit    int
	totalLimit   int64
	strictBudget bool
	phase        string
	subagents    *subagentIndex
	onError      func(error)

	updateMu      sync.Mutex
	toolMu        sync.Mutex
	tools         map[runmodel.ToolCallID]observedTool
	missingToolID bool

	mu      sync.Mutex
	total   int64
	dropped bool
}

func (p *projector) emit(kind runmodel.EventKind, cmd runmodel.CommandID, exit int, text string) {
	p.emitWithSubagent(kind, cmd, exit, text, nil)
}

func (p *projector) emitWithSubagent(kind runmodel.EventKind, cmd runmodel.CommandID, exit int, text string, sa *runmodel.SubagentState) {
	p.emitEvidence(kind, cmd, exit, text, sa, nil, nil)
}

func (p *projector) emitEvidence(kind runmodel.EventKind, cmd runmodel.CommandID, exit int, text string, sa *runmodel.SubagentState, tool *runmodel.ToolReceipt, dispatch *runmodel.DispatchReceipt) {
	if kind == runmodel.EventCommandFinished && !p.strictBudget && len(text) > defaultToolOffloadInlineBytes {
		dir := p.artifactDir
		if dir == "" {
			dir = strings.TrimSpace(os.Getenv("TEDA_TOOL_ARTIFACT_DIR"))
		}
		if dir != "" {
			raw := text
			if p.redact != nil {
				raw = p.redact(raw)
			}
			raw = strings.ToValidUTF8(raw, "\uFFFD")
			callID := string(cmd)
			if tool != nil && tool.Call != "" {
				callID = string(tool.Call)
			}
			if inline, _, offloaded := OffloadLargeToolOutput(dir, callID, raw, defaultToolOffloadInlineBytes, defaultToolOffloadTailLines); offloaded {
				text = inline
			}
		}
	}
	text, ok := p.budget(kind, text)
	if !ok {
		return
	}
	var subCopy *runmodel.SubagentState
	if sa != nil {
		cp := sa.Clone()
		subCopy = &cp
	}
	err := p.obs.Emit(runmodel.ProgressEvent{
		Run: p.spec.Run, Kind: kind, Command: cmd, Tool: tool, Dispatch: dispatch, ExitCode: exit, Text: text, At: time.Now(), Subagent: subCopy,
	})
	if err != nil && p.onError != nil {
		p.onError(err)
	}
}

func (p *projector) emitDispatch(kind runmodel.EventKind, exit int, text string, status runmodel.DispatchStatus) {
	if status == runmodel.DispatchReported && p.unresolvedTools() {
		status = runmodel.DispatchUnknown
	}
	receipt := runmodel.DispatchReceipt{ID: runmodel.DispatchFor(p.spec.Task, p.spec.Run, p.phase), Status: status}
	p.emitEvidence(kind, "", exit, text, nil, nil, &receipt)
}

func (p *projector) budget(kind runmodel.EventKind, text string) (string, bool) {
	if kind != runmodel.EventAssistantText && kind != runmodel.EventNativeSubagent &&
		kind != runmodel.EventCommandStarted && kind != runmodel.EventCommandFinished {
		return text, true
	}
	text = strings.ToValidUTF8(p.redact(text), "\uFFFD")
	if len(text) > p.textLimit {
		if p.strictBudget {
			if p.onError != nil {
				p.onError(fmt.Errorf("%w: notification text exceeds %d bytes (config: %s)", ErrProtocol, p.textLimit, diagKeyEventTextLimit))
			}
			return "", false
		}
		text = truncate(text, p.textLimit)
	}
	p.mu.Lock()
	p.total += int64(len(text))
	over := p.total > p.totalLimit
	firstDrop := over && !p.dropped
	if over {
		p.dropped = true
	}
	p.mu.Unlock()
	if over {
		if p.strictBudget {
			if p.onError != nil {
				p.onError(fmt.Errorf("%w: total notification text exceeds %d bytes (config: %s)", ErrProtocol, p.totalLimit, diagKeyNotificationTextLimit))
			}
			return "", false
		}
		if firstDrop {
			return "(notification text limit reached; further text dropped; config: " + diagKeyNotificationTextLimit + ")", true
		}
		if kind == runmodel.EventAssistantText {
			return "", false
		}
		return "", true
	}
	return text, true
}

const (
	defaultToolOffloadInlineBytes = 4096
	defaultToolOffloadTailLines   = 40
)

var toolLogSecretPatterns = []struct {
	re  *regexp.Regexp
	rep string
}{
	{regexp.MustCompile(`(?i)(api[_-]?key|secret|password|token)\s*[:=]\s*[^\s,;"']+`), `${1}=[redacted]`},
	{regexp.MustCompile(`(?i)Bearer\s+[A-Za-z0-9._~+/=-]{12,}`), `Bearer [redacted]`},
	{regexp.MustCompile(`sk-[A-Za-z0-9_-]{12,}`), `[redacted]`},
}

// OffloadLargeToolOutput 将超过 maxInlineBytes（默认 4KB）的工具日志脱敏后写入
// <artifactDir>/tool-logs/<safeCallID>.log（0600），内联仅保留统计、外置引用与末尾 tailLines 行，
// 且内联长度绝不超过 maxInlineBytes；未超阈值时原样返回原文（offloaded=false）。
func OffloadLargeToolOutput(artifactDir, callID, output string, maxInlineBytes int, tailLines int) (inlineSummary string, artifactRelPath string, offloaded bool) {
	if maxInlineBytes <= 0 {
		maxInlineBytes = defaultToolOffloadInlineBytes
	}
	if tailLines <= 0 {
		tailLines = defaultToolOffloadTailLines
	}
	if len(output) <= maxInlineBytes {
		return output, "", false
	}

	clean := output
	for _, pat := range toolLogSecretPatterns {
		clean = pat.re.ReplaceAllString(clean, pat.rep)
	}
	lineCount := strings.Count(clean, "\n")
	if clean != "" && !strings.HasSuffix(clean, "\n") {
		lineCount++
	}

	artifactRelPath = "tool-logs/" + safeToolLogCallID(callID) + ".log"
	header := fmt.Sprintf("[工具输出共 %d 字节 / %d 行]\n", len(clean), lineCount)
	marker := ""
	written := false
	if artifactDir != "" {
		fullPath := filepath.Join(artifactDir, filepath.FromSlash(artifactRelPath))
		if err := os.MkdirAll(filepath.Dir(fullPath), 0o700); err == nil {
			if f, err := os.OpenFile(fullPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600); err == nil {
				_ = f.Chmod(0o600)
				_, werr := f.WriteString(clean)
				cerr := f.Close()
				if werr == nil && cerr == nil {
					written = true
				}
			}
		}
	}
	if written {
		marker = fmt.Sprintf("[已外置完整日志: %s，可按需读取指定行]\n", artifactRelPath)
	} else {
		artifactRelPath = ""
	}

	rawLines := strings.Split(clean, "\n")
	if len(rawLines) > 1 && rawLines[len(rawLines)-1] == "" {
		rawLines = rawLines[:len(rawLines)-1]
	}
	budget := maxInlineBytes - len(header) - len(marker)
	if budget < 0 {
		budget = 0
	}
	chosen := make([]string, 0, tailLines)
	used := 0
	for i := len(rawLines) - 1; i >= 0 && len(chosen) < tailLines; i-- {
		line := rawLines[i]
		cost := len(line)
		if len(chosen) > 0 {
			cost++
		}
		if used+cost > budget {
			if len(chosen) == 0 && budget > 0 {
				start := len(line) - budget
				if start < 0 {
					start = 0
				}
				chosen = append(chosen, strings.ToValidUTF8(line[start:], ""))
			}
			break
		}
		used += cost
		chosen = append(chosen, line)
	}
	// 上面从末尾向前收集，此处恢复正序输出。
	for i, j := 0, len(chosen)-1; i < j; i, j = i+1, j-1 {
		chosen[i], chosen[j] = chosen[j], chosen[i]
	}
	summary := header + marker + strings.Join(chosen, "\n")
	if len(summary) > maxInlineBytes {
		summary = strings.ToValidUTF8(summary[:maxInlineBytes], "")
	}
	return summary, artifactRelPath, written
}

func safeToolLogCallID(callID string) string {
	var b strings.Builder
	for _, r := range callID {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	s := strings.ReplaceAll(strings.Trim(b.String(), "."), "..", "_")
	s = strings.Trim(s, "_")
	sum := sha256.Sum256([]byte(callID))
	if s == "" {
		return "call-" + hex.EncodeToString(sum[:6])
	}
	if len(s) > 120 {
		s = s[:100] + "_" + hex.EncodeToString(sum[:6])
	}
	return s
}

func (p *projector) finish() {
	p.updateMu.Lock()
	defer p.updateMu.Unlock()
	p.subagents.finish()
}

// publishRoot 发布 session/new 返回的真实根会话 ID，并按到达顺序投射发布前缓冲的通知。
// 根 ID 只来自握手响应，不从不受信的首帧推断。
func (p *projector) publishRoot(id string) {
	p.updateMu.Lock()
	defer p.updateMu.Unlock()
	p.subagents.ensureBinding(p.spec, "", nil, p.redact)
	for _, r := range p.subagents.setRoot(id) {
		switch {
		case r.root != nil:
			p.projectRoot(r.root)
		case r.childTool != nil:
			p.emitTool(r.childSession, r.childTool, true)
		case r.childUsage != nil:
			p.emitUsage(r.childUsage, r.childSession)
		case r.emit:
			p.emitWithSubagent(runmodel.EventNativeSubagent, "", 0, r.text, r.subagent)
		}
	}
}

// sessionUpdate 是标准 session/update 回调。SDK 已按固定 schema 解码 update union，这里直接把变体
// 指针与三态 getter 投射为领域视图交给 subagentIndex，不再把同一条 update 编回 JSON 二次解码。
func (p *projector) sessionUpdate(n acp.SessionNotification) {
	p.updateMu.Lock()
	defer p.updateMu.Unlock()
	// thought 本身就是 text content，标准判别类型 agent_thought_chunk 一律不投射、不保存，
	// 且先于任何子会话归属或通用正文输出处理。
	if n.Update.AgentThoughtChunk != nil {
		return
	}
	p.subagents.ensureBinding(p.spec, "", nil, p.redact)
	u := frameFromUpdate(&n.Update)
	if res := p.subagents.observe(string(n.SessionId), u); res.handled {
		switch {
		case res.childTool != nil:
			p.emitTool(res.childSession, res.childTool, true)
		case res.childUsage != nil:
			p.emitUsage(res.childUsage, res.childSession)
		case res.emit:
			p.emitWithSubagent(runmodel.EventNativeSubagent, "", 0, res.text, res.subagent)
		}
		return
	}
	p.projectRoot(u)
}

// projectRoot 只投射已发布 root 自身的帧。调用方必须已经过 subagentIndex 的准入：
// 未发布已缓冲、封口已丢弃、外来会话已拒绝。已公告后代的活动只以 EventNativeSubagent 出现。
func (p *projector) projectRoot(u *updateFrame) {
	switch u.SessionUpdate {
	case updateAgentMessageChunk:
		if u.Content.present() {
			p.emit(runmodel.EventAssistantText, "", 0, u.Content.value)
		}
	case updateToolCall, updateToolCallUpdate:
		p.emitTool(p.subagents.rootSession(), u, false)
	case updateUsageUpdate:
		p.emitUsage(u, "")
	}
}

func (p *projector) emitUsage(u *updateFrame, subagentSession string) {
	if p.obs == nil || p.spec.Run == "" {
		return
	}
	phase := p.phase
	if phase == "" {
		phase = "execute"
	}
	var ctxTok, winTok *int64
	if u.usageSize != nil && *u.usageSize >= 0 {
		v := *u.usageSize
		winTok = &v
	}
	if u.usageUsed != nil && *u.usageUsed >= 0 && (winTok == nil || *u.usageUsed <= *winTok) {
		v := *u.usageUsed
		ctxTok = &v
	}
	source := "acp.usage_update"
	inReason := "ACP usage_update 仅报告上下文窗口占用，不含本次输入用量"
	outReason := "ACP usage_update 不含本次输出用量"
	if subagentSession != "" {
		source = "acp.subagent.usage_update"
		inReason = "ACP 子会话 usage_update 仅报告上下文窗口占用，不含本次输入用量"
		outReason = "ACP 子会话 usage_update 不含本次输出用量"
	}
	ev := runmodel.UsageEvidence{
		Run:             p.spec.Run,
		Phase:           phase,
		SubagentSession: subagentSession,
		RequestedModel:  p.spec.Spec.Runtime.Model,
		Input: runmodel.UsageTokens{
			Kind:   runmodel.UsageTokenContext,
			Source: source,
			Reason: inReason,
		},
		Output:        runmodel.UnknownUsageTokens(outReason),
		ContextTokens: ctxTok,
		WindowTokens:  winTok,
		Cumulative:    true,
		Source:        source,
		At:            time.Now(),
	}
	err := p.obs.Emit(runmodel.ProgressEvent{
		Run:   p.spec.Run,
		Kind:  runmodel.EventUsage,
		At:    ev.At,
		Usage: &ev,
	})
	if err != nil && p.onError != nil {
		p.onError(err)
	}
}
