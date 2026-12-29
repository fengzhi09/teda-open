package backend

import (
	"context"
	"path"
	"strings"

	"teda/internal/taskruntime"
	"teda/internal/uiprotocol"
)

const (
	maxC1PatchReadBytes = 256 * 1024
	maxC1SingleDiffSize = 32 * 1024
)

type c1FilePatchSummary struct {
	RelPath     string
	Additions   int
	Deletions   int
	UnifiedDiff string
}

// parseUnifiedPatchByFile 解析候选冻结补丁，按工程相对路径提取增删行数与只读单文件 unified diff。
// 严格忽略含路径穿越或绝对路径的异常段，确保不向网页暴露任何宿主路径。
func parseUnifiedPatchByFile(patch string) map[string]c1FilePatchSummary {
	out := make(map[string]c1FilePatchSummary)
	if strings.TrimSpace(patch) == "" {
		return out
	}

	var (
		curPath string
		curAdd  int
		curDel  int
		curBuf  strings.Builder
		inHunk  bool
	)

	flush := func() {
		if curPath == "" {
			return
		}
		diffText := strings.TrimRight(curBuf.String(), "\n")
		if len(diffText) > maxC1SingleDiffSize {
			diffText = diffText[:maxC1SingleDiffSize] + "\n... (diff 已按 32KiB 上限截断)"
		}
		out[curPath] = c1FilePatchSummary{
			RelPath:     curPath,
			Additions:   curAdd,
			Deletions:   curDel,
			UnifiedDiff: diffText,
		}
	}

	for _, rawLine := range strings.Split(strings.ReplaceAll(patch, "\r\n", "\n"), "\n") {
		if strings.HasPrefix(rawLine, "diff --git ") {
			flush()
			curPath = extractGitDiffRelPath(rawLine)
			curAdd, curDel, inHunk = 0, 0, false
			curBuf.Reset()
			continue
		}
		if curPath == "" && strings.HasPrefix(rawLine, "+++ ") {
			p := sanitizePatchRelPath(strings.TrimPrefix(rawLine, "+++ "))
			if p != "" {
				curPath = p
				curAdd, curDel, inHunk = 0, 0, false
				curBuf.Reset()
			}
			continue
		}
		if curPath == "" {
			continue
		}
		if strings.HasPrefix(rawLine, "+++ ") {
			if p := sanitizePatchRelPath(strings.TrimPrefix(rawLine, "+++ ")); p != "" {
				curPath = p
			}
			continue
		}
		if strings.HasPrefix(rawLine, "--- ") || strings.HasPrefix(rawLine, "index ") ||
			strings.HasPrefix(rawLine, "new file mode") || strings.HasPrefix(rawLine, "deleted file mode") {
			continue
		}
		if strings.HasPrefix(rawLine, "@@ ") {
			inHunk = true
			if curBuf.Len() < maxC1SingleDiffSize {
				curBuf.WriteString(rawLine)
				curBuf.WriteByte('\n')
			}
			continue
		}
		if !inHunk {
			continue
		}
		if strings.HasPrefix(rawLine, "+") && !strings.HasPrefix(rawLine, "+++") {
			curAdd++
		} else if strings.HasPrefix(rawLine, "-") && !strings.HasPrefix(rawLine, "---") {
			curDel++
		}
		if curBuf.Len() < maxC1SingleDiffSize {
			curBuf.WriteString(rawLine)
			curBuf.WriteByte('\n')
		}
	}
	flush()
	return out
}

func extractGitDiffRelPath(header string) string {
	// 形如: diff --git a/scripts/player.gd b/scripts/player.gd
	rest := strings.TrimSpace(strings.TrimPrefix(header, "diff --git "))
	parts := strings.Fields(rest)
	if len(parts) >= 2 {
		if p := sanitizePatchRelPath(parts[len(parts)-1]); p != "" {
			return p
		}
		return sanitizePatchRelPath(parts[0])
	}
	return ""
}

func sanitizePatchRelPath(raw string) string {
	p := strings.TrimSpace(raw)
	if p == "" || p == "/dev/null" {
		return ""
	}
	p = strings.Trim(p, `"`)
	if idx := strings.IndexByte(p, '\t'); idx >= 0 {
		p = strings.TrimSpace(p[:idx])
	}
	p = strings.TrimPrefix(p, "a/")
	p = strings.TrimPrefix(p, "b/")
	if strings.HasPrefix(p, "/") || strings.Contains(p, ":\\") {
		return ""
	}
	cleaned := path.Clean(strings.ReplaceAll(p, "\\", "/"))
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return ""
	}
	return cleaned
}

// buildTaskC1Subtasks 从任务运行视图和真实事件流构建 C1 右侧子任务清单与 event_seq 锚点。
func buildTaskC1Subtasks(detail uiprotocol.TaskDetailOut, events []taskruntime.EventView) []uiprotocol.TaskLinkedSubtaskOut {
	if detail.CodingSOP != nil && len(detail.CodingSOP.Nodes) > 0 {
		items := make([]uiprotocol.TaskLinkedSubtaskOut, 0, len(detail.CodingSOP.Nodes))
		for _, node := range detail.CodingSOP.Nodes {
			title := strings.TrimSpace(node.Summary)
			if title == "" {
				title = strings.TrimSpace(node.ID + " " + node.Kind)
			}
			anchor := findEventSeqForKeywords(events, node.ID, node.Ref, title)
			items = append(items, uiprotocol.TaskLinkedSubtaskOut{
				ID:             node.ID,
				Title:          title,
				Status:         normalizeSubtaskStatus(node.Status),
				AnchorEventSeq: anchor,
			})
		}
		return items
	}

	// 非 CodingSOP 任务：从真实命令/工具事件提炼子任务，按 tool.call_id 合并 started/completed，避免重复行。
	var items []uiprotocol.TaskLinkedSubtaskOut
	byCall := make(map[string]int)
	for _, ev := range events {
		cmdStr := strings.TrimSpace(string(ev.Command))
		if ev.Tool != nil {
			callKey := strings.TrimSpace(string(ev.Tool.Call))
			if callKey == "" {
				callKey = strings.TrimSpace(string(ev.Tool.Dispatch))
			}
			status := normalizeSubtaskStatus(string(ev.Tool.Status))
			title := strings.TrimSpace(ev.Text)
			if title == "" {
				title = cmdStr
			}
			if len([]rune(title)) > 72 {
				title = string([]rune(title)[:72]) + "…"
			}
			if callKey != "" {
				if idx, ok := byCall[callKey]; ok {
					items[idx].Status = status
					if status == "done" || status == "failed" {
						items[idx].AnchorEventSeq = ev.Seq
					}
					continue
				}
				byCall[callKey] = len(items)
			}
			items = append(items, uiprotocol.TaskLinkedSubtaskOut{
				ID:             "ev-" + uitoa(ev.Seq),
				Title:          title,
				Status:         status,
				AnchorEventSeq: ev.Seq,
			})
			continue
		}
		evKind := string(ev.Kind)
		if cmdStr == "" || evKind == "run_started" || evKind == "run_completed" {
			continue
		}
		title := cmdStr
		if len([]rune(title)) > 72 {
			title = string([]rune(title)[:72]) + "…"
		}
		items = append(items, uiprotocol.TaskLinkedSubtaskOut{
			ID:             "ev-" + uitoa(ev.Seq),
			Title:          title,
			Status:         "done",
			AnchorEventSeq: ev.Seq,
		})
	}
	return items
}

func normalizeSubtaskStatus(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "passed", "completed", "done", "ok", "succeeded", "verified":
		return "done"
	case "running", "in_progress", "active", "pending", "waiting":
		return "running"
	case "failed", "error", "rejected", "blocked", "canceled":
		return "failed"
	default:
		if strings.TrimSpace(raw) == "" {
			return "pending"
		}
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

func findEventSeqForKeywords(events []taskruntime.EventView, keywords ...string) uint64 {
	var cleanKeys []string
	for _, k := range keywords {
		k = strings.ToLower(strings.TrimSpace(k))
		if len(k) >= 3 {
			cleanKeys = append(cleanKeys, k)
		}
	}
	var lastCmdSeq uint64
	for _, ev := range events {
		cmdStr := string(ev.Command)
		if strings.TrimSpace(cmdStr) != "" || ev.Tool != nil {
			lastCmdSeq = ev.Seq
		}
		haystack := strings.ToLower(cmdStr + " " + ev.Text)
		for _, k := range cleanKeys {
			if strings.Contains(haystack, k) {
				return ev.Seq
			}
		}
	}
	return lastCmdSeq
}

func findEventSeqForRelPath(events []taskruntime.EventView, relPath string) uint64 {
	norm := strings.ToLower(strings.TrimSpace(relPath))
	if norm == "" {
		return 0
	}
	base := strings.ToLower(path.Base(norm))
	var baseHit, lastCmd uint64
	for _, ev := range events {
		cmdStr := string(ev.Command)
		if strings.TrimSpace(cmdStr) != "" || ev.Tool != nil {
			lastCmd = ev.Seq
		}
		haystack := strings.ToLower(cmdStr + " " + ev.Text)
		if strings.Contains(haystack, norm) {
			return ev.Seq
		}
		if baseHit == 0 && len(base) >= 3 && strings.Contains(haystack, base) {
			baseHit = ev.Seq
		}
	}
	if baseHit != 0 {
		return baseHit
	}
	return lastCmd
}

func (s *Service) loadTaskEventsForC1(ctx context.Context, taskID string) []taskruntime.EventView {
	if s == nil || s.tasks == nil || s.tasks.cfg.Runtime == nil || strings.TrimSpace(taskID) == "" {
		return nil
	}
	page, err := s.tasks.cfg.Runtime.Events(ctx, taskID, 0, 200)
	if err != nil {
		return nil
	}
	return page.Events
}

func (s *Service) loadCandidatePatchSummaries(ctx context.Context, guard validatedDeliveryGuard) map[string]c1FilePatchSummary {
	if s == nil || s.tasks == nil || s.tasks.cfg.Artifacts == nil || guard.dc.Candidate.ID == "" {
		return nil
	}
	ref := "patch/" + string(guard.dc.Candidate.ID)
	var (
		buf    strings.Builder
		offset uint64
	)
	for buf.Len() < maxC1PatchReadBytes {
		page, err := s.tasks.cfg.Artifacts.ReadArtifact(ctx, guard.dc.TaskID, ref, offset)
		if err != nil {
			return nil
		}
		buf.Write(page.Data)
		if page.EOF || page.Next <= offset {
			break
		}
		offset = page.Next
	}
	return parseUnifiedPatchByFile(buf.String())
}

func (s *Service) enrichTaskDetailC1(ctx context.Context, out uiprotocol.TaskDetailOut) uiprotocol.TaskDetailOut {
	if responseViewOf(ctx) == viewLegacy {
		return out
	}
	events := s.loadTaskEventsForC1(ctx, out.TaskID)
	if len(events) == 0 && (out.CodingSOP == nil || len(out.CodingSOP.Nodes) == 0) {
		return out
	}
	out.Subtasks = buildTaskC1Subtasks(out, events)
	if len(out.Artifacts) > 0 {
		var lastSeq uint64
		if len(events) > 0 {
			lastSeq = events[len(events)-1].Seq
		}
		arts := make([]uiprotocol.TaskArtifactOut, len(out.Artifacts))
		copy(arts, out.Artifacts)
		for i := range arts {
			if arts[i].Title == "" {
				arts[i].Title = arts[i].Ref
			}
			if arts[i].AnchorEventSeq == 0 {
				if seq := findEventSeqForKeywords(events, arts[i].Ref, arts[i].CandidateID, arts[i].Kind); seq != 0 {
					arts[i].AnchorEventSeq = seq
				} else {
					arts[i].AnchorEventSeq = lastSeq
				}
			}
		}
		out.Artifacts = arts
	}
	return out
}

func uitoa(v uint64) string {
	if v == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}
