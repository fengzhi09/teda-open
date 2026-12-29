package bspimport

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/pelletier/go-toml/v2"
	"go.yaml.in/yaml/v3"
	"teda/internal/session"
)

func digest(s string) string {
	d := sha256.Sum256([]byte(s))
	return hex.EncodeToString(d[:])
}

var (
	envKey  = regexp.MustCompile(`^[A-Z_][A-Z0-9_]{0,31}$`)
	private = regexp.MustCompile(`(?i)(://|[\x00-\x1f]|(?:^|\s)(?:/|[a-z]:\\)|[a-z0-9]{36,}|\b(?:gh[pousr]_|xox[baprs]-|sk-|AIza|AKIA)[a-z0-9_-]{8,}|(?:密钥|口令|凭据|密码|token|secret|key|password|auth)\s*[:=：])`)
)

func safeLabel(s string) bool {
	return strings.TrimSpace(s) == s && s != "" && utf8.RuneCountInString(s) <= 50 &&
		!strings.ContainsAny(s, "/\\:@<>") && !strings.ContainsFunc(s, func(r rune) bool { return !unicode.IsPrint(r) }) &&
		!private.MatchString(s) && session.Redact(s) == s
}

// frontmatter 与 MCP 均按白名单投影。描述只作建议，不保留命令、路径、网址和凭据。
func value(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if s, ok := m[k].(string); ok {
			return strings.TrimSpace(s)
		}
	}
	return ""
}
func (i *Item) metadata(m map[string]any) {
	s := strings.Join(strings.Fields(value(m, "description")), " ")
	if !private.MatchString(s) && session.Redact(s) == s {
		runes := []rune(s)
		i.Description = string(runes[:min(90, len(runes))])
	}
	if sub, ok := m["metadata"].(map[string]any); ok {
		i.metadataHints(sub)
	}
	i.metadataHints(m)
}
func (i *Item) metadataHints(m map[string]any) {
	if s := value(m, "profession", "role", "profession_id"); s != "" {
		i.roleHint = s
	}
	if s := value(m, "suite_id", "bsp", "suite"); s != "" {
		i.suiteHint = s
	}
}

// 不允许别名将环境变量、参数等值带回可显示的元数据字段。
func parseMap(text, ext string) (map[string]any, bool) {
	var m map[string]any
	if ext == ".toml" {
		if toml.Unmarshal([]byte(text), &m) != nil {
			return nil, false
		}
	} else {
		if ext == ".json" && !json.Valid([]byte(text)) {
			return nil, false
		}
		dec := yaml.NewDecoder(strings.NewReader(text))
		var doc, tail yaml.Node
		if dec.Decode(&doc) != nil || dec.Decode(&tail) != io.EOF || !plainNode(&doc, 0) || doc.Decode(&m) != nil {
			return nil, false
		}
	}
	return m, m != nil
}
func plainNode(n *yaml.Node, depth int) bool {
	if depth > 32 || n.Alias != nil || n.Anchor != "" || n.Tag == "!!merge" {
		return false
	}
	for _, child := range n.Content {
		if !plainNode(child, depth+1) {
			return false
		}
	}
	return true
}

func skill(file File) (Item, bool) {
	i := Item{Kind: "skill", Status: "ready", SHA256: digest(file.Text)}
	text := strings.TrimSpace(strings.TrimPrefix(strings.ReplaceAll(file.Text, "\r\n", "\n"), "\uFEFF"))
	if text == "" {
		return Item{}, false
	}
	if rest, found := strings.CutPrefix(text, "---\n"); found {
		front, body, end := strings.Cut(rest+"\n", "\n---\n")
		m, ok := parseMap(front, ".yaml")
		if !ok || !end {
			return Item{}, false
		}
		i.Name = value(m, "name", "title")
		i.metadata(m)
		text = strings.TrimSpace(body)
	}
	if i.Name == "" {
		first, _, _ := strings.Cut(text, "\n")
		i.Name = strings.TrimSuffix(file.Name, filepath.Ext(file.Name))
		if title, ok := strings.CutPrefix(first, "# "); ok && safeLabel(strings.TrimSpace(title)) {
			i.Name = strings.TrimSpace(title)
		}
	}
	if utf8.RuneCountInString(i.Name) > 50 {
		i.Status, i.Name, i.Reason = "disabled", "技能名称过长", "请将来源中的名称缩短至 50 字以内。"
		return i, true
	}
	if !safeLabel(i.Name) {
		return Item{}, false
	}
	switch {
	case len(file.Text) > 32<<10:
		i.Status, i.Reason = "disabled", "技能正文超过 32 KiB，请缩减后导入。"
	case text == "":
		i.Status, i.Reason = "disabled", "缺少技能正文。"
	case session.Redact(file.Text) != file.Text:
		i.Status, i.Reason = "disabled", "内容可能包含凭据，请移除后再试。"
	default:
		i.Text = file.Text
	}
	return i, true
}

func servers(file File, ext string) (map[string]any, bool) {
	m, ok := parseMap(file.Text, ext)
	if !ok {
		return nil, false
	}
	var result map[string]any
	for _, key := range []string{"mcpServers", "mcp_servers", "servers"} {
		if obj, found := m[key]; found {
			group, ok := obj.(map[string]any)
			if !ok || result != nil {
				return nil, false
			}
			result = group
		}
	}
	return result, len(result) > 0
}

// 摘要逐服务生成，修改同文件的另一项不会覆盖已确认的无关服务。
func server(name string, raw any) (Item, bool) {
	m, ok := raw.(map[string]any)
	if !ok || !safeLabel(name) {
		return Item{}, false
	}
	data, err := json.Marshal(m)
	if err != nil {
		return Item{}, false
	}
	i := Item{Kind: "mcp", Status: "ready", Name: name, SHA256: digest(name + "\x00" + string(data))}
	command, address := value(m, "command"), value(m, "url", "serverUrl", "server_url", "httpUrl")
	typ := strings.ToLower(value(m, "type", "transport"))
	switch {
	case command != "" && address == "" && (typ == "" || typ == "stdio"):
		i.Transport = "stdio"
	case address != "" && command == "" && typ == "sse":
		i.Transport = "sse"
	case address != "" && command == "" && (typ == "" || typ == "http" || typ == "streamable-http" || typ == "streamable_http" || typ == "streamablehttp"):
		i.Transport = "http"
	default:
		i.Status, i.Reason = "disabled", "连接方式缺失、冲突或暂不支持。"
	}
	if disabled, ok := m["disabled"]; ok && disabled != false {
		i.Status, i.Reason = "disabled", "原配置已停用或开关无效。"
	}
	if enabled, ok := m["enabled"]; ok && enabled != true {
		i.Status, i.Reason = "disabled", "原配置已停用或开关无效。"
	}
	if env, ok := m["env"].(map[string]any); ok {
		for k := range env {
			if envKey.MatchString(k) {
				i.EnvKeys = append(i.EnvKeys, k)
			}
		}
		slices.Sort(i.EnvKeys)
		if len(i.EnvKeys) > 8 {
			i.EnvKeys = i.EnvKeys[:8]
		}
	}
	i.metadata(m)
	return i, true
}
