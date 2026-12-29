package backend

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"

	"teda/internal/uiprotocol"
)

func (t *taskService) listCompletions(out uiprotocol.TasksListOut, args uiprotocol.TasksListArgs) (uiprotocol.TasksListOut, *uiprotocol.Problem) {
	ws := t.workspaces[args.WorkspaceRef]
	after, afterErr := time.Parse(time.RFC3339Nano, args.CompletedAfter)
	through, throughErr := time.Parse(time.RFC3339Nano, args.CompletedThrough)
	if ws == nil || ws.Root == "" || afterErr != nil || throughErr != nil || after.IsZero() || through.Before(after) ||
		args.Query != "" || args.Limit < 1 || args.Limit > taskMaxPage {
		return out, taskInvalid("完成任务扫描需要已登记的工程、有效时间范围和页大小。")
	}
	if !t.workspaceAliasCurrent(ws) {
		return out, problem(uiprotocol.CodeRegistrationChanged, "工程登记路径已变化，请重新加载受信配置。", false)
	}
	var task, run string
	if args.Cursor != "" {
		raw, identity, ok := strings.Cut(args.Cursor, "|")
		at, err := time.Parse(time.RFC3339Nano, raw)
		id, r, hasRun := strings.Cut(identity, "|")
		if !ok || err != nil || !taskIDPattern.MatchString(id) || hasRun && !taskRunIDPattern.MatchString(r) ||
			at.Before(after) || at.After(through) {
			return out, taskInvalid("完成任务扫描的游标不合法。")
		}
		if !hasRun {
			r = "~"
		}
		after, task, run = at, id, r
	}
	out.WorkspaceRef = ws.Ref
	out.ProjectBinding = projectBinding(ws.Root)
	rows := t.cfg.Runtime.CodingCompletions(ws.Root, after, through, task, run, args.Limit+1)
	out.HasMore = len(rows) > args.Limit
	for _, row := range rows[:min(len(rows), args.Limit)] {
		out.Completions = append(out.Completions, uiprotocol.TaskCompletionOut{
			TaskID: row.TaskID, Run: row.Run, Stage: string(row.Stage), Revision: row.Revision,
			GrantEpoch: row.GrantEpoch, CompletedAt: stamp(row.At), SupersededAt: stamp(row.SupersededAt), FirstEventSeq: row.FirstEventSeq,
		})
	}
	if out.HasMore {
		last := out.Completions[len(out.Completions)-1]
		at := last.CompletedAt
		if last.SupersededAt != "" {
			at = last.SupersededAt
		}
		out.NextCursor = at + "|" + last.TaskID + "|" + last.Run
	}
	return out, nil
}

func projectBinding(root string) string {
	sum := sha256.Sum256([]byte(cleanRealPath(root)))
	return hex.EncodeToString(sum[:])
}
