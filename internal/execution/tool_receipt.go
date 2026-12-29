package execution

import (
	"crypto/sha256"
	"strings"
	"unicode"

	"teda/internal/runmodel"
)

type observedTool struct {
	start    [sha256.Size]byte
	started  bool
	terminal string
	conflict bool
}

func validToolID(id string) bool {
	return id != "" && strings.IndexFunc(id, unicode.IsControl) < 0 && strings.TrimSpace(id) == id
}

// emitTool keeps correlation within the already admitted session.
func (p *projector) emitTool(session string, u *updateFrame, child bool) {
	if session == "" {
		return
	}
	id := u.ToolCallID
	if !validToolID(id) || p.redact(id) != id {
		id = ""
	}
	start := u.SessionUpdate == updateToolCall
	terminal := u.Status == "completed" || u.Status == "failed"
	if !start && !terminal {
		return
	}
	receipt := runmodel.NewToolReceipt(p.spec, p.phase, session, id)
	if start {
		title := "kind=" + truncate(u.Kind, 32) + " title=" + truncate(p.redact(u.toolTitle), 240)
		p.observeTool(receipt, runmodel.EventCommandStarted, u.toolStart, "", title, child)
	}
	if terminal {
		p.observeTool(receipt, runmodel.EventCommandFinished, u.toolStart, u.Status, "status="+u.Status, child)
	}
}

func (p *projector) observeTool(receipt runmodel.ToolReceipt, kind runmodel.EventKind, signature [sha256.Size]byte, terminal, text string, child bool) {
	// Serialize state and emission so observers see the same order as the reducer.
	p.toolMu.Lock()
	defer p.toolMu.Unlock()
	if receipt.Call != "" {
		if p.tools == nil {
			p.tools = make(map[runmodel.ToolCallID]observedTool)
		}
		prev := p.tools[receipt.Call]
		if prev.conflict {
			return
		}
		switch {
		case terminal == "" && prev.started && prev.start == signature:
			return
		case terminal != "" && prev.terminal == terminal:
			return
		case terminal == "" && (prev.started || prev.terminal != ""):
			receipt.Status = runmodel.ToolConflict
		case terminal != "" && prev.terminal != "":
			receipt.Status = runmodel.ToolConflict
		case terminal == "":
			prev.started, prev.start = true, signature
			receipt.Status = runmodel.ToolStarted
		case !prev.started:
			prev.terminal, receipt.Status = terminal, runmodel.ToolOrphaned
		case terminal == "completed":
			prev.terminal, receipt.Status = terminal, runmodel.ToolCompleted
		default:
			prev.terminal, receipt.Status = terminal, runmodel.ToolFailed
		}
		prev.conflict = receipt.Status == runmodel.ToolConflict
		p.tools[receipt.Call] = prev
	} else {
		p.missingToolID = true
	}
	if child {
		kind = runmodel.EventNativeSubagent
	}
	exit := 0
	if terminal == "failed" {
		exit = 1
	}
	p.emitEvidence(kind, "", exit, text, nil, &receipt, nil)
}

func (p *projector) unresolvedTools() bool {
	p.toolMu.Lock()
	defer p.toolMu.Unlock()
	if p.missingToolID {
		return true
	}
	for _, tool := range p.tools {
		if !tool.started || tool.terminal == "" || tool.conflict {
			return true
		}
	}
	return false
}
