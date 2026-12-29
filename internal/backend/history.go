package backend

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"teda/internal/conversation"
	"teda/internal/filelock"
	"teda/internal/session"
	"teda/internal/uiprotocol"
)

// TEDA 对话历史只保存已经结束的轮次。存储按真实 workspace 分区，分区和文件名
// 都由摘要得出，不采用 backend instance ID，也不接受请求提供路径。
const (
	chatHistoryFormat       = 1
	chatHistoryMaxEntries   = 400
	chatHistoryMaxTextBytes = 512 * 1024
	chatHistoryMaxTitle     = 512
	chatHistoryMaxFileBytes = 2 << 20
	chatHistoryMaxFiles     = 200
	chatHistoryMaxReadBytes = 16 << 20
)

var (
	errChatHistoryStale   = errors.New("teda chat history: stale snapshot")
	errChatHistoryInvalid = errors.New("teda chat history: invalid record")
	errChatHistoryTooBig  = errors.New("teda chat history: record too large")

	chatHistoryRefPattern = regexp.MustCompile(`^chat-[0-9a-f]{24}$`)
	chatHistoryNameBody   = regexp.MustCompile(`^h-[0-9a-f]{64}$`)
	chatHistoryAgentPat   = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
	// 私钥块补充：覆盖含数字、短横线或 BLOCK 后缀的私钥头（如 ED25519、PKCS8、PGP）。
	chatHistoryPrivateKey = regexp.MustCompile(`(?is)(-----BEGIN [A-Z0-9 _-]*PRIVATE KEY[A-Z0-9 _-]*-----).*?(-----END [A-Z0-9 _-]*PRIVATE KEY[A-Z0-9 _-]*-----|\z)`)
	// 常见固定前缀独立令牌（session.Redact 已覆盖 sk- 与无键名 Bearer）。
	chatHistoryStandaloneToken = regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9_-]{12,}|github_pat_[A-Za-z0-9_-]{12,}|glpat-[A-Za-z0-9_-]{12,}|xox[baprs]-[A-Za-z0-9_-]{10,}|AIza[A-Za-z0-9_-]{16,}|AKIA[0-9A-Z]{16}|ASIA[0-9A-Z]{16}|(?:sk|rk)_(?:live|test)_[A-Za-z0-9_-]{10,}|hf_[A-Za-z0-9]{20,}|npm_[A-Za-z0-9]{20,}|eyJ[A-Za-z0-9_-]{8,}\.eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,})\b`)
	// 命令行参数形式的凭据，不匹配中文说明文字，保留常规中文。
	chatHistoryCLISecret = regexp.MustCompile(`(?i)(--(?:[a-z0-9_-]*-)?(?:password|passwd|pwd|token|api[-_]?key|secret|access[-_]?key|private[-_]?key))([ \t]+)(\[已遮蔽\]|"[^"\r\n]*"?|'[^'\r\n]*'?|[\x21-\x26\x28\x2a-\x2b\x2e-\x3a\x3c-\x5c\x5e-\x7e][\x21-\x26\x28\x2a-\x2b\x2d-\x3a\x3c-\x5c\x5e-\x7e]*)`)
	// 无键名 Bearer 紧邻中文标点时先止步于标点，避免吞掉同一行后续中文。
	chatHistoryBearerBeforeCJK = regexp.MustCompile(`(?i)\bBearer[ \t]+([A-Za-z0-9._~+/=-]+)([，。；！？、”」)）\]】])`)
	// ASCII 凭据键名配全角冒号时仅遮蔽值，保留后续中文正文。
	chatHistoryFullWidthKeySecret = regexp.MustCompile(`(?i)\b([A-Za-z0-9_.-]{1,64})([ \t]*：[ \t]*)(\[已遮蔽\]|"[^"\r\n]*"?|'[^'\r\n]*'?|“[^”\r\n]*”?|(?:Bearer|Basic)[ \t]+[^\s，。；！？、,;"'”」)）\]】\r\n]+|[^\s，。；！？、,;"'”」)）\]】\r\n]+)`)
	// 中文凭据标签仅遮蔽紧随分隔符的凭据值，保留同一行后续普通中文。
	chatHistoryChineseSecret = regexp.MustCompile(`(密码|口令|密钥|私钥|访问令牌|认证令牌|令牌|凭据|凭证)([是为]?[ \t]*[:：=][ \t]*)(\[已遮蔽\]|"[^"\r\n]*"?|'[^'\r\n]*'?|“[^”\r\n]*”?|「[^」\r\n]*」?|[^\s，。；！？、,;"'”」)）\]】\r\n]+)`)

	chatHistorySecretSuffixes = []string{
		"token", "password", "passwd", "pwd", "secret", "apikey", "privatekey",
		"credential", "credentials", "authorization", "cookie", "cookies",
		"accesskey", "sessionkey",
	}
)

type chatHistoryEntry struct {
	CreatedAt      string `json:"created_at,omitempty"` // 首次写入时的 UTC 时间。旧记录未知时省略。
	Seq            int    `json:"seq"`
	Kind           string `json:"kind"` // 仅 user 或 assistant
	Text           string `json:"text"`
	PlanningAction string `json:"planning_action,omitempty"`
}

type chatHistoryRecord struct {
	Format          int                `json:"format"`
	Revision        uint64             `json:"revision"`
	ConversationRef string             `json:"conversation_ref"`
	AgentRef        string             `json:"agent_ref"`
	Title           string             `json:"title"`
	Stage           string             `json:"stage"`
	UpdatedAt       int64              `json:"updated_at"`
	Entries         []chatHistoryEntry `json:"entries"`
	bytes           int                `json:"-"`
}

type chatHistoryStore struct {
	mu        sync.Mutex
	workspace string
	root      string
	partition string
}

// newChatHistoryStore 解析真实 workspace；无法解析时拒绝使用，不回退到其它分区。
func newChatHistoryStore(workspace string) (*chatHistoryStore, error) {
	real, err := filepath.EvalSymlinks(workspace)
	if err != nil {
		return nil, fmt.Errorf("解析 workspace: %w", err)
	}
	real, err = filepath.Abs(real)
	if err != nil || strings.TrimSpace(real) == "" {
		return nil, errors.New("workspace 路径无效")
	}
	var data string
	if value := os.Getenv("XDG_DATA_HOME"); value != "" {
		if !filepath.IsAbs(value) {
			return nil, errors.New("XDG_DATA_HOME 必须是绝对路径")
		}
		data = filepath.Clean(value)
	} else {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, errors.New("无法确定用户数据目录")
		}
		data = filepath.Join(home, ".local", "share")
	}
	return &chatHistoryStore{workspace: real, root: filepath.Join(data, "teda", "history"),
		partition: filepath.Join(data, "teda", "history", chatHistoryPartitionName(real))}, nil
}

func chatHistoryPartitionName(workspace string) string {
	sum := sha256.Sum256([]byte("teda/history/workspace/v1\x00" + workspace))
	return "p-" + hex.EncodeToString(sum[:])
}

func (h *chatHistoryStore) validLocation() bool {
	return h.workspace != "" && filepath.Dir(h.partition) == h.root &&
		filepath.Base(h.partition) == chatHistoryPartitionName(h.workspace)
}

func chatHistoryFileName(ref string) string {
	sum := sha256.Sum256([]byte("teda/history/conversation/v1\x00" + ref))
	return "h-" + hex.EncodeToString(sum[:]) + ".json"
}

// chatHistoryPublicID 是仅供只读列举和逻辑快照使用的摘要代号。它不符合
// conversation ref 格式，因此不能传给 chat.send；真实引用只留在内部读取路径。
func chatHistoryPublicID(ref string) string {
	sum := sha256.Sum256([]byte("teda/history/public/v1\x00" + ref))
	return "history-" + hex.EncodeToString(sum[:16])
}

func validChatHistoryRef(ref string) bool {
	return chatHistoryRefPattern.MatchString(ref)
}

// save 在同一分区内串行合并完整转录。旧快照不能缩短或改写已经落盘的轮次；
// 相同内容重复读取不产生新修订，close 只补充终态元数据。
func (h *chatHistoryStore) save(record chatHistoryRecord) error {
	record = sanitizeChatHistoryRecord(record)
	if err := validateChatHistoryRecord(record, false); err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.validLocation() {
		return errChatHistoryInvalid
	}
	if err := h.ensureLocked(); err != nil {
		return err
	}
	name := chatHistoryFileName(record.ConversationRef)
	path := filepath.Join(h.partition, name)
	existing, err := readChatHistoryFile(path, record.ConversationRef)
	switch {
	case err == nil:
		if existing.AgentRef != record.AgentRef {
			return errChatHistoryInvalid
		}
		if !chatHistoryPrefix(existing.Entries, record.Entries) ||
			existing.Stage == conversation.StageClosed && record.Stage != conversation.StageClosed {
			return errChatHistoryStale
		}
		// 时间不参与正文一致性校验。已核对的首写时间优先，绝不由重放覆盖。
		existing.visitTimes(h.partition, readMessageTimes(path).restore)
		for i, e := range existing.Entries {
			if e.CreatedAt != "" {
				record.Entries[i].CreatedAt = e.CreatedAt
			}
		}
		if historyContentEqual(existing, record) {
			return nil
		}
		record.Revision = existing.Revision + 1
	case errors.Is(err, os.ErrNotExist):
		record.Revision = 1
	default:
		// 损坏、越权或符号链接一律失败关闭，不用新快照覆盖。
		return err
	}
	record.UpdatedAt = time.Now().Unix()
	times := messageTimes{}
	record.visitTimes(h.partition, times.detach)
	raw, err := json.Marshal(record)
	if err != nil || len(raw) > chatHistoryMaxFileBytes {
		return errChatHistoryTooBig
	}
	if err := writeChatHistoryAtomic(h.partition, name, raw); err != nil {
		return err
	}
	times.save(path)
	return nil
}

// read 读取一个已经脱敏的终态转录；所有校验都在返回快照前完成。
func (h *chatHistoryStore) read(ref string) (chatHistoryRecord, error) {
	if !validChatHistoryRef(ref) {
		return chatHistoryRecord{}, errChatHistoryInvalid
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.validLocation() {
		return chatHistoryRecord{}, errChatHistoryInvalid
	}
	if info, err := os.Lstat(h.root); err != nil {
		return chatHistoryRecord{}, err
	} else if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm() != 0o700 {
		return chatHistoryRecord{}, errChatHistoryInvalid
	}
	if info, err := os.Lstat(h.partition); err != nil {
		return chatHistoryRecord{}, err
	} else if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm() != 0o700 {
		return chatHistoryRecord{}, errChatHistoryInvalid
	}
	rec, err := readChatHistoryFile(filepath.Join(h.partition, chatHistoryFileName(ref)), ref)
	if err != nil {
		return chatHistoryRecord{}, err
	}
	rec = sanitizeChatHistoryRecord(rec)
	if err := validateChatHistoryRecord(rec, true); err != nil {
		return chatHistoryRecord{}, err
	}
	rec.visitTimes(h.partition, readMessageTimes(filepath.Join(h.partition, chatHistoryFileName(ref))).restore)
	return rec, nil
}

// list 只枚举当前 workspace 分区，并限制文件数、单文件大小和总读取量。
func (h *chatHistoryStore) list() ([]chatHistoryRecord, bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.validLocation() {
		return nil, false, errChatHistoryInvalid
	}
	// 列举不创建目录，避免只读来源查询改动用户数据目录。
	if info, err := os.Lstat(h.root); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []chatHistoryRecord{}, false, nil
		}
		return nil, false, err
	} else if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm() != 0o700 {
		return nil, false, errChatHistoryInvalid
	}
	if info, err := os.Lstat(h.partition); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []chatHistoryRecord{}, false, nil
		}
		return nil, false, err
	} else if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm() != 0o700 {
		return nil, false, errChatHistoryInvalid
	}
	dir, err := os.Open(h.partition)
	if err != nil {
		return nil, false, err
	}
	defer dir.Close()
	type candidate struct {
		name string
		mod  time.Time
	}
	candidates := make([]candidate, 0, chatHistoryMaxFiles)
	truncated := false
	for {
		batch, err := dir.ReadDir(32)
		for _, item := range batch {
			base := strings.TrimSuffix(item.Name(), ".json")
			if item.Name() == base || !chatHistoryNameBody.MatchString(base) {
				continue
			}
			info, err := item.Info()
			if err != nil {
				return nil, false, err
			}
			if !info.Mode().IsRegular() {
				return nil, false, errChatHistoryInvalid
			}
			if len(candidates) >= chatHistoryMaxFiles {
				truncated = true
				break
			}
			candidates = append(candidates, candidate{name: item.Name(), mod: info.ModTime()})
		}
		if truncated {
			break
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, false, err
		}
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].mod.Equal(candidates[j].mod) {
			return candidates[i].name < candidates[j].name
		}
		return candidates[i].mod.After(candidates[j].mod)
	})
	records := make([]chatHistoryRecord, 0, len(candidates))
	total := 0
	for _, item := range candidates {
		raw, err := readChatHistoryBytes(filepath.Join(h.partition, item.name))
		if err != nil {
			return nil, false, err
		}
		total += len(raw)
		if total > chatHistoryMaxReadBytes {
			return records, true, nil
		}
		rec, err := decodeChatHistory(raw)
		if err != nil {
			return nil, false, err
		}
		if chatHistoryFileName(rec.ConversationRef) != item.name {
			return nil, false, errChatHistoryInvalid
		}
		rec = sanitizeChatHistoryRecord(rec)
		if err := validateChatHistoryRecord(rec, true); err != nil {
			return nil, false, err
		}
		records = append(records, rec)
	}
	return records, truncated, nil
}

func (h *chatHistoryStore) ensureLocked() error {
	if err := os.MkdirAll(h.root, 0o700); err != nil {
		return err
	}
	if info, err := os.Lstat(h.root); err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errChatHistoryInvalid
	}
	if err := os.Chmod(h.root, 0o700); err != nil {
		return err
	}
	if err := os.Mkdir(h.partition, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	info, err := os.Lstat(h.partition)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errChatHistoryInvalid
	}
	if err := os.Chmod(h.partition, 0o700); err != nil {
		return err
	}
	return nil
}

func readChatHistoryFile(path, ref string) (chatHistoryRecord, error) {
	raw, err := readChatHistoryBytes(path)
	if err != nil {
		return chatHistoryRecord{}, err
	}
	rec, err := decodeChatHistory(raw)
	if err != nil {
		return chatHistoryRecord{}, err
	}
	if rec.ConversationRef != ref || chatHistoryFileName(ref) != filepath.Base(path) {
		return chatHistoryRecord{}, errChatHistoryInvalid
	}
	return rec, nil
}

func readChatHistoryBytes(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Size() > chatHistoryMaxFileBytes {
		return nil, errChatHistoryInvalid
	}
	if info.Mode().Perm() != 0o600 {
		return nil, errChatHistoryInvalid
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		return nil, errChatHistoryInvalid
	}
	raw, err := io.ReadAll(io.LimitReader(f, chatHistoryMaxFileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > chatHistoryMaxFileBytes {
		return nil, errChatHistoryTooBig
	}
	return raw, nil
}

func decodeChatHistory(raw []byte) (chatHistoryRecord, error) {
	var rec chatHistoryRecord
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&rec); err != nil {
		return chatHistoryRecord{}, errChatHistoryInvalid
	}
	var extra any
	if dec.Decode(&extra) != io.EOF {
		return chatHistoryRecord{}, errChatHistoryInvalid
	}
	if err := validateChatHistoryRecord(rec, true); err != nil {
		return chatHistoryRecord{}, err
	}
	rec.bytes = len(raw)
	return rec, nil
}

func validateChatHistoryRecord(rec chatHistoryRecord, fromDisk bool) error {
	if rec.Format != chatHistoryFormat || !validChatHistoryRef(rec.ConversationRef) ||
		!chatHistoryAgentPat.MatchString(rec.AgentRef) ||
		(rec.Stage != conversation.StageIdle && rec.Stage != conversation.StageFailed &&
			rec.Stage != conversation.StageCancelled && rec.Stage != conversation.StageClosed) ||
		rec.Title == "" || len(rec.Title) > chatHistoryMaxTitle {
		return errChatHistoryInvalid
	}
	if fromDisk && rec.Revision == 0 {
		return errChatHistoryInvalid
	}
	if len(rec.Entries) == 0 || len(rec.Entries) > chatHistoryMaxEntries {
		return errChatHistoryInvalid
	}
	total := 0
	lastSeq := 0
	for _, entry := range rec.Entries {
		if entry.Seq <= lastSeq || (entry.Kind != "user" && entry.Kind != "assistant") ||
			(entry.PlanningAction != "" && (entry.Kind != "user" || !validArchivedPlanningAction(entry.PlanningAction))) {
			return errChatHistoryInvalid
		}
		lastSeq = entry.Seq
		total += len(entry.Text)
	}
	if total > chatHistoryMaxTextBytes {
		return errChatHistoryTooBig
	}
	return nil
}

func validArchivedPlanningAction(action string) bool {
	return action == "draft" || action == "repair" || action == "retest"
}

// sanitizeChatHistoryRecord 是落盘前与读取后的共同边界。错误、状态和工具记录
// 根本不进入 record；先对完整条目与完整标题做脱敏，再按上限截断标题，
// 保证任何临时文件或落盘文件都不包含未经处理的凭据。
func sanitizeChatHistoryRecord(rec chatHistoryRecord) chatHistoryRecord {
	entries := make([]chatHistoryEntry, 0, len(rec.Entries))
	firstUser := ""
	for _, entry := range rec.Entries {
		if entry.Kind != "user" && entry.Kind != "assistant" {
			continue
		}
		text := sanitizeChatHistoryText(entry.Text)
		if text == "" && entry.Text != "" {
			continue
		}
		if entry.Kind == "user" && entry.PlanningAction == "" && firstUser == "" && strings.TrimSpace(text) != "" {
			firstUser = text
		}
		// 不在保存边界悄悄截断轮次；脱敏膨胀超限时由统一校验拒绝落盘。
		entry.Text = text
		if entry.CreatedAt != "" {
			if _, err := time.Parse(time.RFC3339Nano, entry.CreatedAt); err != nil {
				entry.CreatedAt = ""
			}
		}
		entries = append(entries, entry)
	}
	rec.Entries = entries
	title := rec.Title
	if strings.TrimSpace(title) == "" {
		title = firstUser
	} else {
		title = sanitizeChatHistoryText(title)
	}
	rec.Title = clipChatHistory(title, chatHistoryMaxTitle)
	if strings.TrimSpace(rec.Title) == "" {
		rec.Title = "TEDA 对话"
	}
	return rec
}

func sanitizeChatHistoryText(text string) string {
	text = session.SafeText(text)
	text = redactChatHistoryText(text)
	return session.SafeText(text)
}

func redactChatHistoryText(text string) string {
	if text == "" {
		return text
	}
	text = chatHistoryPrivateKey.ReplaceAllString(text, "$1[已遮蔽]$2")
	text = chatHistoryFullWidthKeySecret.ReplaceAllStringFunc(text, func(m string) string {
		g := chatHistoryFullWidthKeySecret.FindStringSubmatch(m)
		if !isChatHistorySecretKey(g[1]) {
			return m
		}
		return g[1] + g[2] + "[已遮蔽]"
	})
	text = chatHistoryBearerBeforeCJK.ReplaceAllString(text, "[已遮蔽]$2")
	text = session.Redact(text)
	text = chatHistoryStandaloneToken.ReplaceAllString(text, "[已遮蔽]")
	text = chatHistoryCLISecret.ReplaceAllString(text, "$1$2[已遮蔽]")
	text = chatHistoryChineseSecret.ReplaceAllString(text, "$1$2[已遮蔽]")
	return text
}

func isChatHistorySecretKey(key string) bool {
	var b strings.Builder
	for _, r := range strings.ToLower(key) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	norm := b.String()
	if norm == "" {
		return false
	}
	for _, suffix := range chatHistorySecretSuffixes {
		if strings.HasSuffix(norm, suffix) {
			return true
		}
	}
	return false
}

func historyText(text string, limit int) string {
	return clipChatHistory(sanitizeChatHistoryText(text), limit)
}

func clipChatHistory(text string, limit int) string {
	if limit <= 0 {
		return ""
	}
	if len(text) <= limit {
		return text
	}
	cut := limit
	for cut > 0 && !utf8Start(text[cut]) {
		cut--
	}
	return strings.ToValidUTF8(text[:cut], "")
}

func utf8Start(b byte) bool { return b&0xc0 != 0x80 }

func chatHistoryPrefix(existing, incoming []chatHistoryEntry) bool {
	if len(incoming) < len(existing) {
		return false
	}
	for i := range existing {
		left, right := existing[i], incoming[i]
		left.CreatedAt, right.CreatedAt = "", ""
		if left != right {
			return false
		}
	}
	return true
}

func historyContentEqual(a, b chatHistoryRecord) bool {
	if a.ConversationRef != b.ConversationRef || a.AgentRef != b.AgentRef || a.Title != b.Title ||
		a.Stage != b.Stage || len(a.Entries) != len(b.Entries) {
		return false
	}
	for i := range a.Entries {
		if a.Entries[i] != b.Entries[i] {
			return false
		}
	}
	return true
}

func writeChatHistoryAtomic(partition, name string, raw []byte) error {
	tmp, err := os.CreateTemp(partition, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, filepath.Join(partition, name)); err != nil {
		return err
	}
	return filelock.SyncDir(partition)
}

// persistChatHistorySnapshot 只接收 idle/failed/cancelled 等已结算状态；
// responding/starting 及其可能的半段 assistant 文本永远不会进入历史。
func (s *Service) persistChatHistorySnapshot(snap conversation.Snapshot) {
	if snap.Stage != conversation.StageIdle && snap.Stage != conversation.StageFailed &&
		snap.Stage != conversation.StageCancelled {
		return
	}
	s.storeChatHistorySnapshot(snap)
}

func (s *Service) storeChatHistorySnapshot(snap conversation.Snapshot) {
	if s.history == nil {
		s.logChatHistoryFailure("保存", errChatHistoryUnavailable)
		return
	}
	rec := chatHistoryRecord{Format: chatHistoryFormat, ConversationRef: snap.ConversationRef,
		AgentRef: snap.AgentRef, Stage: snap.Stage, Entries: make([]chatHistoryEntry, 0, len(snap.Entries))}
	for _, entry := range snap.Entries {
		// status/error 不是用户或助手转录；尤其不把原始错误写入历史。
		if entry.Kind == "user" || entry.Kind == "assistant" {
			rec.Entries = append(rec.Entries, chatHistoryEntry{Seq: entry.Seq, Kind: entry.Kind, Text: entry.Text, PlanningAction: entry.PlanningAction, CreatedAt: entry.CreatedAt})
		}
	}
	rec = sanitizeChatHistoryRecord(rec)
	if err := s.history.save(rec); err != nil {
		s.logChatHistoryFailure("保存", err)
		return
	}
	s.historyMu.Lock()
	s.historyLast[snap.ConversationRef] = rec
	s.historyMu.Unlock()
}

// closeChatHistorySnapshot 在关闭前取得快照。若仍有轮次在途，只关闭此前已经
// 完整保存的转录，不把当前流式片段当成终态。
func (s *Service) closeChatHistorySnapshot(snap conversation.Snapshot, exists bool) {
	if !exists {
		return
	}
	if snap.Stage == conversation.StageIdle || snap.Stage == conversation.StageFailed ||
		snap.Stage == conversation.StageCancelled {
		snap.Stage = conversation.StageClosed
		s.storeChatHistorySnapshot(snap)
		return
	}
	if snap.Stage != conversation.StageStarting && snap.Stage != conversation.StageResponding {
		return
	}
	if s.history == nil {
		s.logChatHistoryFailure("关闭", errChatHistoryUnavailable)
		return
	}
	s.historyMu.Lock()
	rec, ok := s.historyLast[snap.ConversationRef]
	if ok {
		delete(s.historyLast, snap.ConversationRef)
	}
	s.historyMu.Unlock()
	if !ok {
		return
	}
	rec.Stage = conversation.StageClosed
	if err := s.history.save(rec); err != nil {
		s.logChatHistoryFailure("关闭", err)
	}
}

// flushChatHistory 在后台退出时仅补充已知完整转录的 closed 状态。
func (s *Service) flushChatHistory() {
	if s.history == nil || s.historyLast == nil {
		return
	}
	s.historyMu.Lock()
	records := make([]chatHistoryRecord, 0, len(s.historyLast))
	for _, rec := range s.historyLast {
		rec.Stage = conversation.StageClosed
		records = append(records, rec)
	}
	clear(s.historyLast)
	s.historyMu.Unlock()
	for _, rec := range records {
		if err := s.history.save(rec); err != nil {
			s.logChatHistoryFailure("关闭", err)
		}
	}
}

var errChatHistoryUnavailable = errors.New("teda chat history: unavailable")

func (s *Service) logChatHistoryFailure(operation string, err error) {
	if s.logger == nil {
		return
	}
	category := "io_or_invalid"
	switch {
	case errors.Is(err, errChatHistoryStale):
		category = "stale_snapshot"
	case errors.Is(err, errChatHistoryInvalid):
		category = "invalid_or_insecure"
	case errors.Is(err, errChatHistoryTooBig):
		category = "limit_exceeded"
	case errors.Is(err, errChatHistoryUnavailable):
		category = "unavailable"
	}
	s.logger.Error("TEDA 本机对话历史处理失败", "operation", operation, "category", category)
}

// listChatHistorySources 只读合并当前真实 workspace 的 TEDA 条目，不依赖任何 CLI。
func (s *Service) listChatHistorySources(needle string) ([]uiprotocol.SourceItem, uiprotocol.ProviderStatus, bool) {
	status := uiprotocol.ProviderStatus{Provider: "teda", Status: "ok", Message: "本机只读对话历史，仅限当前项目。"}
	if s.history == nil {
		return []uiprotocol.SourceItem{}, uiprotocol.ProviderStatus{Provider: "teda", Status: "unavailable",
			Message: "本机对话历史不可用。", Partial: true}, true
	}
	records, truncated, err := s.history.list()
	if err != nil {
		s.logChatHistoryFailure("列举", err)
		return []uiprotocol.SourceItem{}, uiprotocol.ProviderStatus{Provider: "teda", Status: "unavailable",
			Message: "本机对话历史当前不可读。", Partial: true}, true
	}
	items := make([]uiprotocol.SourceItem, 0, len(records))
	partial := truncated
	for _, rec := range records {
		publicID := chatHistoryPublicID(rec.ConversationRef)
		if !matches(needle, rec.Title) && !matches(needle, publicID) {
			continue
		}
		ref := s.addSource(&source{resource: uiprotocol.ResourceSession, provider: "teda",
			nativeID: rec.ConversationRef, title: rec.Title, label: rec.Title,
			capabilities: []string{"open", "timeline", "evidence", "diagnose"}, openable: true, kind: kindChatHistory})
		if ref == "" {
			partial = true
			continue
		}
		items = append(items, uiprotocol.SourceItem{SourceRef: ref, Resource: uiprotocol.ResourceSession,
			Provider: "teda", NativeID: publicID, Title: rec.Title, Label: rec.Title,
			Capabilities: []string{"open", "timeline", "evidence", "diagnose"}, Openable: true})
	}
	status.Partial = partial
	return items, status, partial
}

// freezeChatHistory 将私有记录映射为只读逻辑快照；路径使用伪 URI，不携带宿主目录，
// 也不提供任何可供 chatSend 使用的恢复信息。
func (s *Service) freezeChatHistory(src *source) (*session.Snapshot, string, *uiprotocol.Problem) {
	if s.history == nil {
		return nil, "", problem(uiprotocol.CodeDependencyUnavailable, "本机对话历史不可用。", false)
	}
	rec, err := s.history.read(src.nativeID)
	if err != nil {
		return nil, "", problem(uiprotocol.CodeDependencyUnavailable, "本机对话历史当前不可读或已变化，请重新列举。", true)
	}
	publicID := chatHistoryPublicID(rec.ConversationRef)
	msgs := make([]session.McodeMessage, 0, len(rec.Entries))
	turn := 0
	for _, entry := range rec.Entries {
		if entry.Kind == "user" || turn == 0 {
			turn++
		}
		msgs = append(msgs, session.McodeMessage{MsgID: fmt.Sprintf("teda-history-%d", entry.Seq),
			TurnID: fmt.Sprintf("teda-turn-%d", turn), Role: entry.Kind, Content: entry.Text,
			Source: "teda_history"})
	}
	snap := session.FromMcodeMessages(session.McodeMeta{SessionID: publicID, Title: rec.Title}, msgs, nil)
	snap.Path = "teda://history/" + publicID
	snap.CWD = ""
	snap.Bytes = int64(rec.bytes)
	if len(snap.Events) != len(rec.Entries) {
		return nil, "", problem(uiprotocol.CodeDependencyUnavailable, "本机对话历史快照映射异常，请重新列举。", true)
	}
	for i := range snap.Events {
		wantID := fmt.Sprintf("teda-history-%d", rec.Entries[i].Seq)
		if snap.Events[i].Ref.CallID != wantID || snap.Events[i].Name != rec.Entries[i].Kind {
			return nil, "", problem(uiprotocol.CodeDependencyUnavailable, "本机对话历史快照顺序异常，请重新列举。", true)
		}
		snap.Events[i].CreatedAt = rec.Entries[i].CreatedAt
		snap.Events[i].SourceType = "teda:history"
		text := redactChatHistoryText(rec.Entries[i].Text)
		if rec.Entries[i].PlanningAction != "" {
			snap.Events[i].SourceType = "teda:history:planning"
			snap.Events[i].Name = "系统规划"
		}
		snap.Events[i].Summary = session.SafeText(text)
	}
	snap.Gaps = []session.Gap{{Message: "本快照来自 TEDA 本机对话历史，仅供当前项目只读回看，不支持续接。"},
		{Message: "行号是本次冻结的逻辑证据行，不是磁盘文件行号。"}}
	return snap, "logical", nil
}
