package l2config

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const (
	executionPrefDirName  = "teda"
	executionPrefFileName = "execution.json"
	maxExecutionPrefBytes = 16 << 10
)

type mcodeExecutionPreference struct {
	provider string
	model    string
}

// readMcodeExecutionPreference 只读检查 os.UserConfigDir()/teda/execution.json。
// 缺目录或缺文件返回 (nil, nil)，沿用原有宿主默认模型逻辑；文件存在时必须是当前用户私有的普通文件
// 且严格符合 {"mcode":{"provider":"...","model":"..."}} 结构，任何读取失败、符号链接、权限过宽
// 或结构错误均返回类别错误，不外显原始错误，也不回退其它渠道。
func readMcodeExecutionPreference() (*mcodeExecutionPreference, error) {
	cfgDir, err := os.UserConfigDir()
	if err != nil || strings.TrimSpace(cfgDir) == "" {
		if xdg := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")); xdg != "" && !filepath.IsAbs(xdg) {
			return nil, sourceErr("execution_preference_unreadable")
		}
		return nil, nil
	}
	if !filepath.IsAbs(cfgDir) {
		return nil, sourceErr("execution_preference_unreadable")
	}
	tedaDir := filepath.Join(cfgDir, executionPrefDirName)
	dirInfo, err := os.Lstat(tedaDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, sourceErr("execution_preference_unreadable")
	}
	if dirInfo.Mode()&os.ModeSymlink != 0 || !dirInfo.IsDir() {
		return nil, sourceErr("execution_preference_unreadable")
	}

	prefPath := filepath.Join(tedaDir, executionPrefFileName)
	info, err := os.Lstat(prefPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, sourceErr("execution_preference_unreadable")
	}
	if !isOwnedByCurrentUser(dirInfo) || dirInfo.Mode().Perm()&0o002 != 0 {
		return nil, sourceErr("execution_preference_unreadable")
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 || !isOwnedByCurrentUser(info) || info.Size() > maxExecutionPrefBytes {
		return nil, sourceErr("execution_preference_unreadable")
	}

	f, err := openExecutionPreferenceFile(prefPath)
	if err != nil {
		return nil, sourceErr("execution_preference_unreadable")
	}
	defer f.Close()

	openedInfo, err := f.Stat()
	if err != nil || !os.SameFile(info, openedInfo) || !openedInfo.Mode().IsRegular() ||
		openedInfo.Mode().Perm()&0o077 != 0 || !isOwnedByCurrentUser(openedInfo) || openedInfo.Size() > maxExecutionPrefBytes {
		return nil, sourceErr("execution_preference_unreadable")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxExecutionPrefBytes+1))
	if err != nil || int64(len(data)) > maxExecutionPrefBytes {
		return nil, sourceErr("execution_preference_unreadable")
	}
	return parseExecutionPreferenceJSON(data)
}

func parseExecutionPreferenceJSON(data []byte) (*mcodeExecutionPreference, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	tok, err := dec.Token()
	if err != nil {
		return nil, sourceErr("execution_preference_malformed")
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil, sourceErr("execution_preference_malformed")
	}
	var pref *mcodeExecutionPreference
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, sourceErr("execution_preference_malformed")
		}
		key, ok := keyTok.(string)
		if !ok || key != AgentMcode || pref != nil {
			return nil, sourceErr("execution_preference_malformed")
		}
		p, err := decodeMcodeExecutionPreference(dec)
		if err != nil {
			return nil, err
		}
		pref = p
	}
	endTok, err := dec.Token()
	if err != nil {
		return nil, sourceErr("execution_preference_malformed")
	}
	if d, ok := endTok.(json.Delim); !ok || d != '}' {
		return nil, sourceErr("execution_preference_malformed")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, sourceErr("execution_preference_malformed")
	}
	if pref == nil {
		return nil, sourceErr("execution_preference_malformed")
	}
	return pref, nil
}

func decodeMcodeExecutionPreference(dec *json.Decoder) (*mcodeExecutionPreference, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, sourceErr("execution_preference_malformed")
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil, sourceErr("execution_preference_malformed")
	}
	var (
		provider    string
		model       string
		hasProvider bool
		hasModel    bool
	)
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, sourceErr("execution_preference_malformed")
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil, sourceErr("execution_preference_malformed")
		}
		valTok, err := dec.Token()
		if err != nil {
			return nil, sourceErr("execution_preference_malformed")
		}
		val, ok := valTok.(string)
		if !ok {
			return nil, sourceErr("execution_preference_malformed")
		}
		switch key {
		case "provider":
			if hasProvider {
				return nil, sourceErr("execution_preference_malformed")
			}
			provider = val
			hasProvider = true
		case "model":
			if hasModel {
				return nil, sourceErr("execution_preference_malformed")
			}
			model = val
			hasModel = true
		default:
			return nil, sourceErr("execution_preference_malformed")
		}
	}
	endTok, err := dec.Token()
	if err != nil {
		return nil, sourceErr("execution_preference_malformed")
	}
	if d, ok := endTok.(json.Delim); !ok || d != '}' {
		return nil, sourceErr("execution_preference_malformed")
	}
	if !hasProvider || !hasModel ||
		!refPattern.MatchString(provider) ||
		model == "" || strings.TrimSpace(model) != model || hasControlChars(model) {
		return nil, sourceErr("execution_preference_malformed")
	}
	return &mcodeExecutionPreference{provider: provider, model: model}, nil
}
