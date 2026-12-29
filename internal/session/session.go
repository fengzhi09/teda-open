// Package session 负责只读打开 Codex 会话轨迹（JSONL）并冻结为不可变快照。
//
// 快照在首次打开时固定字节边界：之后原文件追加、截断或改写都不影响已打开的快照，
// 只有显式重新 Open 才会读取新内容。本包只依赖标准库，不发起任何网络请求。
package session

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Kind 是事件的统一分类。
type Kind string

const (
	Meta        Kind = "meta"
	User        Kind = "user"
	Assistant   Kind = "assistant"
	TurnStart   Kind = "turn_start"
	TurnEnd     Kind = "turn_end"
	Call        Kind = "call"
	Result      Kind = "result"
	Error       Kind = "error"
	Interrupted Kind = "interrupted"
	Compaction  Kind = "compaction"
	Other       Kind = "other"
)

// Status 是调用或回执的可观察结果。
//
// Pending 表示调用已发出但没有回执；Unknown 表示记录不足以判断成败。
// 不涉及执行结果的事件（User、Assistant、Meta、Other 等）Status 为空。
type Status string

const (
	Pending   Status = "pending"
	Success   Status = "success"
	Failed    Status = "failed"
	Denied    Status = "denied"
	TimedOut  Status = "timed_out"
	Cancelled Status = "cancelled"
	Unknown   Status = "unknown"
)

// 读取上限。超过上限时只读取开头部分，并在 Gaps 中标明实际读取边界。
const (
	// MaxFileBytes 是单次打开允许读取的最大字节数。
	MaxFileBytes int64 = 256 << 20
	// MaxLineBytes 是单行允许解析的最大字节数，超过的行按缺口记录。
	MaxLineBytes = 16 << 20
	// MaxRawBytes 是单个事件保留的最大正文字节数。
	MaxRawBytes = 32 << 10
	// MaxSummaryRunes 是事件摘要的最大字符数。
	MaxSummaryRunes = 160
	// rawBudgetBytes 是整个快照保留的事件正文总量，超过后正文只保留短摘录。
	rawBudgetBytes = 64 << 20
	// rawShortBytes 是正文总量超限后每个事件保留的摘录长度。
	rawShortBytes = 2 << 10
)

// EvidenceRef 指向快照内的一处证据。Line 是 1 起始的原始行号，0 表示没有具体行。
type EvidenceRef struct {
	SnapshotID string
	Line       int
	Turn       int
	CallID     string
}

// Gap 记录快照中可见的资料缺口。
type Gap struct {
	Ref     EvidenceRef
	Message string
}

// Event 是一条统一后的记录。Raw 是已过滤终端控制序列并做结构凭据遮蔽的正文。
type Event struct {
	CreatedAt   string `json:"-"` // 已知的消息首次写入时间，不能用快照时间推算。
	Ref         EvidenceRef
	Kind        Kind
	Name        string
	Summary     string
	Raw         string
	Status      Status
	ExitCode    *int
	RecoveryKey string
	NoOutput    bool
	SourceType  string
}

// Snapshot 是首次打开时冻结的会话快照，字段在 Open 返回后不再变化。
type Snapshot struct {
	ID        string
	Path      string
	SessionID string
	ParentID  string
	CWD       string
	Bytes     int64
	Lines     int
	Events    []Event
	Gaps      []Gap

	byLine []int32
}

// EventAt 返回证据引用指向的事件。SnapshotID、行号或 CallID 对不上时返回 false。
func (s *Snapshot) EventAt(ref EvidenceRef) (Event, bool) {
	if s == nil || ref.Line < 1 || ref.Line >= len(s.byLine) {
		return Event{}, false
	}
	if ref.SnapshotID != "" && ref.SnapshotID != s.ID {
		return Event{}, false
	}
	idx := s.byLine[ref.Line]
	if idx < 0 {
		return Event{}, false
	}
	ev := s.Events[idx]
	if ref.Turn != 0 && ref.Turn != ev.Ref.Turn {
		return Event{}, false
	}
	if ref.CallID != "" && ref.CallID != ev.Ref.CallID {
		return Event{}, false
	}
	if ev.Ref.SnapshotID != s.ID {
		return Event{}, false
	}
	return ev, true
}

// TurnCount 返回快照中出现的回合数。
func (s *Snapshot) TurnCount() int {
	best := 0
	for i := range s.Events {
		if t := s.Events[i].Ref.Turn; t > best {
			best = t
		}
	}
	return best
}

// Open 以只读方式打开会话文件并返回冻结的快照。path 必须是普通文件。
func Open(path string) (*Snapshot, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("未指定会话文件路径")
	}
	// 先用 Stat 预检，避免在 FIFO、字符设备等特殊文件上阻塞。
	pre, err := os.Stat(path)
	if err != nil {
		return nil, openError(path, err)
	}
	if pre.IsDir() {
		return nil, fmt.Errorf("会话路径是目录而不是文件：%s", path)
	}
	if !pre.Mode().IsRegular() {
		return nil, fmt.Errorf("会话路径不是普通文件：%s", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, openError(path, err)
	}
	defer f.Close()
	// 预检与打开之间文件仍可能被替换，FreezeHandle 会按句柄再次核对。
	return FreezeHandle(context.Background(), f, path)
}

// openError 把路径访问失败翻成带路径的说明，保留原始错误以便判断。
func openError(path string, err error) error {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("会话文件不存在：%s", path)
	case errors.Is(err, fs.ErrPermission):
		return fmt.Errorf("没有权限读取会话文件：%s", path)
	}
	return fmt.Errorf("无法打开会话文件 %s：%w", path, err)
}

// FreezeHandle 用调用方已经打开并核验过的句柄冻结快照。
//
// 读取只用 ReadAt，不依赖路径再次打开，因此不存在「先校验路径、再按路径另开」的竞态窗口；
// 读取与解析全程响应 ctx 取消，取消时不返回半成品快照。path 只用于记录与显示，不参与授权判断。
func FreezeHandle(ctx context.Context, f *os.File, path string) (*Snapshot, error) {
	if f == nil {
		return nil, errors.New("没有可用的会话文件句柄")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	// 入口即检查：已取消的请求不产生任何读取与解析。
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		return nil, errors.New("无法读取会话文件属性")
	}
	if !st.Mode().IsRegular() {
		return nil, errors.New("会话句柄不是普通文件")
	}
	size := st.Size()
	limit := size
	if limit > MaxFileBytes {
		limit = MaxFileBytes
	}
	buf := make([]byte, limit)
	got := 0
	const chunk = 1 << 20
	for got < len(buf) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		end := got + chunk
		if end > len(buf) {
			end = len(buf)
		}
		n, readErr := f.ReadAt(buf[got:end], int64(got))
		got += n
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return nil, errors.New("读取会话文件失败")
		}
	}
	// 尾部检查：读完后若已取消，不返回半成品快照。
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return assemble(ctx, path, buf[:got], size)
}

// assemble 由已读出的字节生成冻结快照，并解析事件。
func assemble(ctx context.Context, path string, buf []byte, size int64) (*Snapshot, error) {
	got := len(buf)
	limit := size
	if limit > MaxFileBytes {
		limit = MaxFileBytes
	}
	snap := &Snapshot{Path: path, Bytes: int64(got)}
	if size > MaxFileBytes {
		snap.Gaps = append(snap.Gaps, Gap{Message: fmt.Sprintf(
			"文件共 %d 字节，超过单次读取上限 %d 字节，只读取了开头部分", size, MaxFileBytes)})
	}
	if int64(got) < limit {
		snap.Gaps = append(snap.Gaps, Gap{Message: fmt.Sprintf(
			"文件在读取过程中被截断：预期 %d 字节，实际读到 %d 字节", limit, got)})
	}
	snap.ID = snapshotID(buf)
	abs, err := filepath.Abs(path)
	if err == nil {
		snap.Path = abs
	}
	if err := snap.parseCtx(ctx, buf); err != nil {
		return nil, err
	}
	return snap, nil
}

// snapshotID 由冻结内容的摘要得出，标识这一份快照。
// 只用路径和长度无法隔离同路径、同字节数的新内容。
func snapshotID(content []byte) string {
	sum := sha256.Sum256(content)
	return "snap-" + hex.EncodeToString(sum[:10])
}
