// Package person 是 V1.5 显式启用的个人参与领域。本人按工程和角色公开可请求的事项，
// 经宿主核对的冻结产物建立任务内请求，再由本人接手、拒绝或提交规定证据。
// 独立 TEDA 默认不共享；审批、签收和发布都不能由本包触发。
//
// 本包只含领域逻辑，不处理外部账户、渠道通信或 CLI，也不外发消息；渠道绑定、
// 通知投递和收件消息去重不在本包。Space 是一份可 JSON 往返的状态，零值可用。
// 本包不加锁、不取当前时间：宿主在按空间串行的事务内调用，每个方法显式接收 now，
// 返回 error 时状态不变。复合键用可比较的结构体逐字段比对，不做字符串拼接，状态里没有 map。
//
// 模型与 MCP 工具调用方只能拿到 ModelSide：发起请求和读取获准回执。登记能力、冻结产物
// 和转交本人答复由受信宿主调用，本人身份取自宿主认证的入口。
package person

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"
	"unicode/utf8"
)

const (
	// MaxRequestTTL 是单个请求允许的最长有效期。
	MaxRequestTTL = 7 * 24 * time.Hour

	maxIDLen     = 128
	maxTextRunes = 4000
	maxListLen   = 16
)

var (
	// ErrInvalid 表示入参缺失、格式非法或超出长度限制。
	ErrInvalid = errors.New("person: invalid argument")
	// ErrCorrupt 表示空间状态无法严格解码，或内部标识重复、残缺。
	ErrCorrupt = errors.New("person: space state is corrupt")
	// ErrNotFound 表示请求或能力不存在。
	ErrNotFound = errors.New("person: record not found")
	// ErrConflict 表示同一请求号或已合并的邀请号被不同内容重用，或已交证的请求收到不同证据。
	ErrConflict = errors.New("person: id reused with different content")
	// ErrCrossBinding 表示调用附带的任务绑定与本空间或原请求不一致，空绑定同样拒绝。
	ErrCrossBinding = errors.New("person: request belongs to another binding")
	// ErrNoCapability 表示工程内没有本人以该角色公开此项请求。
	ErrNoCapability = errors.New("person: no active capability for project and role")
	// ErrAmbiguous 表示多位本人公开了同一角色的同一事项，调用方不能自行挑选。
	ErrAmbiguous = errors.New("person: several people published the same capability")
	// ErrRevoked 表示本人能力已收回或授权代次已变化。
	ErrRevoked = errors.New("person: capability was revoked or its generation changed")
	// ErrPerson 表示答复的本人与请求的本人不同。
	ErrPerson = errors.New("person: answer belongs to another person")
	// ErrBuildMismatch 表示邀请声称或答复所指的产物不是请求冻结的产物。
	ErrBuildMismatch = errors.New("person: build is not the frozen artifact of this task")
	// ErrSuperseded 表示请求绑定的冻结产物已被替换。
	ErrSuperseded = errors.New("person: frozen build was replaced")
	// ErrExpired 表示请求已到有效期。
	ErrExpired = errors.New("person: request expired")
	// ErrRejected 表示本人已拒绝，请求为终态。
	ErrRejected = errors.New("person: request was rejected")
	// ErrNotAccepted 表示本人尚未接手。
	ErrNotAccepted = errors.New("person: request has not been accepted")
	// ErrClosed 表示请求已结束，不再接受该动作。
	ErrClosed = errors.New("person: request is already closed")
	// ErrEvidenceIncomplete 表示提交缺少请求规定的证据项。
	ErrEvidenceIncomplete = errors.New("person: required evidence is missing")
)

// ModelSide 是模型与 MCP 工具调用方可用的全部能力：发起请求和读取获准回执。
// 接口刻意不含绑定、撤权和答复，从类型边界杜绝模型代答。
type ModelSide interface {
	Invite(in Invite, b TaskBinding, now time.Time) (Result, bool, error)
	Result(requestID string, b TaskBinding, now time.Time) (Result, error)
}

var _ ModelSide = (*Space)(nil)

// Space 是一个协作空间内的个人参与状态，按空间保存，独立 TEDA 之间不共享。
type Space struct {
	ID        string    `json:"id"`
	NextEpoch uint64    `json:"next_epoch"`
	Grants    []Grant   `json:"grants,omitempty"`
	Builds    []Build   `json:"builds,omitempty"`
	Requests  []Request `json:"requests,omitempty"`
}

func (s *Space) nextEpoch() uint64 {
	s.NextEpoch++
	return s.NextEpoch
}

// Encode 返回可持久化的空间状态。
func (s *Space) Encode() ([]byte, error) {
	return json.Marshal(s)
}

// Decode 严格读取空间状态：拒绝未知字段、尾部数据以及重复或残缺的标识。
func Decode(raw []byte) (*Space, error) {
	var s Space
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrCorrupt, err)
	}
	if dec.More() {
		return nil, fmt.Errorf("%w: trailing data", ErrCorrupt)
	}
	if err := s.Validate(); err != nil {
		return nil, err
	}
	return &s, nil
}

// Validate 检查状态内的标识和键是否完整且唯一。Decode 会调用；
// 宿主自行反序列化时应在使用状态前调用，失败即拒绝继续。
func (s *Space) Validate() error {
	grants := make([]grantKey, 0, len(s.Grants))
	for _, g := range s.Grants {
		if !validID(g.PersonID) || !validID(g.ProjectID) || !validID(g.Role) || !validKinds(g.Kinds) || !validEpoch(g.Epoch, s.NextEpoch) {
			return fmt.Errorf("%w: grant", ErrCorrupt)
		}
		grants = append(grants, g.key())
	}
	if err := unique("grant", grants); err != nil {
		return err
	}
	tasks := make([]string, 0, len(s.Builds))
	for _, b := range s.Builds {
		if !b.TaskBinding.valid() || !b.Artifact.valid() {
			return fmt.Errorf("%w: build", ErrCorrupt)
		}
		tasks = append(tasks, b.TaskID)
	}
	if err := unique("build", tasks); err != nil {
		return err
	}
	ids := make([]string, 0, len(s.Requests))
	for _, r := range s.Requests {
		if !validID(r.ID) || !validID(r.Role) || !validID(r.Subject) || !r.Kind.Known() || !r.TaskBinding.valid() ||
			!r.Build.valid() || !validEpoch(r.GrantEpoch, s.NextEpoch) || r.ExpiresAt.IsZero() ||
			!r.Status.stored() || (r.Status == StatusCompleted) != (r.Evidence != nil) {
			return fmt.Errorf("%w: request", ErrCorrupt)
		}
		ids = append(ids, r.ID)
		for _, al := range r.Aliases {
			if !validID(al.InviteID) || !validDigest(al.Digest) {
				return fmt.Errorf("%w: request alias", ErrCorrupt)
			}
			ids = append(ids, al.InviteID)
		}
	}
	return unique("request or merged invite", ids)
}

func unique[K comparable](kind string, keys []K) error {
	seen := make(map[K]struct{}, len(keys))
	for _, k := range keys {
		if _, dup := seen[k]; dup {
			return fmt.Errorf("%w: duplicate %s", ErrCorrupt, kind)
		}
		seen[k] = struct{}{}
	}
	return nil
}

func validEpoch(epoch, next uint64) bool {
	return epoch > 0 && epoch <= next
}

// validID 沿用任务内核的命令号规则：字母或数字开头，其后可含 . _ : -，最长 128 字节。
func validID(s string) bool {
	if s == "" || len(s) > maxIDLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case i > 0 && (c == '.' || c == '_' || c == ':' || c == '-'):
		default:
			return false
		}
	}
	return true
}

// validDigest 只接受小写的 SHA-256 十六进制摘要，避免同一摘要有多种写法。
func validDigest(s string) bool {
	if len(s) != sha256.Size*2 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// validText 限制自由文本的长度，并拒绝换行、制表以外的控制字符。
func validText(s string, max int) bool {
	if !utf8.ValidString(s) || utf8.RuneCountInString(s) > max {
		return false
	}
	for _, r := range s {
		if r < 0x20 && r != '\n' && r != '\t' {
			return false
		}
	}
	return true
}

// digest 对逐段内容取摘要，每段带字节长度，拼接后不会得到相同输入。
func digest(parts ...any) string {
	h := sha256.New()
	var ln [8]byte
	for _, p := range parts {
		b, err := json.Marshal(p)
		if err != nil {
			panic("person: marshal digest part: " + err.Error())
		}
		binary.BigEndian.PutUint64(ln[:], uint64(len(b)))
		h.Write(ln[:])
		h.Write(b)
	}
	return hex.EncodeToString(h.Sum(nil))
}
