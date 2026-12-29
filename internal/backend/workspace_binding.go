package backend

import (
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"teda/internal/goalbook"
	"teda/internal/uiprotocol"
)

// 受信配置解析出的工作空间模式取值。
const (
	WorkspaceModeExplicit           = "explicit"
	WorkspaceModeSingleProject      = "single_project"
	WorkspaceModeDefaultIsolated    = "default_isolated"
	WorkspaceModeLegacyMultiProject = "legacy_multi_project"
)

// LegacyWorkspaceProbe 描述旧多工程配置未显式指定工作空间时，一个已登记工程对应的旧看板只读探测项。
type LegacyWorkspaceProbe struct {
	WorkspaceID string
	ProjectRef  string
	Label       string
}

var (
	workspaceIDValidPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,95}$`)
	windowsDrivePrefix      = regexp.MustCompile(`^[A-Za-z]:[\\/]`)
)

const legacyGoalbookMaxBytes = 16 << 20

// workspaceIDForPath 按与 goalbook 兼容的真实路径哈希规则生成工作空间标识。
func workspaceIDForPath(root string) string {
	cleaned := cleanRealPath(root)
	if cleaned == "" {
		cleaned = filepath.Clean(root)
	}
	return shortHash("ws-", cleaned, 16)
}

func validWorkspaceID(id string) bool {
	id = strings.TrimSpace(id)
	if id == "" || strings.Contains(id, "..") {
		return false
	}
	return workspaceIDValidPattern.MatchString(id)
}

// sanitizeDisplayLabel 对展示标签脱敏：绝不暴露宿主机绝对/相对路径前缀、控制字符或疑似凭据标识。
func sanitizeDisplayLabel(raw, fallback string) string {
	clean := func(v string) string {
		v = strings.TrimSpace(safeText(v))
		if v == "" {
			return ""
		}
		if strings.HasPrefix(v, "/") || strings.HasPrefix(v, "\\") || strings.HasPrefix(v, "~/") ||
			windowsDrivePrefix.MatchString(v) || strings.ContainsAny(v, `/\`) {
			norm := strings.ReplaceAll(v, `\`, "/")
			norm = strings.TrimRight(norm, "/")
			base := filepath.Base(norm)
			if base == "" || base == "." || base == "/" || base == ".." {
				return ""
			}
			v = strings.TrimSpace(safeText(base))
		}
		if v == "" || v == "." || v == ".." || sensitiveID(v) {
			return ""
		}
		return v
	}
	if out := clean(raw); out != "" {
		return out
	}
	if out := clean(fallback); out != "" {
		return out
	}
	return "workspace"
}

// disambiguateTaskWorkspaceLabels 为已登记工程生成脱敏且稳定的展示名；
// 同名工程按 ref 区分，结果与配置数组顺序无关，且绝不含宿主路径。
func disambiguateTaskWorkspaceLabels(workspaces []TaskWorkspace) map[string]string {
	baseLabels := make(map[string]string, len(workspaces))
	counts := make(map[string]int, len(workspaces))
	for _, w := range workspaces {
		lbl := sanitizeDisplayLabel(w.Label, w.Ref)
		baseLabels[w.Ref] = lbl
		counts[lbl]++
	}
	out := make(map[string]string, len(workspaces))
	for _, w := range workspaces {
		lbl := baseLabels[w.Ref]
		if counts[lbl] > 1 && w.Ref != "" && lbl != w.Ref {
			lbl = lbl + " (" + w.Ref + ")"
		}
		out[w.Ref] = lbl
	}
	return out
}

// readLegacyGoalbookSummary 以严格只读方式探测旧看板文件摘要，不创建目录或锁文件，不跟随符号链接，不修改磁盘。
func readLegacyGoalbookSummary(stateBaseDir, workspaceID string) (found bool, topicCount, goalCount int, updatedAt string, unreadable bool) {
	if !validWorkspaceID(workspaceID) || strings.TrimSpace(stateBaseDir) == "" {
		return false, 0, 0, "", false
	}
	wsDir := filepath.Join(stateBaseDir, workspaceID)
	dirInfo, err := os.Lstat(wsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return false, 0, 0, "", false
		}
		return true, 0, 0, "", true
	}
	if dirInfo.Mode()&os.ModeSymlink != 0 || !dirInfo.IsDir() {
		return true, 0, 0, "", true
	}
	statePath := filepath.Join(wsDir, "goalbook.json")
	info, err := os.Lstat(statePath)
	if err != nil {
		if os.IsNotExist(err) {
			return false, 0, 0, "", false
		}
		return true, 0, 0, "", true
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Size() > legacyGoalbookMaxBytes {
		return true, 0, 0, "", true
	}
	f, err := os.Open(statePath)
	if err != nil {
		return true, 0, 0, "", true
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, legacyGoalbookMaxBytes+1))
	if err != nil || len(raw) > legacyGoalbookMaxBytes {
		return true, 0, 0, "", true
	}
	// 与 goalbook.Store 加载共用同一解码契约：未知版本、缺必需字段、损坏或非法条目一律不可读，
	// 绝不按宽松口径显示虚假计数。
	summary, err := goalbook.DecodeStateSummary(raw)
	if err != nil {
		return true, 0, 0, "", true
	}
	return true, summary.TopicCount, summary.GoalCount, stamp(summary.UpdatedAt), false
}

// WorkspaceID 返回后台固定的工作空间隔离标识（与看板/受管目录摘要规则一致）。
func (s *Service) WorkspaceID() string {
	return s.boardWorkspaceID()
}

// workspaceIdentity 返回后台固定的工作空间身份、脱敏标签与旧多工程待核对项（严格只读）。
func (s *Service) workspaceIdentity() uiprotocol.WorkspaceIdentityOut {
	projectCount := 0
	configRev := ""
	if s.tasks != nil {
		projectCount = len(s.tasks.cfg.Workspaces)
		configRev = s.tasks.configRevision
	}
	out := uiprotocol.WorkspaceIdentityOut{
		WorkspaceID:    s.boardWorkspaceID(),
		Label:          sanitizeDisplayLabel(s.label, "workspace"),
		Status:         uiprotocol.WorkspaceStatusExplicit,
		ConfigRevision: configRev,
		ProjectCount:   projectCount,
	}

	if s.cfg.WorkspaceMode == WorkspaceModeLegacyMultiProject || len(s.cfg.LegacyWorkspaceProbes) > 0 {
		probes := slices.Clone(s.cfg.LegacyWorkspaceProbes)
		sort.Slice(probes, func(i, j int) bool {
			if probes[i].WorkspaceID != probes[j].WorkspaceID {
				return probes[i].WorkspaceID < probes[j].WorkspaceID
			}
			return probes[i].ProjectRef < probes[j].ProjectRef
		})
		stateDir := s.boardStateBaseDir()
		seenWS := make(map[string]bool, len(probes))
		var candidates []uiprotocol.LegacyWorkspaceRecord
		for _, p := range probes {
			if p.WorkspaceID == "" || seenWS[p.WorkspaceID] {
				continue
			}
			seenWS[p.WorkspaceID] = true
			found, topics, goals, updatedAt, unreadable := readLegacyGoalbookSummary(stateDir, p.WorkspaceID)
			if !found {
				continue
			}
			lbl := sanitizeDisplayLabel(p.Label, p.ProjectRef)
			if s.tasks != nil && p.ProjectRef != "" {
				if d, ok := s.tasks.workspaceLabels[p.ProjectRef]; ok && d != "" {
					lbl = d
				}
			}
			candidates = append(candidates, uiprotocol.LegacyWorkspaceRecord{
				WorkspaceID: p.WorkspaceID,
				ProjectRef:  p.ProjectRef,
				Label:       lbl,
				TopicCount:  topics,
				GoalCount:   goals,
				UpdatedAt:   updatedAt,
				Unreadable:  unreadable,
				ReadOnly:    true,
			})
		}
		if len(candidates) > 0 {
			out.Status = uiprotocol.WorkspaceStatusAmbiguousLegacy
			out.ReadOnly = true
			out.Reason = "旧多工程配置未显式指定工作空间，检测到待核对的旧看板记录，已保持只读（未自动迁移、合并或覆盖）。请在配置中显式指定 workspace.id 选择目标空间，或恢复原配置查看旧记录。"
			out.LegacyCandidates = candidates
			return out
		}
		out.Status = uiprotocol.WorkspaceStatusDefaultIsolated
		return out
	}

	switch s.cfg.WorkspaceMode {
	case WorkspaceModeSingleProject:
		out.Status = uiprotocol.WorkspaceStatusSingleProject
	case WorkspaceModeDefaultIsolated:
		out.Status = uiprotocol.WorkspaceStatusDefaultIsolated
	default:
		out.Status = uiprotocol.WorkspaceStatusExplicit
	}
	if projectCount == 0 && s.cfg.Tasks != nil {
		out.Reason = "当前未登记编码工程，仍可使用看板创建和推进客服等非编码目标。"
	}
	return out
}

func (s *Service) guardBoardWritable() *uiprotocol.Problem {
	id := s.workspaceIdentity()
	if id.ReadOnly {
		return problem(uiprotocol.CodeInvalidState, id.Reason, false)
	}
	return nil
}
