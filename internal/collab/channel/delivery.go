package channel

import (
	"fmt"

	"teda/internal/collab/person"
)

// DeliveryStatus 是未知、已送达或确定失败三种状态。
type DeliveryStatus string

const (
	// DeliveryStatusUnknown 表示已登记但送达结果未知，不表示已经外发。
	DeliveryStatusUnknown DeliveryStatus = "unknown"
	DeliveryDelivered     DeliveryStatus = "delivered"
	DeliveryFailed        DeliveryStatus = "failed"
)

// DeliveryRequest 是宿主生成的固定提醒登记请求，没有自由通知载荷。
// Task、Scope 和 ExpectedPersonID 均由宿主绑定并核对；Target 来自受信适配器。
type DeliveryRequest struct {
	NotificationID   string             `json:"notificationID"`
	Target           BindingRef         `json:"target"`
	Task             person.TaskBinding `json:"task"`
	Scope            Scope              `json:"scope"`
	RequestID        string             `json:"requestID"`
	ExpectedPersonID string             `json:"expectedPersonID"`
}

// Delivery 是可持久化的提醒及其对账结果，不含通知正文。
type Delivery struct {
	Request DeliveryRequest `json:"request"`
	Status  DeliveryStatus  `json:"status"`
	Receipt string          `json:"receipt,omitempty"`
}

// DeliveryReport 是受信适配器从原登记入口取得的对账结果。
type DeliveryReport struct {
	NotificationID string         `json:"notificationID"`
	Target         BindingRef     `json:"target"`
	Status         DeliveryStatus `json:"status"`
	Receipt        string         `json:"receipt"`
}

// DeliveryLog 固定一个空间的通知号。宿主须串行访问并原子保存。
type DeliveryLog struct {
	SpaceID    string              `json:"spaceID"`
	Deliveries map[string]Delivery `json:"deliveries"`
}

// NewDeliveryLog 创建空投递日志；spaceID 必须是非空不透明键。
func NewDeliveryLog(spaceID string) (*DeliveryLog, error) {
	if err := validateSpace(spaceID); err != nil {
		return nil, err
	}
	return &DeliveryLog{
		SpaceID:    spaceID,
		Deliveries: make(map[string]Delivery),
	}, nil
}

// Enqueue 由受信宿主在确认 T305 尚待答及外发许可后调用。
// 宿主收到对应邀请冲突（T305 Invite 返回 ErrConflict）时须保留旧待办，不得登记新通知。
// authorized 为显式正向授权，false 不登记；集成方负责无授权时的本地待办。
// 仅 fresh 且状态未知时宿主才可尝试 I/O，且须先原子保存本记录。
func (l *DeliveryLog) Enqueue(r *Registry, req DeliveryRequest, authorized bool) (Delivery, bool, error) {
	if l == nil {
		return Delivery{}, false, fmt.Errorf("%w: nil delivery log", ErrScope)
	}
	if err := validateSpace(l.SpaceID); err != nil {
		return Delivery{}, false, err
	}
	if err := validateDeliveryRequest(l.SpaceID, req); err != nil {
		return Delivery{}, false, err
	}
	if !authorized {
		return Delivery{}, false, fmt.Errorf("%w: outbound delivery is not authorized", ErrIdentity)
	}
	if r == nil || r.SpaceID != l.SpaceID {
		return Delivery{}, false, fmt.Errorf("%w: registry space does not match delivery log", ErrScope)
	}

	personID, err := r.Resolve(req.Target, req.Scope)
	if err != nil {
		return Delivery{}, false, err
	}
	if personID != req.ExpectedPersonID {
		return Delivery{}, false, fmt.Errorf("%w: bound person does not match expected person", ErrIdentity)
	}
	existing, exists := l.Deliveries[req.NotificationID]
	if exists {
		if existing.Request != req {
			return Delivery{}, false, fmt.Errorf("%w: notification number is already bound to another request", ErrConflict)
		}
		return existing, false, nil
	}
	if l.Deliveries == nil {
		l.Deliveries = make(map[string]Delivery)
	}
	delivery := Delivery{Request: req, Status: DeliveryStatusUnknown}
	l.Deliveries[req.NotificationID] = delivery
	return delivery, true, nil
}

// Reconcile 只接受原登记入口和代次的终态对账，不要求绑定仍活跃。
// 相同终态且同一回执重报幂等；相同终态但回执不同或相反终态均返回冲突并保留原值。
func (l *DeliveryLog) Reconcile(report DeliveryReport) (Delivery, bool, error) {
	if l == nil {
		return Delivery{}, false, fmt.Errorf("%w: nil delivery log", ErrScope)
	}
	if err := validateSpace(l.SpaceID); err != nil {
		return Delivery{}, false, err
	}
	if !validKey(report.NotificationID) || !validKey(report.Receipt) {
		return Delivery{}, false, fmt.Errorf("%w: invalid reconciliation reference", ErrIdentity)
	}
	if err := validateBindingRef(report.Target); err != nil {
		return Delivery{}, false, err
	}
	if report.Target.SpaceID != l.SpaceID {
		return Delivery{}, false, fmt.Errorf("%w: delivery can only be reconciled within its registered space", ErrScope)
	}
	if report.Status != DeliveryDelivered && report.Status != DeliveryFailed {
		return Delivery{}, false, fmt.Errorf("%w: only a terminal delivery result can be reconciled", ErrConflict)
	}

	existing, exists := l.Deliveries[report.NotificationID]
	if !exists || existing.Request.NotificationID != report.NotificationID {
		return Delivery{}, false, fmt.Errorf("%w: unknown notification number", ErrConflict)
	}
	if existing.Request.Target != report.Target {
		return Delivery{}, false, fmt.Errorf("%w: delivery can only be reconciled from its registered entry", ErrConflict)
	}
	if existing.Status == DeliveryStatusUnknown {
		existing.Status = report.Status
		existing.Receipt = report.Receipt
		l.Deliveries[report.NotificationID] = existing
		return existing, true, nil
	}
	if existing.Status == report.Status {
		if existing.Receipt != report.Receipt {
			return existing, false, fmt.Errorf("%w: terminal delivery result is already bound to another receipt", ErrConflict)
		}
		return existing, false, nil
	}
	return existing, false, fmt.Errorf("%w: opposite terminal delivery result", ErrConflict)
}

func validateDeliveryRequest(spaceID string, req DeliveryRequest) error {
	if !validKey(req.NotificationID) || !validKey(req.RequestID) || !validKey(req.ExpectedPersonID) {
		return fmt.Errorf("%w: invalid delivery reference", ErrIdentity)
	}
	if err := validateBindingRef(req.Target); err != nil {
		return err
	}
	if err := validateScope(req.Scope); err != nil {
		return err
	}
	if req.Task.SpaceID != spaceID {
		return fmt.Errorf("%w: task space does not match delivery log", ErrScope)
	}
	if !validKey(req.Task.ProjectID) || !validKey(req.Task.TaskID) ||
		!validKey(req.Task.GoalID) || req.Task.GoalRevision == 0 {
		return fmt.Errorf("%w: invalid task reference", ErrScope)
	}
	if req.Scope.ProjectID != req.Task.ProjectID {
		return fmt.Errorf("%w: task project does not match role scope", ErrScope)
	}
	return nil
}
