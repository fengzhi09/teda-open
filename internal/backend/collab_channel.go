package backend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"teda/internal/collab/channel"
	"teda/internal/collab/ledger"
	"teda/internal/collab/person"
)

// channelLedgerAccess 是单个事务内已核验的身份与写入范围，只能由受信宿主经 authorize 回调给出。
type channelLedgerAccess struct {
	PersonID     string
	Binding      channel.BindingRef
	Scope        channel.Scope
	Task         person.TaskBinding
	RequestID    string
	RequestState person.Status
}

// channelLedgerAuthorize 从当前快照核验身份，给出本次事务允许的访问范围。
type channelLedgerAuthorize func(current json.RawMessage) (channelLedgerAccess, error)

// channelLedgerApplyReply 供收信路径回写 person 并给出处置；本文件不实现收信。
type channelLedgerApplyReply func(currentPerson json.RawMessage, personID string) (json.RawMessage, channel.Disposition, error)

// channelLedgerState 是快照中 channel 键的完整内容。
type channelLedgerState struct {
	Registry   *channel.Registry    `json:"registry"`
	Deliveries *channel.DeliveryLog `json:"deliveries"`
	Inbox      *channel.Inbox       `json:"inbox"`
}

// updateChannelLedger 在单个 Update 事务内核验身份并改写 channel 键：apply 只产出 person 侧下一版
// （空值沿用 current），channel 键由 state 序列化后合并，其余字段原样保留；事务失败时产出作废。
func updateChannelLedger(ctx context.Context, store *ledger.Store, spaceID string, authorize channelLedgerAuthorize, apply func(current json.RawMessage, state *channelLedgerState, access channelLedgerAccess) (json.RawMessage, error)) error {
	if store == nil || authorize == nil || apply == nil {
		return errors.New("channel ledger: store, authorize and apply are required")
	}
	return store.Update(ctx, func(current json.RawMessage) (json.RawMessage, error) {
		access, err := authorize(current)
		if err != nil {
			return nil, fmt.Errorf("channel ledger: authorize: %w", err)
		}
		if access.PersonID == "" || access.Binding.SpaceID != spaceID {
			return nil, fmt.Errorf("channel ledger: person %q with binding space %q is not allowed in space %q", access.PersonID, access.Binding.SpaceID, spaceID)
		}
		state, err := loadChannelLedgerState(current, spaceID)
		if err != nil {
			return nil, err
		}
		next, err := apply(current, state, access)
		if err != nil {
			return nil, err
		}
		if len(next) == 0 {
			next = current
		}
		if len(next) == 0 {
			next = json.RawMessage("{}")
		}
		raw, err := json.Marshal(state)
		if err != nil {
			return nil, fmt.Errorf("channel ledger: encode channel key: %w", err)
		}
		return mergeCollabSnapshot(next, "channel", raw)
	})
}

// loadChannelLedgerState 解出 channel 键：缺键按 spaceID 新建，读出的对象必须非空且属于同一 space。
func loadChannelLedgerState(current json.RawMessage, spaceID string) (*channelLedgerState, error) {
	state := &channelLedgerState{}
	if len(current) > 0 {
		var snapshot map[string]json.RawMessage
		if err := json.Unmarshal(current, &snapshot); err != nil {
			return nil, fmt.Errorf("channel ledger: decode snapshot: %w", err)
		}
		if raw, ok := snapshot["channel"]; ok {
			if err := json.Unmarshal(raw, state); err != nil {
				return nil, fmt.Errorf("channel ledger: decode channel key: %w", err)
			}
			if state.Registry == nil || state.Deliveries == nil || state.Inbox == nil {
				return nil, errors.New("channel ledger: registry, deliveries and inbox must all be present")
			}
			if state.Registry.SpaceID != spaceID || state.Deliveries.SpaceID != spaceID || state.Inbox.SpaceID != spaceID {
				return nil, fmt.Errorf("channel ledger: channel key does not belong to space %q", spaceID)
			}
			return state, nil
		}
	}
	registry, err := channel.NewRegistry(spaceID)
	if err != nil {
		return nil, fmt.Errorf("channel ledger: new registry: %w", err)
	}
	deliveries, err := channel.NewDeliveryLog(spaceID)
	if err != nil {
		return nil, fmt.Errorf("channel ledger: new delivery log: %w", err)
	}
	inbox, err := channel.NewInbox(spaceID)
	if err != nil {
		return nil, fmt.Errorf("channel ledger: new inbox: %w", err)
	}
	return &channelLedgerState{Registry: registry, Deliveries: deliveries, Inbox: inbox}, nil
}

// bindChannelLedger 把条目登记到本人名下；非零代次表示改绑既有登记，须先核对现持有人是本人。
func bindChannelLedger(ctx context.Context, store *ledger.Store, spaceID string, authorize channelLedgerAuthorize) (channel.BindingRef, error) {
	var bound channel.BindingRef
	err := updateChannelLedger(ctx, store, spaceID, authorize, func(current json.RawMessage, state *channelLedgerState, access channelLedgerAccess) (json.RawMessage, error) {
		if access.Binding.Generation != 0 {
			if err := requireChannelHolder(state.Registry, access, access.Binding); err != nil {
				return nil, err
			}
		}
		ref, err := state.Registry.Bind(access.Binding.Entry, access.PersonID, access.Scope)
		if err != nil {
			return nil, fmt.Errorf("channel ledger: bind entry: %w", err)
		}
		bound = ref
		return current, nil
	})
	if err != nil {
		return channel.BindingRef{}, err
	}
	return bound, nil
}

// enqueueChannelLedger 为待办通知登记送达；只改 channel 键，不写 person，也不唤醒。
func enqueueChannelLedger(ctx context.Context, store *ledger.Store, spaceID, notificationID string, authorize channelLedgerAuthorize) (channel.Delivery, bool, error) {
	var (
		delivery channel.Delivery
		queued   bool
	)
	err := updateChannelLedger(ctx, store, spaceID, authorize, func(current json.RawMessage, state *channelLedgerState, access channelLedgerAccess) (json.RawMessage, error) {
		if access.RequestState != person.StatusPending && access.RequestState != person.StatusAccepted {
			return nil, fmt.Errorf("channel ledger: notification %q is %v, only Pending or Accepted notifications can be delivered", notificationID, access.RequestState)
		}
		request := channel.DeliveryRequest{
			NotificationID:   notificationID,
			Target:           access.Binding,
			Task:             access.Task,
			Scope:            access.Scope,
			RequestID:        access.RequestID,
			ExpectedPersonID: access.PersonID,
		}
		enqueued, ok, err := state.Deliveries.Enqueue(state.Registry, request, true)
		if err != nil {
			return nil, fmt.Errorf("channel ledger: enqueue delivery: %w", err)
		}
		delivery, queued = enqueued, ok
		return current, nil
	})
	if err != nil {
		return channel.Delivery{}, false, err
	}
	return delivery, queued, nil
}

// reconcileChannelLedger 用适配器的送达报告核对原登记；只有原本地观察能由适配器递交。
func reconcileChannelLedger(ctx context.Context, store *ledger.Store, spaceID string, report channel.DeliveryReport, authorize channelLedgerAuthorize) (channel.Delivery, bool, error) {
	var (
		delivery channel.Delivery
		changed  bool
	)
	err := updateChannelLedger(ctx, store, spaceID, authorize, func(current json.RawMessage, state *channelLedgerState, access channelLedgerAccess) (json.RawMessage, error) {
		registered, ok := state.Deliveries.Deliveries[report.NotificationID]
		if !ok || registered.Request.NotificationID != report.NotificationID {
			return nil, fmt.Errorf("channel ledger: delivery of notification %q is not registered", report.NotificationID)
		}
		original := registered.Request
		// 授权范围与报告都必须与原登记一致。
		if report.Target != access.Binding || report.Target != original.Target || access.Task != original.Task ||
			access.Scope != original.Scope || access.RequestID != original.RequestID ||
			access.PersonID != original.ExpectedPersonID {
			return nil, fmt.Errorf("channel ledger: delivery of notification %q does not match its registration", report.NotificationID)
		}
		if err := requireChannelHolder(state.Registry, access, report.Target); err != nil {
			return nil, err
		}
		reconciled, ok, err := state.Deliveries.Reconcile(report)
		if err != nil {
			return nil, fmt.Errorf("channel ledger: reconcile delivery: %w", err)
		}
		delivery, changed = reconciled, ok
		return current, nil
	})
	if err != nil {
		return channel.Delivery{}, false, err
	}
	return delivery, changed, nil
}

// requireChannelHolder 确认 ref 在授权 scope 下当前仍由本人持有。
func requireChannelHolder(registry *channel.Registry, access channelLedgerAccess, ref channel.BindingRef) error {
	holder, err := registry.Resolve(ref, access.Scope)
	if err != nil {
		return fmt.Errorf("channel ledger: resolve binding: %w", err)
	}
	if holder != access.PersonID {
		return errors.New("channel ledger: binding is held by another person")
	}
	return nil
}
