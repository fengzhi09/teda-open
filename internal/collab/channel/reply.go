package channel

import (
	"encoding/json"
	"errors"
	"fmt"

	"teda/internal/collab/person"
)

// Disposition 是受信回调返回的最小业务终态，可直接持久化。
type Disposition string

const (
	DispositionApplied   Disposition = "applied"   // 首次有效提交并推进。
	DispositionDuplicate Disposition = "duplicate" // 语义重复，不推进。
	DispositionConflict  Disposition = "conflict"  // 冲突，不覆盖原任务。
	DispositionArchived  Disposition = "archived"  // 已失效，只归档。
	DispositionRejected  Disposition = "rejected"  // 拒绝，终态。
)

// MessageRef 是适配器给出的入口、认证代次和消息号，不含消息正文。
type MessageRef struct {
	Source    BindingRef `json:"source"`
	MessageID string     `json:"messageID"`
}

// RequestRef 是宿主绑定的原任务、角色、请求号及标准化正文的不透明指纹。
// 包内不保存 Answer、Evidence 或 Principal 正文。
type RequestRef struct {
	Task        person.TaskBinding `json:"task"`
	Scope       Scope              `json:"scope"`
	RequestID   string             `json:"requestID"`
	Fingerprint string             `json:"fingerprint"`
}

// Receipt 是可持久化的消息回执；fresh 与否由 Receive 另行返回。
type Receipt struct {
	Message     MessageRef  `json:"message"`
	Request     RequestRef  `json:"request"`
	Disposition Disposition `json:"disposition"`
}

// Inbox 固定一个空间的入站消息。宿主须串行访问并原子保存。
type Inbox struct {
	SpaceID  string             `json:"spaceID"`
	Messages map[string]Receipt `json:"messages"`
}

// NewInbox 创建空收件状态；spaceID 必须是非空不透明键。
func NewInbox(spaceID string) (*Inbox, error) {
	if err := validateSpace(spaceID); err != nil {
		return nil, err
	}
	return &Inbox{
		SpaceID:  spaceID,
		Messages: make(map[string]Receipt),
	}, nil
}

// Receive 处理一条受信宿主转交的消息，每次都先重新检查绑定授权。
// callback 只供宿主同步调用 T305，不得混合外发或持久化副作用；调用方须在
// 同一串行事务中提交两包状态。错误不写入回执，保留重试机会。
// 若 callback 返回错误或无效枚举，宿主事务须回滚 callback 已产生的领域状态。
// fresh 只表示首次形成业务终态；安排唤醒还必须检查 DispositionApplied。
func (i *Inbox) Receive(r *Registry, in Incoming, callback func(personID string) (Disposition, error)) (Receipt, bool, error) {
	if i == nil {
		return Receipt{}, false, fmt.Errorf("%w: nil inbox", ErrScope)
	}
	if err := validateSpace(i.SpaceID); err != nil {
		return Receipt{}, false, err
	}
	if err := validateIncoming(i.SpaceID, in); err != nil {
		return Receipt{}, false, err
	}
	if r == nil || r.SpaceID != i.SpaceID {
		return Receipt{}, false, fmt.Errorf("%w: registry space does not match inbox", ErrScope)
	}

	personID, err := r.Resolve(in.Message.Source, in.Request.Scope)
	if err != nil {
		return Receipt{}, false, err
	}
	key := messageKey(in.Message)
	existing, exists := i.Messages[key]
	if exists {
		if existing.Message != in.Message || existing.Request != in.Request {
			return Receipt{}, false, fmt.Errorf("%w: message key already has a different request", ErrConflict)
		}
		return existing, false, nil
	}
	if callback == nil {
		return Receipt{}, false, errors.New("channel: trusted callback is required")
	}

	disposition, err := callback(personID)
	if err != nil {
		return Receipt{}, false, fmt.Errorf("channel: trusted callback failed: %w", err)
	}
	if !validDisposition(disposition) {
		return Receipt{}, false, errors.New("channel: trusted callback returned an invalid disposition")
	}
	// 回调及结果校验成功后才初始化收件表，失败时保持原状态。
	if i.Messages == nil {
		i.Messages = make(map[string]Receipt)
	}
	receipt := Receipt{
		Message:     in.Message,
		Request:     in.Request,
		Disposition: disposition,
	}
	i.Messages[key] = receipt
	return receipt, true, nil
}

// Incoming 由宿主从适配器及原请求绑定生成；不得由回执报文或模型工具构造。
type Incoming struct {
	Message MessageRef `json:"message"`
	Request RequestRef `json:"request"`
}

func validateIncoming(spaceID string, in Incoming) error {
	if err := validateBindingRef(in.Message.Source); err != nil {
		return err
	}
	if !validKey(in.Message.MessageID) || !validKey(in.Request.RequestID) || !validKey(in.Request.Fingerprint) {
		return fmt.Errorf("%w: invalid message reference", ErrIdentity)
	}
	if err := validateScope(in.Request.Scope); err != nil {
		return err
	}
	if in.Request.Task.SpaceID != spaceID {
		return fmt.Errorf("%w: task space does not match inbox", ErrScope)
	}
	if !validKey(in.Request.Task.ProjectID) || !validKey(in.Request.Task.TaskID) ||
		!validKey(in.Request.Task.GoalID) || in.Request.Task.GoalRevision == 0 {
		return fmt.Errorf("%w: invalid task reference", ErrScope)
	}
	if in.Request.Scope.ProjectID != in.Request.Task.ProjectID {
		return fmt.Errorf("%w: task project does not match role scope", ErrScope)
	}
	return nil
}

func validDisposition(disposition Disposition) bool {
	switch disposition {
	case DispositionApplied, DispositionDuplicate, DispositionConflict,
		DispositionArchived, DispositionRejected:
		return true
	default:
		return false
	}
}

// messageKey 只含实例、账号和消息号；代次留在记录中防止换代后复用旧消息。
func messageKey(ref MessageRef) string {
	data, err := json.Marshal(struct {
		Entry     Entry  `json:"entry"`
		MessageID string `json:"messageID"`
	}{Entry: ref.Source.Entry, MessageID: ref.MessageID})
	if err != nil {
		panic(err)
	}
	return string(data)
}
