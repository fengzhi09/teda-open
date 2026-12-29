package backend

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"teda/internal/goalbook"
	"teda/internal/runmodel"
	"teda/internal/taskruntime"
	"teda/internal/uiprotocol"
)

const experienceMaxCommandReceipts = 512

var experienceMu sync.Mutex

var (
	expReTokenPrefix = regexp.MustCompile(`\b(sk-[A-Za-z0-9_-]{6,}|gh[pousr]_[A-Za-z0-9]{10,}|github_pat_[A-Za-z0-9_]{10,}|glpat-[A-Za-z0-9_-]{8,}|xox[baprs]-[A-Za-z0-9-]{8,}|AKIA[0-9A-Z]{16}|AIza[0-9A-Za-z_-]{20,})\b`)
	expReJWT         = regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\b`)
	expReBearer      = regexp.MustCompile(`(?i)\bbearer\s+[A-Za-z0-9._~+/=-]{4,}`)
	expReSecretKV    = regexp.MustCompile(`(?i)(api[_-]?key|apikey|password|passwd|access[_-]?token|refresh[_-]?token|auth[_-]?token|token|secret|private[_-]?key)(["']?\s*[:=]\s*["']?)([^\s,"'};，。；]+)`)
	expReLongHex     = regexp.MustCompile(`\b[0-9a-fA-F]{32,}\b`)
	expReWhitespace  = regexp.MustCompile(`\s+`)
)

type experienceCommandReceipt struct {
	Func string                       `json:"func"`
	Hash string                       `json:"hash"`
	Item uiprotocol.ExperienceItemOut `json:"item"`
}

type experienceStateFile struct {
	Version  int                                 `json:"version"`
	Items    []uiprotocol.ExperienceItemOut      `json:"items"`
	Commands map[string]experienceCommandReceipt `json:"commands"`
}

func sanitizeExperienceText(raw string, maxRunes int) string {
	s := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, raw)
	s = expReTokenPrefix.ReplaceAllString(s, "[已脱敏]")
	s = expReJWT.ReplaceAllString(s, "[已脱敏]")
	s = expReBearer.ReplaceAllString(s, "Bearer [已脱敏]")
	s = expReSecretKV.ReplaceAllString(s, "${1}${2}[已脱敏]")
	s = expReLongHex.ReplaceAllString(s, "[已脱敏]")
	s = expReWhitespace.ReplaceAllString(strings.TrimSpace(s), " ")
	if maxRunes > 0 {
		runes := []rune(s)
		if len(runes) > maxRunes {
			s = string(runes[:maxRunes])
		}
	}
	return s
}

func cleanExperienceRelPath(raw string) string {
	p := strings.TrimSpace(strings.ReplaceAll(raw, `\`, "/"))
	if p == "" || strings.HasPrefix(p, "/") || strings.Contains(p, ":") {
		return ""
	}
	cleaned := path.Clean(p)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return ""
	}
	return sanitizeExperienceText(cleaned, 200)
}

func normalizeExperienceItem(item *uiprotocol.ExperienceItemOut) {
	if item.Applicability == nil {
		item.Applicability = []string{}
	}
	if item.Exclusions == nil {
		item.Exclusions = []string{}
	}
	if item.AuthorizedGoalIDs == nil {
		item.AuthorizedGoalIDs = []string{}
	}
	item.ActiveForGoal = false
}

func (s *Service) experienceFilePath() (string, *uiprotocol.Problem) {
	st, prob := s.openBoardStore()
	if prob != nil {
		return "", prob
	}
	return filepath.Join(st.Dir(), "experiences.json"), nil
}

func readExperienceState(filePath string) (*experienceStateFile, error) {
	state := &experienceStateFile{
		Version:  1,
		Items:    []uiprotocol.ExperienceItemOut{},
		Commands: map[string]experienceCommandReceipt{},
	}
	raw, err := os.ReadFile(filePath)
	if errors.Is(err, fs.ErrNotExist) {
		return state, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, state); err != nil {
		return nil, err
	}
	if state.Items == nil {
		state.Items = []uiprotocol.ExperienceItemOut{}
	}
	if state.Commands == nil {
		state.Commands = map[string]experienceCommandReceipt{}
	}
	for i := range state.Items {
		normalizeExperienceItem(&state.Items[i])
	}
	return state, nil
}

func writeExperienceState(filePath string, state *experienceStateFile) error {
	for i := range state.Items {
		normalizeExperienceItem(&state.Items[i])
	}
	for id, rec := range state.Commands {
		normalizeExperienceItem(&rec.Item)
		state.Commands[id] = rec
	}
	raw, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(filePath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".experiences-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(append(raw, '\n')); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, 0o600); err != nil {
		return err
	}
	return os.Rename(tmpName, filePath)
}

func (s *Service) checkExperienceWorkspace(reqWorkspaceIDs ...string) *uiprotocol.Problem {
	current := s.boardWorkspaceID()
	for _, raw := range reqWorkspaceIDs {
		v := strings.TrimSpace(raw)
		if v != "" && v != current {
			return problem(uiprotocol.CodeAccessDenied, "请求的工作空间与当前后台不一致，已拒绝跨工作区访问经验。", false)
		}
	}
	return nil
}

func (s *Service) guardExperienceWrite(commandID, expectedInstanceID string, workspaceIDs ...string) *uiprotocol.Problem {
	if prob := guardInstance(s.instanceID, expectedInstanceID); prob != nil {
		return prob
	}
	if !taskCommandPattern.MatchString(strings.TrimSpace(commandID)) {
		return problem(uiprotocol.CodeInvalidArgument, "command_id 必须是 1 到 64 字节的字母、数字、. _ : -，且以字母或数字开头。", false)
	}
	if prob := s.checkExperienceWorkspace(workspaceIDs...); prob != nil {
		return prob
	}
	if ws := s.workspaceIdentity(); ws.ReadOnly {
		return problem(uiprotocol.CodeInvalidState, ws.Reason, false)
	}
	return nil
}

func experienceGoalInOtherWorkspace(baseDir, currentWorkspaceID, goalID string) bool {
	if goalID == "" || goalID == uiprotocol.ExperienceWorkspaceGoalID {
		return false
	}
	entries, err := os.ReadDir(baseDir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() || strings.HasPrefix(name, ".") || name == currentWorkspaceID || strings.Contains(name, "..") {
			continue
		}
		if _, err := goalbook.ReadWorkspaceGoal(baseDir, name, goalID); err == nil {
			return true
		}
	}
	return false
}

func experienceGrantedTo(item uiprotocol.ExperienceItemOut, goalID string) bool {
	return slices.Contains(item.AuthorizedGoalIDs, goalID) ||
		slices.Contains(item.AuthorizedGoalIDs, uiprotocol.ExperienceWorkspaceGoalID)
}

func experienceActiveForGoal(item uiprotocol.ExperienceItemOut, queryGoalID string) bool {
	if item.Status != uiprotocol.ExperienceStatusAuthorized || item.Shared || item.Scope != uiprotocol.ExperienceScopePrivate {
		return false
	}
	if queryGoalID == "" {
		return true
	}
	return experienceGrantedTo(item, queryGoalID)
}

func findExperienceItemIndex(items []uiprotocol.ExperienceItemOut, id string) int {
	return slices.IndexFunc(items, func(it uiprotocol.ExperienceItemOut) bool { return it.ID == id })
}

func recordExperienceCommand(state *experienceStateFile, cmdID string, rec experienceCommandReceipt) {
	if state.Commands == nil {
		state.Commands = map[string]experienceCommandReceipt{}
	}
	if len(state.Commands) >= experienceMaxCommandReceipts {
		// 超限时只淘汰一个最旧的已完成回执；不阻塞新命令落盘。
		for key := range state.Commands {
			delete(state.Commands, key)
			break
		}
	}
	state.Commands[cmdID] = rec
}

func (s *Service) experienceList(ctx context.Context, args uiprotocol.ExperienceListArgs) (uiprotocol.ExperienceListOut, *uiprotocol.Problem) {
	var out uiprotocol.ExperienceListOut
	if err := ctx.Err(); err != nil {
		return out, mapError(ctx, err, "请求已取消。")
	}
	if prob := s.checkExperienceWorkspace(args.WorkspaceID, args.ExpectedWorkspaceID); prob != nil {
		return out, prob
	}
	filePath, prob := s.experienceFilePath()
	if prob != nil {
		return out, prob
	}
	experienceMu.Lock()
	state, err := readExperienceState(filePath)
	experienceMu.Unlock()
	if err != nil {
		return out, problem(uiprotocol.CodeInternal, "读取经验列表失败。", false)
	}
	goalID := strings.TrimSpace(args.GoalID)
	items := make([]uiprotocol.ExperienceItemOut, 0, len(state.Items))
	currentWS := s.boardWorkspaceID()
	for _, it := range state.Items {
		if it.WorkspaceID != currentWS {
			continue
		}
		item := it
		normalizeExperienceItem(&item)
		item.ActiveForGoal = experienceActiveForGoal(item, goalID)
		items = append(items, item)
	}
	out.GoalID = goalID
	out.Items = items
	return out, nil
}

func (s *Service) experienceExtract(ctx context.Context, args uiprotocol.ExperienceExtractArgs) (uiprotocol.ExperienceExtractOut, *uiprotocol.Problem) {
	var out uiprotocol.ExperienceExtractOut
	if prob := s.guardExperienceWrite(args.CommandID, args.ExpectedBackendInstanceID, args.WorkspaceID, args.ExpectedWorkspaceID); prob != nil {
		return out, prob
	}
	taskID := strings.TrimSpace(args.TaskID)
	if taskID == "" || !taskIDPattern.MatchString(taskID) {
		return out, problem(uiprotocol.CodeInvalidArgument, "task_id 不能为空且不合法。", false)
	}
	if s.tasks == nil || s.tasks.cfg.Runtime == nil {
		return out, problem(uiprotocol.CodeCapabilityUnavailable, "当前后台未接入任务运行时，无法核验任务状态。", false)
	}
	view, prob := s.tasks.loadTask(ctx, taskID)
	if prob != nil {
		return out, prob
	}

	st, prob := s.openBoardStore()
	if prob != nil {
		return out, prob
	}
	goalsForTask, _ := st.FindGoalsByTaskID(view.ID)
	belongs := s.taskBelongsToWorkspace(view)
	if !belongs {
		for _, g := range goalsForTask {
			if g.ID != "" {
				belongs = true
				break
			}
		}
	}
	if !belongs {
		return out, problem(uiprotocol.CodeAccessDenied, "任务不属于当前工作区，拒绝抽取经验。", false)
	}
	if view.Stage != taskruntime.StageSucceeded || (view.Verification != nil && view.Verification.Verdict != "" && view.Verification.Verdict != runmodel.VerdictVerified) {
		return out, problem(uiprotocol.CodeInvalidState, "任务未处于终态通过或独立验收通过，不能抽取为可复用经验。", false)
	}

	filePath, prob := s.experienceFilePath()
	if prob != nil {
		return out, prob
	}
	item, buildProb := s.buildExperienceCandidate(view, goalsForTask)
	if buildProb != nil {
		return out, buildProb
	}
	cmdID := strings.TrimSpace(args.CommandID)
	reqHash, err := hashInteractionCommand(uiprotocol.FuncExperienceExtract, struct {
		CommandID string `json:"command_id"`
		TaskID    string `json:"task_id"`
	}{args.CommandID, taskID})
	if err != nil {
		return out, problem(uiprotocol.CodeInternal, "请求摘要计算失败。", false)
	}

	experienceMu.Lock()
	defer experienceMu.Unlock()
	state, err := readExperienceState(filePath)
	if err != nil {
		return out, problem(uiprotocol.CodeInternal, "读取经验存储失败。", false)
	}
	if rec, ok := state.Commands[cmdID]; ok {
		if rec.Func != uiprotocol.FuncExperienceExtract || rec.Hash != reqHash {
			return out, problem(uiprotocol.CodeConflict, "同一 command_id 已用于不同请求，未重新执行。", false)
		}
		res := rec.Item
		res.ActiveForGoal = experienceActiveForGoal(res, "")
		out.Experience = res
		out.Replayed = true
		return out, nil
	}

	existingIdx := findExperienceItemIndex(state.Items, item.ID)
	if existingIdx >= 0 {
		item = state.Items[existingIdx]
	} else {
		now := time.Now().UTC().Format(time.RFC3339Nano)
		item.CreatedAt = now
		item.UpdatedAt = now
		state.Items = append(state.Items, item)
	}
	normalizeExperienceItem(&item)
	item.ActiveForGoal = false
	recordExperienceCommand(state, cmdID, experienceCommandReceipt{
		Func: uiprotocol.FuncExperienceExtract, Hash: reqHash, Item: item,
	})
	if err := writeExperienceState(filePath, state); err != nil {
		return out, problem(uiprotocol.CodeInternal, "保存经验候选失败，未落盘。", false)
	}
	item.ActiveForGoal = experienceActiveForGoal(item, "")
	out.Experience = item
	return out, nil
}

func (s *Service) buildExperienceCandidate(view taskruntime.TaskView, linkedGoals []goalbook.Goal) (uiprotocol.ExperienceItemOut, *uiprotocol.Problem) {
	var goal *goalbook.Goal
	for i := range linkedGoals {
		g := linkedGoals[i]
		if strings.TrimSpace(g.ID) == "" {
			continue
		}
		goal = &g
		break
	}
	if goal == nil {
		if gid := codingTaskGoalID(view); gid != "" {
			if st, prob := s.openBoardStore(); prob == nil {
				if g, err := st.GetGoal(gid); err == nil {
					goal = &g
				}
			}
		}
	}

	sourceGoalID := ""
	if goal != nil {
		sourceGoalID = goal.ID
	} else {
		sourceGoalID = codingTaskGoalID(view)
	}
	rawTitle := view.Goal
	if goal != nil && strings.TrimSpace(goal.Title) != "" {
		rawTitle = goal.Title
	}
	title := sanitizeExperienceText(rawTitle, 120)
	if title == "" {
		title = "已通过独立验收的任务经验"
	}

	applicability := []string{}
	if goal != nil && goal.Suite != nil {
		if goal.Suite.SuiteID != "" {
			applicability = append(applicability, sanitizeExperienceText("suite:"+goal.Suite.SuiteID, 80))
		}
		if d := goal.Suite.Dimensions; d != nil {
			for _, pair := range [][2]string{
				{"deliverable", d.Deliverable}, {"intent", d.Intent}, {"stage", d.Stage}, {"domain_object", d.DomainObject},
			} {
				if strings.TrimSpace(pair[1]) != "" {
					applicability = append(applicability, sanitizeExperienceText(pair[0]+":"+pair[1], 80))
				}
			}
		}
	}
	if view.ProfileRef != "" {
		applicability = append(applicability, sanitizeExperienceText("profile:"+view.ProfileRef, 80))
	}
	if len(applicability) == 0 {
		applicability = append(applicability, "task:verified")
	}

	verifierRef := view.VerifierRef
	verifierDigest := view.VerifierDigest
	verificationReason := ""
	if view.Verification != nil {
		if view.Verification.VerifierDigest != "" {
			verifierDigest = view.Verification.VerifierDigest
		}
		if view.Verification.Verdict != runmodel.VerdictVerified {
			return uiprotocol.ExperienceItemOut{}, problem(uiprotocol.CodeInvalidState, "任务独立验收结论不是通过，拒绝抽取为可用经验。", false)
		}
		verificationReason = "verified"
	}
	digestInput := strings.Join([]string{
		s.boardWorkspaceID(), view.ID, fmt.Sprint(view.Revision), verifierDigest, verificationReason,
	}, "\x00")
	verifiedDigest := sha256.Sum256([]byte(digestInput))
	verifiedHex := hex.EncodeToString(verifiedDigest[:])

	changedPaths := []string{}
	if view.CodingSOP != nil {
		for _, raw := range view.CodingSOP.ChangedPaths {
			if p := cleanExperienceRelPath(raw); p != "" && !slices.Contains(changedPaths, p) {
				changedPaths = append(changedPaths, p)
			}
		}
		slices.Sort(changedPaths)
	}

	summaryParts := []string{
		"目标：" + title,
		"适用套件/维度：" + strings.Join(applicability, ", "),
		"独立验收结论：通过（verdict=verified）",
	}
	if verifierRef != "" {
		summaryParts = append(summaryParts, "验收器："+sanitizeExperienceText(verifierRef, 60))
	}
	if len(changedPaths) > 0 {
		summaryParts = append(summaryParts, "变更文件："+strings.Join(changedPaths, ", "))
	}
	summaryParts = append(summaryParts, "边界：默认私有，未经显式授权不得跨目标或对外复用")

	idSum := sha256.Sum256([]byte(s.boardWorkspaceID() + "\x00" + view.ID + "\x00" + verifiedHex))
	item := uiprotocol.ExperienceItemOut{
		ID:                "exp-" + hex.EncodeToString(idSum[:12]),
		WorkspaceID:       s.boardWorkspaceID(),
		SourceTaskID:      view.ID,
		SourceGoalID:      sourceGoalID,
		Title:             title,
		Summary:           sanitizeExperienceText(strings.Join(summaryParts, "；"), 1500),
		Applicability:     applicability,
		Exclusions:        []string{"不携带原任务具体金额/密钥/原始日志", "仅在当前工作区及显式授权目标范围内复用"},
		Scope:             uiprotocol.ExperienceScopePrivate,
		Shared:            false,
		Status:            uiprotocol.ExperienceStatusCandidate,
		AuthorizedGoalIDs: []string{},
		VerifiedDigest:    verifiedHex,
	}
	normalizeExperienceItem(&item)
	return item, nil
}

func (s *Service) experienceAuthorize(ctx context.Context, args uiprotocol.ExperienceAuthorizeArgs) (uiprotocol.ExperienceAuthorizeOut, *uiprotocol.Problem) {
	var out uiprotocol.ExperienceAuthorizeOut
	if prob := s.guardExperienceWrite(args.CommandID, args.ExpectedBackendInstanceID, args.WorkspaceID, args.ExpectedWorkspaceID); prob != nil {
		return out, prob
	}
	id := strings.TrimSpace(args.ExperienceID)
	if id == "" {
		return out, problem(uiprotocol.CodeInvalidArgument, "experience_id 不能为空。", false)
	}
	goalID := strings.TrimSpace(args.GoalID)
	if goalID == "" {
		goalID = uiprotocol.ExperienceWorkspaceGoalID
	}
	if experienceGoalInOtherWorkspace(s.boardStateBaseDir(), s.boardWorkspaceID(), goalID) {
		return out, problem(uiprotocol.CodeAccessDenied, "目标不属于当前工作区，拒绝跨工作区授权经验。", false)
	}
	filePath, prob := s.experienceFilePath()
	if prob != nil {
		return out, prob
	}
	cmdID := strings.TrimSpace(args.CommandID)
	reqHash, err := hashInteractionCommand(uiprotocol.FuncExperienceAuthorize, struct {
		CommandID    string `json:"command_id"`
		ExperienceID string `json:"experience_id"`
		GoalID       string `json:"goal_id"`
	}{cmdID, id, goalID})
	if err != nil {
		return out, problem(uiprotocol.CodeInternal, "请求摘要计算失败。", false)
	}

	experienceMu.Lock()
	defer experienceMu.Unlock()
	state, err := readExperienceState(filePath)
	if err != nil {
		return out, problem(uiprotocol.CodeInternal, "读取经验存储失败。", false)
	}
	if rec, ok := state.Commands[cmdID]; ok {
		if rec.Func != uiprotocol.FuncExperienceAuthorize || rec.Hash != reqHash {
			return out, problem(uiprotocol.CodeConflict, "同一 command_id 已用于不同请求，未重新执行。", false)
		}
		res := rec.Item
		res.ActiveForGoal = experienceActiveForGoal(res, goalID)
		out.Experience = res
		out.Replayed = true
		return out, nil
	}

	idx := findExperienceItemIndex(state.Items, id)
	if idx < 0 || state.Items[idx].WorkspaceID != s.boardWorkspaceID() {
		return out, problem(uiprotocol.CodeNotFound, "未找到当前工作区的指定经验。", false)
	}
	item := state.Items[idx]
	if !slices.Contains(item.AuthorizedGoalIDs, goalID) {
		item.AuthorizedGoalIDs = append(item.AuthorizedGoalIDs, goalID)
	}
	item.Status = uiprotocol.ExperienceStatusAuthorized
	item.Scope = uiprotocol.ExperienceScopePrivate
	item.Shared = false
	item.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	normalizeExperienceItem(&item)
	state.Items[idx] = item

	stored := item
	stored.ActiveForGoal = false
	recordExperienceCommand(state, cmdID, experienceCommandReceipt{
		Func: uiprotocol.FuncExperienceAuthorize, Hash: reqHash, Item: stored,
	})
	if err := writeExperienceState(filePath, state); err != nil {
		return out, problem(uiprotocol.CodeInternal, "保存经验授权失败，未生效。", false)
	}
	item.ActiveForGoal = experienceActiveForGoal(item, goalID)
	out.Experience = item
	return out, nil
}

func (s *Service) experienceRevoke(ctx context.Context, args uiprotocol.ExperienceRevokeArgs) (uiprotocol.ExperienceRevokeOut, *uiprotocol.Problem) {
	var out uiprotocol.ExperienceRevokeOut
	if prob := s.guardExperienceWrite(args.CommandID, args.ExpectedBackendInstanceID, args.WorkspaceID, args.ExpectedWorkspaceID); prob != nil {
		return out, prob
	}
	id := strings.TrimSpace(args.ExperienceID)
	if id == "" {
		return out, problem(uiprotocol.CodeInvalidArgument, "experience_id 不能为空。", false)
	}
	goalID := strings.TrimSpace(args.GoalID)
	if goalID == "" {
		goalID = uiprotocol.ExperienceWorkspaceGoalID
	}
	if experienceGoalInOtherWorkspace(s.boardStateBaseDir(), s.boardWorkspaceID(), goalID) {
		return out, problem(uiprotocol.CodeAccessDenied, "目标不属于当前工作区，拒绝跨工作区撤权操作。", false)
	}
	filePath, prob := s.experienceFilePath()
	if prob != nil {
		return out, prob
	}
	cmdID := strings.TrimSpace(args.CommandID)
	reqHash, err := hashInteractionCommand(uiprotocol.FuncExperienceRevoke, struct {
		CommandID    string `json:"command_id"`
		ExperienceID string `json:"experience_id"`
		GoalID       string `json:"goal_id"`
	}{cmdID, id, goalID})
	if err != nil {
		return out, problem(uiprotocol.CodeInternal, "请求摘要计算失败。", false)
	}

	experienceMu.Lock()
	defer experienceMu.Unlock()
	state, err := readExperienceState(filePath)
	if err != nil {
		return out, problem(uiprotocol.CodeInternal, "读取经验存储失败。", false)
	}
	if rec, ok := state.Commands[cmdID]; ok {
		if rec.Func != uiprotocol.FuncExperienceRevoke || rec.Hash != reqHash {
			return out, problem(uiprotocol.CodeConflict, "同一 command_id 已用于不同请求，未重新执行。", false)
		}
		res := rec.Item
		res.ActiveForGoal = experienceActiveForGoal(res, goalID)
		out.Experience = res
		out.Replayed = true
		return out, nil
	}

	idx := findExperienceItemIndex(state.Items, id)
	if idx < 0 || state.Items[idx].WorkspaceID != s.boardWorkspaceID() {
		return out, problem(uiprotocol.CodeNotFound, "未找到当前工作区的指定经验。", false)
	}
	item := state.Items[idx]
	remaining := make([]string, 0, len(item.AuthorizedGoalIDs))
	for _, g := range item.AuthorizedGoalIDs {
		if g != goalID {
			remaining = append(remaining, g)
		}
	}
	item.AuthorizedGoalIDs = remaining
	if len(item.AuthorizedGoalIDs) == 0 {
		item.Status = uiprotocol.ExperienceStatusRevoked
	} else {
		item.Status = uiprotocol.ExperienceStatusAuthorized
	}
	item.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	normalizeExperienceItem(&item)
	state.Items[idx] = item

	stored := item
	stored.ActiveForGoal = false
	recordExperienceCommand(state, cmdID, experienceCommandReceipt{
		Func: uiprotocol.FuncExperienceRevoke, Hash: reqHash, Item: stored,
	})
	if err := writeExperienceState(filePath, state); err != nil {
		return out, problem(uiprotocol.CodeInternal, "保存经验撤权失败，未生效。", false)
	}
	item.ActiveForGoal = experienceActiveForGoal(item, goalID)
	out.Experience = item
	return out, nil
}

// authorizedExperienceContextForGoal 供 L3 上下文组装调用，只返回当前已授权且未撤权的私有经验摘要。
func (s *Service) authorizedExperienceContextForGoal(goalID string) []string {
	filePath, prob := s.experienceFilePath()
	if prob != nil {
		return nil
	}
	experienceMu.Lock()
	state, err := readExperienceState(filePath)
	experienceMu.Unlock()
	if err != nil {
		return nil
	}
	queryGoal := strings.TrimSpace(goalID)
	if queryGoal == "" {
		queryGoal = uiprotocol.ExperienceWorkspaceGoalID
	}
	currentWS := s.boardWorkspaceID()
	var out []string
	for _, item := range state.Items {
		if item.WorkspaceID != currentWS || item.Scope != uiprotocol.ExperienceScopePrivate || item.Shared {
			continue
		}
		if item.Status != uiprotocol.ExperienceStatusAuthorized || !experienceGrantedTo(item, queryGoal) {
			continue
		}
		line := sanitizeExperienceText(item.Summary, 1500)
		if line == "" {
			continue
		}
		out = append(out, fmt.Sprintf("[私有经验 %s] %s", item.ID, line))
	}
	return out
}
