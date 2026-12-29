// Package sessioncatalog 以只读方式列出本机 Codex 与 mcode 的会话元数据。
//
// 只调用 initialize、initialized、thread/list、session/list 四个协议方法，
// 不续接、不恢复、不发送任何提示，也不读取其他项目的消息正文。
package sessioncatalog

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"sync"
	"time"

	"teda/internal/session"
)

const (
	// MaxEntriesPerProvider 是单个来源最多保留的条目数。
	MaxEntriesPerProvider = 200
	// MaxTotalEntries 是全部来源合计最多保留的条目数。
	MaxTotalEntries = 400
	// MaxTitleRunes 是标题保留的最大字符数。
	MaxTitleRunes = 120
	// DefaultLimit 是请求来源返回的条数上限。
	DefaultLimit = 20
	// DefaultTimeout 是整次列举的默认超时。
	DefaultTimeout = 8 * time.Second
)

// Entry 是一条会话元数据。Path 为空表示来源没有给出原文件路径，不能直接打开。
type Entry struct {
	Provider  string
	ID        string
	Title     string
	CWD       string
	Path      string
	UpdatedAt time.Time
	Openable  bool
}

// Key 是跨刷新保持选择的稳定标识。
func (e Entry) Key() string { return e.Provider + "/" + e.ID }

// Status 记录单个来源的列举结果或失败原因。
type Status struct {
	Provider string
	Count    int
	Err      error
	Note     string
}

// Result 是一次列举的全部结果。
type Result struct {
	Entries  []Entry
	Statuses []Status
}

// Provider 是一个只读来源。
type Provider interface {
	Name() string
	Note() string
	List(ctx context.Context, cwd string) ([]Entry, error)
}

// Catalog 并行列举多个来源。
type Catalog struct {
	Providers []Provider
	Timeout   time.Duration
}

// Default 返回本机默认来源：Codex app-server 与 mcode acp。
func Default() *Catalog {
	return &Catalog{Providers: []Provider{&Codex{}, &McodeApp{}}, Timeout: DefaultTimeout}
}

// List 列举 cwd 下的会话。单个来源失败不影响其他来源，失败原因留在 Status 中。
func (c *Catalog) List(ctx context.Context, cwd string) Result {
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	lists := make([][]Entry, len(c.Providers))
	statuses := make([]Status, len(c.Providers))
	var wg sync.WaitGroup
	for i, provider := range c.Providers {
		wg.Add(1)
		go func(i int, provider Provider) {
			defer wg.Done()
			entries, err := provider.List(ctx, cwd)
			if len(entries) > MaxEntriesPerProvider {
				entries = entries[:MaxEntriesPerProvider]
			}
			lists[i] = entries
			statuses[i] = Status{Provider: provider.Name(), Count: len(entries), Err: err, Note: provider.Note()}
		}(i, provider)
	}
	wg.Wait()

	entries := make([]Entry, 0, MaxTotalEntries)
	for _, list := range lists {
		for _, entry := range list {
			if len(entries) >= MaxTotalEntries {
				break
			}
			entries = append(entries, entry)
		}
	}
	return Result{Entries: entries, Statuses: statuses}
}

// sanitize 过滤终端控制序列、压平空白并截断，供界面安全显示。
func sanitize(s string, maxRunes int) string {
	return session.ClipText(session.SafeText(s), maxRunes)
}

// parseTime 接受 Unix 秒、Unix 毫秒或 RFC3339 字符串，无法识别时返回零值。
func parseTime(raw json.RawMessage) time.Time {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return time.Time{}
	}
	if strings.HasPrefix(trimmed, `"`) {
		var text string
		if err := json.Unmarshal(raw, &text); err != nil {
			return time.Time{}
		}
		if t, err := time.Parse(time.RFC3339, text); err == nil {
			return t
		}
		return time.Time{}
	}
	seconds, err := strconv.ParseFloat(trimmed, 64)
	if err != nil {
		return time.Time{}
	}
	if seconds > 1e12 {
		seconds /= 1000
	}
	return time.Unix(int64(seconds), 0)
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}
