// Package channel 保存受信宿主串行事务内的渠道身份、提醒和回执子状态。
// 入参只来自宿主或其认证适配器，不得直接暴露给模型；本包不执行网络 I/O。
package channel

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

var (
	// ErrIdentity 表示入口、本人或代次无效，以及绑定授权失败。
	ErrIdentity = errors.New("channel: identity")
	// ErrScope 表示空间、工程或角色范围不匹配。
	ErrScope = errors.New("channel: scope")
	// ErrConflict 表示当前状态与请求冲突，原记录不会被覆盖。
	ErrConflict = errors.New("channel: conflict")
)

const maxKeyLen = 128

// Entry 是受信适配器认证出的渠道实例和账号，不含账号凭据。
type Entry struct {
	Instance string `json:"instance"`
	Account  string `json:"account"`
}

// BindingRef 是入口及其绑定代次，由宿主从认证结果取得。
// SpaceID 是签发它的空间；Resolve 和 Revoke 只接受本空间的引用。
type BindingRef struct {
	SpaceID    string `json:"spaceID"`
	Entry      Entry  `json:"entry"`
	Generation uint64 `json:"generation"`
}

// Scope 是一个工程内的角色范围。
type Scope struct {
	ProjectID string `json:"projectID"`
	Role      string `json:"role"`
}

// AccountBinding 是单账号当前或最近一次绑定的持久化记录。
type AccountBinding struct {
	Entry      Entry  `json:"entry"`
	PersonID   string `json:"personID"`
	Scope      Scope  `json:"scope"`
	Generation uint64 `json:"generation"`
	Revoked    bool   `json:"revoked"`
}

// Registry 固定一个空间的账号绑定。宿主须串行访问并与其他子状态原子保存。
type Registry struct {
	SpaceID  string                    `json:"spaceID"`
	Accounts map[string]AccountBinding `json:"accounts"`
}

// NewRegistry 创建空空间；spaceID 必须是非空不透明键。
func NewRegistry(spaceID string) (*Registry, error) {
	if err := validateSpace(spaceID); err != nil {
		return nil, err
	}
	return &Registry{
		SpaceID:  spaceID,
		Accounts: make(map[string]AccountBinding),
	}, nil
}

// Bind 登记或重试绑定。entry、personID 和 scope 均来自受信宿主。
// 活跃绑定同参返回原代次；撤销后重绑返回递增代次。返回的引用带本空间的 SpaceID。
func (r *Registry) Bind(entry Entry, personID string, scope Scope) (BindingRef, error) {
	if err := r.checkSpace(); err != nil {
		return BindingRef{}, err
	}
	if err := validateEntry(entry); err != nil {
		return BindingRef{}, err
	}
	if err := validateScope(scope); err != nil {
		return BindingRef{}, err
	}
	if !validKey(personID) {
		return BindingRef{}, fmt.Errorf("%w: invalid person key", ErrIdentity)
	}

	key := entryKey(entry)
	current, exists := r.Accounts[key]
	if exists && current.Entry != entry {
		return BindingRef{}, fmt.Errorf("%w: inconsistent account key", ErrConflict)
	}
	if exists && !current.Revoked {
		if current.PersonID == personID && current.Scope == scope {
			return BindingRef{SpaceID: r.SpaceID, Entry: entry, Generation: current.Generation}, nil
		}
		return BindingRef{}, fmt.Errorf("%w: account already has a different active binding", ErrConflict)
	}

	generation := uint64(1)
	if exists {
		if current.Generation == ^uint64(0) {
			return BindingRef{}, fmt.Errorf("%w: binding generation exhausted", ErrConflict)
		}
		generation = current.Generation + 1
	}
	if r.Accounts == nil {
		r.Accounts = make(map[string]AccountBinding)
	}
	r.Accounts[key] = AccountBinding{
		Entry:      entry,
		PersonID:   personID,
		Scope:      scope,
		Generation: generation,
	}
	return BindingRef{SpaceID: r.SpaceID, Entry: entry, Generation: generation}, nil
}

// Resolve 用适配器认证出的入口和代次取得本人，并核对请求角色。
// revoked 或旧代次不能授权；调用方不得以模型提供的值构造认证结果。
// ref.SpaceID 与 r.SpaceID 不同时在查表前返回 ErrScope。
func (r *Registry) Resolve(ref BindingRef, scope Scope) (string, error) {
	if err := r.checkSpace(); err != nil {
		return "", err
	}
	if err := validateBindingRef(ref); err != nil {
		return "", err
	}
	if ref.SpaceID != r.SpaceID {
		return "", fmt.Errorf("%w: binding ref belongs to a different space", ErrScope)
	}
	if err := validateScope(scope); err != nil {
		return "", err
	}

	current, exists := r.Accounts[entryKey(ref.Entry)]
	if !exists || current.Entry != ref.Entry || current.Generation != ref.Generation || current.Revoked {
		return "", fmt.Errorf("%w: binding is stale or revoked", ErrIdentity)
	}
	if current.Scope != scope {
		return "", fmt.Errorf("%w: project role does not match binding", ErrScope)
	}
	return current.PersonID, nil
}

// Revoke 撤销确切代次。旧代次撤销失败；同代重复撤销无副作用。
// ref.SpaceID 与 r.SpaceID 不同时在查表前返回 ErrScope。
func (r *Registry) Revoke(ref BindingRef) error {
	if err := r.checkSpace(); err != nil {
		return err
	}
	if err := validateBindingRef(ref); err != nil {
		return err
	}
	if ref.SpaceID != r.SpaceID {
		return fmt.Errorf("%w: binding ref belongs to a different space", ErrScope)
	}

	key := entryKey(ref.Entry)
	current, exists := r.Accounts[key]
	if !exists || current.Entry != ref.Entry || current.Generation != ref.Generation {
		return fmt.Errorf("%w: binding generation does not match", ErrConflict)
	}
	if current.Revoked {
		return nil
	}
	current.Revoked = true
	r.Accounts[key] = current
	return nil
}

func (r *Registry) checkSpace() error {
	if r == nil {
		return fmt.Errorf("%w: nil registry", ErrScope)
	}
	return validateSpace(r.SpaceID)
}

func validateSpace(spaceID string) error {
	if !validKey(spaceID) {
		return fmt.Errorf("%w: invalid space key", ErrScope)
	}
	return nil
}

func validateEntry(entry Entry) error {
	if !validKey(entry.Instance) || !validKey(entry.Account) {
		return fmt.Errorf("%w: invalid channel entry", ErrIdentity)
	}
	return nil
}

func validateBindingRef(ref BindingRef) error {
	if err := validateEntry(ref.Entry); err != nil {
		return err
	}
	if ref.Generation == 0 {
		return fmt.Errorf("%w: zero binding generation", ErrIdentity)
	}
	if err := validateSpace(ref.SpaceID); err != nil {
		return err
	}
	return nil
}

func validateScope(scope Scope) error {
	if !validKey(scope.ProjectID) || !validKey(scope.Role) {
		return fmt.Errorf("%w: invalid project role scope", ErrScope)
	}
	return nil
}

// validKey 要求键非空、非纯空白、不超过 maxKeyLen 字节，且为不含控制字符的合法 UTF-8。
func validKey(value string) bool {
	if value == "" || strings.TrimSpace(value) == "" || len(value) > maxKeyLen {
		return false
	}
	if !utf8.ValidString(value) {
		return false
	}
	for _, r := range value {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// entryKey 使用规范 JSON，避免以分隔符拼接实例和账号产生歧义。
// 调用前各字段须已通过 validKey：encoding/json 会把畸形 UTF-8 逐字节换成 U+FFFD，
// 否则不同账号会折叠成同一个键。
func entryKey(entry Entry) string {
	data, err := json.Marshal(entry)
	if err != nil {
		panic(err)
	}
	return string(data)
}
