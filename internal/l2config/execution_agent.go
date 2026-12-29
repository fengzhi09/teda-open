package l2config

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	// executionAgentDirName / executionAgentFileName 是用户私有执行器选择落盘位置，
	// 与 execution.json（mcode 执行模型偏好）分离，互不覆盖。
	executionAgentDirName  = "teda"
	executionAgentFileName = "execution_agent.json"
	maxExecutionAgentBytes = 64 << 10

	// ExecutionAgentSourceUser 表示用户在会话中明确选择并要求按工程记住。
	ExecutionAgentSourceUser = "user"
	// ExecutionAgentSourceConfirmed 表示用户确认了展示该执行器的方案后按工程记住。
	ExecutionAgentSourceConfirmed = "confirmed_plan"
)

// ExecutionAgentChoice 是按工程记住的 L2 执行器明确选择。
// 只包含非秘密身份元数据（执行器名称、来源与工程显示名），绝不包含令牌、授权或模型配置原文。
type ExecutionAgentChoice struct {
	Agent     string
	Source    string
	Project   string
	UpdatedAt time.Time
}

type executionAgentFile struct {
	Version  int                            `json:"version"`
	Projects map[string]executionAgentEntry `json:"projects"`
}

type executionAgentEntry struct {
	Agent     string    `json:"agent"`
	Source    string    `json:"source"`
	Project   string    `json:"project,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}

// IsSupportedExecutionAgent 判断执行器名称是否为 L2 支持的精确值（mcode/codex/pi，不支持 claude）。
// l3-model、claude 及任何别名、大小写变体都不被接受。
func IsSupportedExecutionAgent(agent string) bool {
	switch strings.TrimSpace(agent) {
	case AgentMcode, AgentCodex, AgentPi:
		return true
	default:
		return false
	}
}

// executionProjectKey 以可信工程根目录的规范绝对路径生成稳定键；路径本身不落盘。
func executionProjectKey(projectRoot string) (string, string, error) {
	raw := strings.TrimSpace(projectRoot)
	if raw == "" {
		return "", "", sourceErr("execution_agent_project_invalid")
	}
	abs, err := filepath.Abs(raw)
	if err != nil || !filepath.IsAbs(abs) {
		return "", "", sourceErr("execution_agent_project_invalid")
	}
	if resolved, rerr := filepath.EvalSymlinks(abs); rerr == nil {
		abs = resolved
	}
	abs = filepath.Clean(abs)
	sum := sha256.Sum256([]byte(abs))
	project := sanitizeCandidateLabel(filepath.Base(abs), "")
	if project == "" {
		project = "当前工程"
	}
	return hex.EncodeToString(sum[:]), project, nil
}

// LoadExecutionAgentChoice 只读加载当前工程记住的 L2 执行器明确选择。
// 缺目录/缺文件返回 (zero, false, nil)；文件不安全、损坏或内容非法时返回类别错误，不回退其它工程。
func LoadExecutionAgentChoice(projectRoot string) (ExecutionAgentChoice, bool, error) {
	key, project, err := executionProjectKey(projectRoot)
	if err != nil {
		return ExecutionAgentChoice{}, false, err
	}
	path, err := executionAgentPreferencePath(false)
	if err != nil {
		return ExecutionAgentChoice{}, false, err
	}
	if path == "" {
		return ExecutionAgentChoice{}, false, nil
	}
	doc, err := readExecutionAgentFile(path)
	if err != nil {
		return ExecutionAgentChoice{}, false, err
	}
	entry, ok := doc.Projects[key]
	if !ok {
		return ExecutionAgentChoice{}, false, nil
	}
	if !IsSupportedExecutionAgent(entry.Agent) || !validExecutionAgentSource(entry.Source) {
		return ExecutionAgentChoice{}, false, sourceErr("execution_agent_unreadable")
	}
	displayProject := strings.TrimSpace(entry.Project)
	if displayProject == "" || hasControlChars(displayProject) || len(displayProject) > maxCandidateLabelRunes {
		displayProject = project
	}
	return ExecutionAgentChoice{
		Agent:     strings.TrimSpace(entry.Agent),
		Source:    strings.TrimSpace(entry.Source),
		Project:   displayProject,
		UpdatedAt: entry.UpdatedAt,
	}, true, nil
}

// SaveExecutionAgentChoice 在用户明确选择后，把当前工程的 L2 执行器选择原子写入
// os.UserConfigDir()/teda/execution_agent.json（0600）。不修改 mcode/codex 配置，也不保存任何授权或令牌。
func SaveExecutionAgentChoice(projectRoot, agent, source string) (ExecutionAgentChoice, error) {
	trimmedAgent := strings.TrimSpace(agent)
	if !IsSupportedExecutionAgent(trimmedAgent) {
		return ExecutionAgentChoice{}, sourceErr("execution_agent_invalid")
	}
	if !validExecutionAgentSource(strings.TrimSpace(source)) {
		return ExecutionAgentChoice{}, sourceErr("execution_agent_invalid")
	}
	key, project, err := executionProjectKey(projectRoot)
	if err != nil {
		return ExecutionAgentChoice{}, err
	}
	path, err := executionAgentPreferencePath(true)
	if err != nil {
		return ExecutionAgentChoice{}, err
	}
	if path == "" {
		return ExecutionAgentChoice{}, sourceErr("execution_agent_path_unsafe")
	}
	doc, err := readExecutionAgentFile(path)
	if err != nil {
		return ExecutionAgentChoice{}, err
	}
	if doc.Version == 0 {
		doc.Version = 1
	}
	if doc.Projects == nil {
		doc.Projects = make(map[string]executionAgentEntry)
	}
	now := time.Now().UTC()
	doc.Projects[key] = executionAgentEntry{
		Agent:     trimmedAgent,
		Source:    strings.TrimSpace(source),
		Project:   project,
		UpdatedAt: now,
	}
	payload, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return ExecutionAgentChoice{}, sourceErr("execution_agent_write_failed")
	}
	payload = append(payload, '\n')
	if err := writeExecutionAgentFile(path, payload); err != nil {
		return ExecutionAgentChoice{}, err
	}
	return ExecutionAgentChoice{
		Agent:     trimmedAgent,
		Source:    strings.TrimSpace(source),
		Project:   project,
		UpdatedAt: now,
	}, nil
}

// ClearExecutionAgentChoice 删除当前工程记住的 L2 执行器选择，使后续重启恢复自动推荐。
// 不影响其他工程，也不触碰 mcode/codex 配置。
func ClearExecutionAgentChoice(projectRoot string) error {
	key, _, err := executionProjectKey(projectRoot)
	if err != nil {
		return err
	}
	path, err := executionAgentPreferencePath(true)
	if err != nil {
		return err
	}
	if path == "" {
		return nil
	}
	doc, err := readExecutionAgentFile(path)
	if err != nil {
		return err
	}
	if _, ok := doc.Projects[key]; !ok {
		return nil
	}
	delete(doc.Projects, key)
	payload, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return sourceErr("execution_agent_write_failed")
	}
	payload = append(payload, '\n')
	return writeExecutionAgentFile(path, payload)
}

func validExecutionAgentSource(source string) bool {
	switch source {
	case ExecutionAgentSourceUser, ExecutionAgentSourceConfirmed:
		return true
	default:
		return false
	}
}

// executionAgentPreferencePath 校验 XDG 配置目录安全并返回 execution_agent.json 路径。
// create=false 时只读：目录或文件不存在返回空路径，绝不创建任何目录或文件。
func executionAgentPreferencePath(create bool) (string, error) {
	if xdg := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")); xdg != "" && !filepath.IsAbs(xdg) {
		return "", sourceErr("execution_agent_path_unsafe")
	}
	cfgDir, err := os.UserConfigDir()
	if err != nil || strings.TrimSpace(cfgDir) == "" || !filepath.IsAbs(cfgDir) {
		return "", sourceErr("execution_agent_path_unsafe")
	}
	cfgDir = filepath.Clean(cfgDir)
	tedaDir := filepath.Join(cfgDir, executionAgentDirName)
	if create {
		if err := ensureSafePrivateDir(cfgDir, false); err != nil {
			return "", err
		}
		if err := ensureSafePrivateDir(tedaDir, true); err != nil {
			return "", err
		}
		return filepath.Join(tedaDir, executionAgentFileName), nil
	}
	for _, dir := range []string{cfgDir, tedaDir} {
		info, err := os.Lstat(dir)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return "", nil
			}
			return "", sourceErr("execution_agent_path_unsafe")
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() ||
			!isOwnedByCurrentUser(info) || info.Mode().Perm()&0o002 != 0 {
			return "", sourceErr("execution_agent_path_unsafe")
		}
	}
	return filepath.Join(tedaDir, executionAgentFileName), nil
}

func readExecutionAgentFile(path string) (executionAgentFile, error) {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return executionAgentFile{Version: 1, Projects: map[string]executionAgentEntry{}}, nil
		}
		return executionAgentFile{}, sourceErr("execution_agent_unreadable")
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 ||
		info.Mode().Perm()&0o077 != 0 || !isOwnedByCurrentUser(info) || info.Size() > maxExecutionAgentBytes {
		return executionAgentFile{}, sourceErr("execution_agent_unreadable")
	}
	f, err := openExecutionPreferenceFile(path)
	if err != nil {
		return executionAgentFile{}, sourceErr("execution_agent_unreadable")
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) || !opened.Mode().IsRegular() ||
		opened.Mode().Perm()&0o077 != 0 || !isOwnedByCurrentUser(opened) || opened.Size() > maxExecutionAgentBytes {
		return executionAgentFile{}, sourceErr("execution_agent_unreadable")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxExecutionAgentBytes+1))
	if err != nil || len(data) > maxExecutionAgentBytes {
		return executionAgentFile{}, sourceErr("execution_agent_unreadable")
	}
	var doc executionAgentFile
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil {
		return executionAgentFile{}, sourceErr("execution_agent_unreadable")
	}
	if doc.Version != 1 || doc.Projects == nil {
		return executionAgentFile{}, sourceErr("execution_agent_unreadable")
	}
	for key, entry := range doc.Projects {
		if strings.TrimSpace(key) == "" || len(key) > 128 || hasControlChars(key) {
			return executionAgentFile{}, sourceErr("execution_agent_unreadable")
		}
		if !IsSupportedExecutionAgent(entry.Agent) || !validExecutionAgentSource(entry.Source) {
			return executionAgentFile{}, sourceErr("execution_agent_unreadable")
		}
	}
	return doc, nil
}

func writeExecutionAgentFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".execution_agent.json.tmp.*")
	if err != nil {
		return sourceErr("execution_agent_write_failed")
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return sourceErr("execution_agent_write_failed")
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return sourceErr("execution_agent_write_failed")
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return sourceErr("execution_agent_write_failed")
	}
	if err := tmp.Close(); err != nil {
		return sourceErr("execution_agent_write_failed")
	}
	if info, err := os.Lstat(path); err == nil {
		if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
			return sourceErr("execution_agent_path_unsafe")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return sourceErr("execution_agent_path_unsafe")
	}
	if err := os.Rename(tmpName, path); err != nil {
		return sourceErr("execution_agent_write_failed")
	}
	cleanup = false
	return nil
}
