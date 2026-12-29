package backend

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strconv"
	"strings"

	"teda/internal/builtins"
	"teda/internal/goalbook"
	"teda/internal/resource"
	"teda/internal/uiprotocol"
)

const (
	boardDocsRefVersion   = "v1"
	boardDocsMaxQueryLen  = 256
	boardDocsMaxRefLen    = 1024
	defaultBoardDocsBytes = 16 * 1024
)

// boardDocsMaxBytes 限制单次正文读取上限，防止大响应；测试可按需收紧以验证预算拒绝。
var boardDocsMaxBytes = defaultBoardDocsBytes

type boardDocEntry struct {
	kind      string // "file" 或 "section"
	relPath   string
	sectionID string
	title     string
	source    string
	digest    string
	reason    string
	searchKey string
}

type parsedDocRef struct {
	wsID      string
	goalID    string
	goalRev   uint64
	suiteID   string
	suiteRev  int
	kind      string
	relPath   string
	sectionID string
	digest    string
}

func (s *Service) boardGetDocs(
	ctx context.Context,
	st *goalbook.Store,
	goalID string,
	q uiprotocol.BoardDocsQuery,
) (*uiprotocol.BoardDocsResult, *uiprotocol.Problem) {
	if goalID == "" || q.GoalRevision == 0 {
		return nil, problem(uiprotocol.CodeInvalidArgument, "查看目标资料必须提供 goal_id 与 goal_revision。", false)
	}
	query := strings.TrimSpace(q.Query)
	refRaw := strings.TrimSpace(q.Ref)
	if len(query) > boardDocsMaxQueryLen || len(refRaw) > boardDocsMaxRefLen {
		return nil, problem(uiprotocol.CodeInvalidArgument, "资料查询参数超出允许长度。", false)
	}

	g, err := st.GetGoal(goalID)
	if err != nil {
		return nil, boardProblem(err)
	}
	if g.Revision != q.GoalRevision {
		return nil, problem(uiprotocol.CodeRevisionMismatch, "目标修订已变化，请刷新后重试。", false)
	}
	if g.Status == goalbook.GoalCanceled || g.Status == goalbook.GoalCompleted {
		return nil, problem(uiprotocol.CodeInvalidState, "已结束或已取消的目标不能查看套件资料。", false)
	}
	if g.Suite == nil {
		return nil, problem(uiprotocol.CodeInvalidState, "请先为目标选用预置套件后再查看资料。", false)
	}
	if _, ok := lookupBuiltinSuite(g.Suite.SuiteID, g.Suite.SuiteRevision); !ok {
		return nil, problem(uiprotocol.CodeInvalidState, "目标绑定的套件或修订不受支持，已拒绝查看资料。", false)
	}
	suiteRev, err := strconv.Atoi(strings.TrimSpace(g.Suite.SuiteRevision))
	if err != nil || suiteRev <= 0 {
		return nil, problem(uiprotocol.CodeInvalidState, "目标绑定的套件修订不合法。", false)
	}

	wsID := s.boardWorkspaceID()
	cat, err := builtins.Open(ctx, s.boardBuiltinsResourceDir(), wsID)
	if err != nil {
		return nil, docsProblem(ctx, err)
	}
	defer func() { _ = cat.Close() }()

	suites, err := cat.ListDocs(ctx, g.Suite.SuiteID)
	if err != nil {
		return nil, docsProblem(ctx, err)
	}
	if len(suites) == 0 {
		return nil, problem(uiprotocol.CodeAccessDenied, "目标所选套件当前未获授权或已停用，无法查看资料。", false)
	}
	sd := suites[0]
	if sd.Revision != suiteRev {
		return nil, problem(uiprotocol.CodeRevisionMismatch, "目标绑定的套件修订与当前生效修订不一致，已拒绝查看。", false)
	}

	entries := buildBoardDocEntries(sd)
	if refRaw == "" {
		items := filterBoardDocEntries(entries, wsID, g.ID, g.Revision, sd.SuiteID, sd.Revision, query)
		return &uiprotocol.BoardDocsResult{Items: items}, nil
	}

	parsed, prob := parseBoardDocRef(refRaw)
	if prob != nil {
		return nil, prob
	}
	if parsed.wsID != wsID {
		return nil, problem(uiprotocol.CodeAccessDenied, "资料引用不属于当前工作区，已拒绝访问。", false)
	}
	if parsed.goalID != g.ID {
		return nil, problem(uiprotocol.CodeAccessDenied, "资料引用不属于当前目标，已拒绝访问。", false)
	}
	if parsed.goalRev != g.Revision {
		return nil, problem(uiprotocol.CodeRevisionMismatch, "资料引用对应旧目标修订，请刷新后重试。", false)
	}
	if parsed.suiteID != g.Suite.SuiteID {
		return nil, problem(uiprotocol.CodeAccessDenied, "资料引用不属于当前目标绑定的套件，已拒绝访问。", false)
	}
	if parsed.suiteRev != suiteRev {
		return nil, problem(uiprotocol.CodeRevisionMismatch, "资料引用对应旧套件修订，已拒绝访问。", false)
	}

	entry, ok := findBoardDocEntry(entries, parsed.kind, parsed.relPath, parsed.sectionID)
	if !ok {
		return nil, problem(uiprotocol.CodeNotFound, "指定的套件资料或章节不存在。", false)
	}
	if !strings.EqualFold(parsed.digest, entry.digest) {
		return nil, problem(uiprotocol.CodeConflict, "资料摘要与当前套件目录不一致，已拒绝读取。", false)
	}

	res, err := cat.ReadFile(ctx, builtins.ReadFileRequest{
		SuiteID:        g.Suite.SuiteID,
		Revision:       suiteRev,
		RelPath:        entry.relPath,
		SectionID:      entry.sectionID,
		ExpectedDigest: parsed.digest,
		MaxBytes:       boardDocsMaxBytes,
	})
	if err != nil {
		return nil, docsProblem(ctx, err)
	}

	item := uiprotocol.BoardDocItem{
		Ref:    refRaw,
		Title:  entry.title,
		Source: entry.source,
		Digest: res.SHA256,
		Reason: entry.reason,
	}
	return &uiprotocol.BoardDocsResult{
		Items: []uiprotocol.BoardDocItem{item},
		Body:  string(res.Content),
	}, nil
}

func buildBoardDocEntries(sd builtins.SuiteDocs) []boardDocEntry {
	out := make([]boardDocEntry, 0, len(sd.Docs)+len(sd.Sections))
	for _, d := range sd.Docs {
		reason := fmt.Sprintf("目标绑定套件 %s@%d 文件目录", sd.SuiteID, sd.Revision)
		if d.IsEntry {
			reason = fmt.Sprintf("目标绑定套件 %s@%d 入口说明", sd.SuiteID, sd.Revision)
		}
		out = append(out, boardDocEntry{
			kind:      "file",
			relPath:   d.RelPath,
			title:     d.RelPath,
			source:    fmt.Sprintf("%s/%s@%d:%s", sd.Source, sd.SuiteID, sd.Revision, d.RelPath),
			digest:    d.SHA256,
			reason:    reason,
			searchKey: strings.ToLower(d.RelPath + " " + d.Kind + " " + sd.Title + " " + sd.Summary),
		})
	}
	for _, sec := range sd.Sections {
		out = append(out, boardDocEntry{
			kind:      "section",
			relPath:   sec.RelPath,
			sectionID: sec.ID,
			title:     sec.Title,
			source:    fmt.Sprintf("%s/%s@%d:%s#%s", sd.Source, sd.SuiteID, sd.Revision, sec.RelPath, sec.ID),
			digest:    sec.SHA256,
			reason:    fmt.Sprintf("目标绑定套件 %s@%d 章节（%s）", sd.SuiteID, sd.Revision, sec.RelPath),
			searchKey: strings.ToLower(sec.Title + " " + sec.ID + " " + sec.RelPath),
		})
	}
	return out
}

func filterBoardDocEntries(
	entries []boardDocEntry,
	wsID, goalID string,
	goalRev uint64,
	suiteID string,
	suiteRev int,
	query string,
) []uiprotocol.BoardDocItem {
	qLower := strings.ToLower(query)
	items := make([]uiprotocol.BoardDocItem, 0, len(entries))
	for _, e := range entries {
		reason := e.reason
		if qLower != "" {
			switch {
			case strings.Contains(strings.ToLower(e.title), qLower):
				reason = fmt.Sprintf("命中标题「%s」（%s）", query, e.reason)
			case strings.Contains(strings.ToLower(e.relPath), qLower):
				reason = fmt.Sprintf("命中路径「%s」（%s）", query, e.reason)
			case strings.Contains(e.searchKey, qLower):
				reason = fmt.Sprintf("命中关键词「%s」（%s）", query, e.reason)
			default:
				continue
			}
		}
		items = append(items, uiprotocol.BoardDocItem{
			Ref:    formatBoardDocRef(wsID, goalID, goalRev, suiteID, suiteRev, e),
			Title:  e.title,
			Source: e.source,
			Digest: e.digest,
			Reason: reason,
		})
	}
	return items
}

func formatBoardDocRef(wsID, goalID string, goalRev uint64, suiteID string, suiteRev int, e boardDocEntry) string {
	return strings.Join([]string{
		boardDocsRefVersion,
		wsID,
		goalID,
		strconv.FormatUint(goalRev, 10),
		suiteID,
		strconv.Itoa(suiteRev),
		e.kind,
		e.relPath,
		e.sectionID,
		e.digest,
	}, "|")
}

func parseBoardDocRef(raw string) (parsedDocRef, *uiprotocol.Problem) {
	parts := strings.Split(raw, "|")
	if len(parts) != 10 || parts[0] != boardDocsRefVersion {
		return parsedDocRef{}, problem(uiprotocol.CodeInvalidArgument, "资料引用格式不合法。", false)
	}
	goalRev, err := strconv.ParseUint(parts[3], 10, 64)
	if err != nil || goalRev == 0 {
		return parsedDocRef{}, problem(uiprotocol.CodeInvalidArgument, "资料引用中的目标修订不合法。", false)
	}
	suiteRev, err := strconv.Atoi(parts[5])
	if err != nil || suiteRev <= 0 {
		return parsedDocRef{}, problem(uiprotocol.CodeInvalidArgument, "资料引用中的套件修订不合法。", false)
	}
	kind := parts[6]
	if kind != "file" && kind != "section" {
		return parsedDocRef{}, problem(uiprotocol.CodeInvalidArgument, "资料引用类型不合法。", false)
	}
	relPath := parts[7]
	if !isSafeDocRelPath(relPath) {
		return parsedDocRef{}, problem(uiprotocol.CodeInvalidArgument, "资料引用路径非法或越界。", false)
	}
	sectionID := parts[8]
	if kind == "section" && sectionID == "" {
		return parsedDocRef{}, problem(uiprotocol.CodeInvalidArgument, "章节引用缺少章节标识。", false)
	}
	if kind == "file" && sectionID != "" {
		return parsedDocRef{}, problem(uiprotocol.CodeInvalidArgument, "文件引用不应包含章节标识。", false)
	}
	digest := strings.TrimSpace(parts[9])
	if digest == "" {
		return parsedDocRef{}, problem(uiprotocol.CodeInvalidArgument, "资料引用缺少内容摘要。", false)
	}
	return parsedDocRef{
		wsID:      parts[1],
		goalID:    parts[2],
		goalRev:   goalRev,
		suiteID:   parts[4],
		suiteRev:  suiteRev,
		kind:      kind,
		relPath:   relPath,
		sectionID: sectionID,
		digest:    digest,
	}, nil
}

func isSafeDocRelPath(p string) bool {
	if p == "" || strings.HasPrefix(p, "/") || strings.Contains(p, "\\") || strings.Contains(p, "\x00") {
		return false
	}
	cleaned := path.Clean(p)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || cleaned != p {
		return false
	}
	return cleaned != "resource.yaml"
}

func findBoardDocEntry(entries []boardDocEntry, kind, relPath, sectionID string) (boardDocEntry, bool) {
	for _, e := range entries {
		if e.kind == kind && e.relPath == relPath && e.sectionID == sectionID {
			return e, true
		}
	}
	return boardDocEntry{}, false
}

func docsProblem(ctx context.Context, err error) *uiprotocol.Problem {
	switch {
	case errors.Is(err, resource.ErrForbidden), errors.Is(err, resource.ErrDisabled):
		return problem(uiprotocol.CodeAccessDenied, "目标所选套件未获授权或已停用，已拒绝读取。", false)
	case errors.Is(err, resource.ErrNotFound), errors.Is(err, builtins.ErrUnknownSuite):
		return problem(uiprotocol.CodeNotFound, "指定的套件资料或章节不存在。", false)
	case errors.Is(err, resource.ErrBudgetExceeded):
		return problem(uiprotocol.CodeBudgetExceeded, "资料正文超出单次读取字节上限，请改选具体章节。", false)
	case errors.Is(err, resource.ErrDigestMismatch), errors.Is(err, resource.ErrRevisionConflict):
		return problem(uiprotocol.CodeConflict, "资料摘要校验不通过，已拒绝读取。", false)
	case errors.Is(err, resource.ErrPathUnsafe), errors.Is(err, resource.ErrInvalidArgument), errors.Is(err, resource.ErrInvalidManifest):
		return problem(uiprotocol.CodeInvalidArgument, "资料请求参数或路径不合法。", false)
	default:
		return mapError(ctx, err, "读取目标套件资料失败。")
	}
}
