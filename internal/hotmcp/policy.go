package hotmcp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"teda/internal/bspimport"
	"teda/internal/privatepath"
	"teda/internal/session"
	"teda/internal/uiprotocol"
)

// Rule 是宿主为一个工作区中一个职业预先核定的单个工具上限。目标为 * 时
// 调用方还必须从明确的当前目标取得单独许可。授权文件和配置都不由浏览器写入。
type Rule struct {
	WorkspaceID      string          `json:"workspace_id"`
	GoalID           string          `json:"goal_id"`
	SuiteID          string          `json:"suite_id"`
	Profession       string          `json:"profession"`
	SourceFile       string          `json:"source_file"`
	SourceSHA256     string          `json:"source_sha256"`
	ExecutableSHA256 string          `json:"executable_sha256,omitempty"`
	Options          []string        `json:"options,omitempty"`
	Server           string          `json:"server"`
	Implementation   string          `json:"implementation"`
	Version          string          `json:"version"`
	Tool             string          `json:"tool"`
	Description      string          `json:"description"`
	Input            json.RawMessage `json:"input_schema"`
	ReadOnly         bool            `json:"read_only"`
	ExpiresAt        time.Time       `json:"expires_at"`
}

type permit struct {
	tool                                                 Tool
	options                                              []string
	implementation, version, exeHash, address, transport string
}

var namePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)
var unsafeName = regexp.MustCompile(`(?i)(^|[_-])(exec|shell|command|write|delete|remove|update|send|post|upload|install|eval|admin|auth|secret|token|password|credential|key|path|script|url)([_-]|$)`)
var sensitive = regexp.MustCompile(`(?i)(://|(?:^|\s)(?:/|[a-z]:\\)|[a-z0-9_+/-]{36,}|\b(?:gh[pousr]_|xox[baprs]-|sk-|AIza|AKIA)[a-z0-9_-]{8,}|(?:密钥|口令|凭据|密码|token|secret|key|password|auth)\s*[:=：])`)

func safeText(s string, limit int) bool {
	return strings.TrimSpace(s) != "" && len(s) <= limit && utf8.ValidString(s) && !strings.ContainsFunc(s, func(c rune) bool { return !unicode.IsPrint(c) && c != '\n' }) && !sensitive.MatchString(s) && session.Redact(s) == s
}

func outside(workspace, path string) bool {
	if !filepath.IsAbs(workspace) || !filepath.IsAbs(path) {
		return false
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil || real != path {
		return false
	}
	root, err := filepath.EvalSymlinks(workspace)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(root, path)
	return err == nil && (rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)))
}

// 每轮重新打开文件。更换工作区、内容、有效期或规则都不会沿用上一轮的快照。
func policy(workspace string) ([]Rule, string) {
	path := os.Getenv("TEDA_MCP_POLICY")
	if path == "" || !outside(workspace, path) {
		return nil, ""
	}
	dir := filepath.Dir(path)
	d, err := os.Lstat(dir)
	if err != nil || !d.IsDir() || !privatepath.Owned(dir, d) {
		return nil, ""
	}
	st, err := os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() || !privatepath.Owned(path, st) || st.Size() > 128<<10 {
		return nil, ""
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, ""
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !os.SameFile(st, info) || !privatepath.Owned(path, info) {
		return nil, ""
	}
	data, err := io.ReadAll(io.LimitReader(f, (128<<10)+1))
	var rules []Rule
	if err != nil || len(data) > 128<<10 || uiprotocol.DecodeStrict(data, &rules) != nil || len(rules) > 128 {
		return nil, ""
	}
	return rules, hash(data)
}

func hash(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func resolve(ctx context.Context, workspace string, s Scope) []permit {
	if ctx.Err() != nil || s.WorkspaceID == "" || s.GoalID == "" || s.GoalID == "*" || s.SuiteID == "" || s.Profession == "" || s.Name == "" || s.SourceID == "" || s.SHA256 == "" {
		return nil
	}
	rules, digest := policy(workspace)
	var result []permit
	var addr, transport string
	var options []string
	names := map[string]bool{}
	for _, r := range rules {
		if r.WorkspaceID != s.WorkspaceID || r.GoalID != s.GoalID && r.GoalID != "*" || r.SuiteID != s.SuiteID || r.Profession != s.Profession || r.Server != s.Name || r.SourceSHA256 != s.SHA256 ||
			!filepath.IsAbs(r.SourceFile) || bspimport.MCPSourceID(r.SourceFile, s.Name) != s.SourceID {
			continue
		}
		if !r.ReadOnly || !r.ExpiresAt.After(time.Now()) || r.Implementation == "" || r.Version == "" || !namePattern.MatchString(r.Tool) || unsafeName.MatchString(r.Tool) || !safeText(r.Tool, 64) || !safeText(r.Description, 512) || !schemaOK(r.Input) {
			continue
		}
		if names[r.Tool] {
			return nil
		}
		names[r.Tool] = true
		if addr == "" {
			transport, addr, options = bspimport.LocalEndpoint(ctx, workspace, s.SourceID, s.SHA256, s.Name)
			if addr == "" {
				return nil
			}
		}
		if !slices.Equal(options, r.Options) {
			continue
		}
		var stamp int64
		switch transport {
		case "stdio":
			// 无关轮次仅看元数据。每次实际启动前验证所执行的全部字节。
			st, err := os.Lstat(addr)
			digestBytes, hexErr := hex.DecodeString(r.ExecutableSHA256)
			if err != nil || !outside(workspace, addr) || !programOK(addr, st) || hexErr != nil || len(digestBytes) != sha256.Size {
				continue
			}
			stamp = st.ModTime().UnixNano()
		case "http":
			u, err := url.Parse(addr)
			if err != nil || u.Scheme != "http" || u.User != nil || u.Port() == "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawPath != "" ||
				(u.Hostname() != "127.0.0.1" && u.Hostname() != "::1") || r.ExecutableSHA256 != "" {
				continue
			}
		default:
			continue
		}
		pin, _ := json.Marshal([]any{s, digest, r.Tool, stamp})
		t := Tool{Name: r.Tool, Description: r.Description, Pin: hash(pin), InputSchema: bytes.Clone(r.Input), ExactGoal: r.GoalID == s.GoalID}
		result = append(result, permit{t, options, r.Implementation, r.Version, r.ExecutableSHA256, addr, transport})
	}
	return result
}
