package sessioncatalog

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
)

// Codex 通过 codex app-server 的 stdio JSON-RPC 列举线程元数据。
type Codex struct {
	Dial  Dialer
	Limit int
}

func (p *Codex) Name() string { return "codex" }

func (p *Codex) Note() string { return "" }

type codexThread struct {
	ID        string          `json:"id"`
	SessionID string          `json:"sessionId"`
	Name      string          `json:"name"`
	Preview   string          `json:"preview"`
	Title     string          `json:"title"`
	CWD       string          `json:"cwd"`
	Path      string          `json:"path"`
	UpdatedAt json.RawMessage `json:"updatedAt"`
}

func (p *Codex) List(ctx context.Context, cwd string) ([]Entry, error) {
	dial := p.Dial
	if dial == nil {
		if _, err := exec.LookPath("codex"); err != nil {
			return nil, fmt.Errorf("未找到 codex 可执行文件：%w", err)
		}
		dial = DialProcess
	}
	limit := p.Limit
	if limit <= 0 {
		limit = DefaultLimit
	}
	conn, err := dial(ctx, []string{"codex", "app-server", "--stdio"})
	if err != nil {
		return nil, fmt.Errorf("无法启动 codex app-server：%w", err)
	}
	defer conn.Close()

	if err := conn.Call(ctx, "initialize", map[string]any{
		"clientInfo":   map[string]any{"name": "teda-readonly", "version": "0.1.0"},
		"capabilities": map[string]any{"experimentalApi": false},
	}, nil); err != nil {
		return nil, err
	}
	if err := conn.Notify("initialized", map[string]any{}); err != nil {
		return nil, err
	}
	var result struct {
		Data []codexThread `json:"data"`
	}
	params := map[string]any{
		"cwd":            cwd,
		"limit":          limit,
		"sortKey":        "updated_at",
		"sortDirection":  "desc",
		"archived":       false,
		"modelProviders": []string{},
		"sourceKinds":    []string{"cli", "vscode", "exec", "appServer", "unknown"},
		"useStateDbOnly": true,
	}
	if err := conn.Call(ctx, "thread/list", params, &result); err != nil {
		return nil, err
	}
	entries := make([]Entry, 0, len(result.Data))
	for _, thread := range result.Data {
		id := firstNonEmpty(thread.ID, thread.SessionID)
		if id == "" {
			continue
		}
		path := strings.TrimSpace(thread.Path)
		entries = append(entries, Entry{
			Provider:  p.Name(),
			ID:        sanitize(id, MaxTitleRunes),
			Title:     sanitize(firstNonEmpty(thread.Name, thread.Title, thread.Preview, id), MaxTitleRunes),
			CWD:       sanitize(thread.CWD, MaxTitleRunes),
			Path:      path,
			UpdatedAt: parseTime(thread.UpdatedAt),
			Openable:  path != "" && filepath.IsAbs(path),
		})
	}
	return entries, nil
}

// Mcode 通过 mcode acp 的 session/list 列举会话元数据；该来源不给出原文件路径。
type Mcode struct {
	Dial Dialer
}

func (p *Mcode) Name() string { return "mcode" }

func (p *Mcode) Note() string {
	return "只提供元数据，没有原文件路径，不能直接打开"
}

type mcodeSession struct {
	ID        string          `json:"id"`
	SessionID string          `json:"sessionId"`
	Title     string          `json:"title"`
	CWD       string          `json:"cwd"`
	Path      string          `json:"path"`
	UpdatedAt json.RawMessage `json:"updatedAt"`
}

func (p *Mcode) List(ctx context.Context, cwd string) ([]Entry, error) {
	dial := p.Dial
	if dial == nil {
		if _, err := exec.LookPath("mcode"); err != nil {
			return nil, fmt.Errorf("未找到 mcode 可执行文件：%w", err)
		}
		dial = DialProcess
	}
	conn, err := dial(ctx, []string{"mcode", "acp"})
	if err != nil {
		return nil, fmt.Errorf("无法启动 mcode acp：%w", err)
	}
	defer conn.Close()

	var initResult struct {
		AgentCapabilities struct {
			SessionCapabilities struct {
				List *json.RawMessage `json:"list"`
			} `json:"sessionCapabilities"`
		} `json:"agentCapabilities"`
	}
	if err := conn.Call(ctx, "initialize", map[string]any{
		"protocolVersion":    1,
		"clientCapabilities": map[string]any{},
		"clientInfo":         map[string]any{"name": "teda-readonly", "version": "0.1.0"},
	}, &initResult); err != nil {
		return nil, err
	}
	if initResult.AgentCapabilities.SessionCapabilities.List == nil {
		return nil, fmt.Errorf("mcode 未声明 sessionCapabilities.list，无法只读列举")
	}
	var result struct {
		Sessions []mcodeSession `json:"sessions"`
	}
	if err := conn.Call(ctx, "session/list", map[string]any{"cwd": cwd}, &result); err != nil {
		return nil, err
	}
	entries := make([]Entry, 0, len(result.Sessions))
	for _, item := range result.Sessions {
		id := firstNonEmpty(item.SessionID, item.ID)
		if id == "" {
			continue
		}
		entries = append(entries, Entry{
			Provider:  p.Name(),
			ID:        sanitize(id, MaxTitleRunes),
			Title:     sanitize(firstNonEmpty(item.Title, id), MaxTitleRunes),
			CWD:       sanitize(item.CWD, MaxTitleRunes),
			UpdatedAt: parseTime(item.UpdatedAt),
		})
	}
	return entries, nil
}
