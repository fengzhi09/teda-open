package backend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"teda/internal/collab/channel"
	"teda/internal/collab/ledger"
)

// receiveChannelLedger 在一次串行 Update 内接收频道消息：每次（含重放）都重新
// 认证来源、请求范围与绑定的当前有效性，再由 Inbox 去重，仅新消息调用 apply（T305）。
// 出错时不产生回执，原记录由 updateChannelLedger 回滚保留。
func receiveChannelLedger(ctx context.Context, store *ledger.Store, spaceID string, incoming channel.Incoming, authorize channelLedgerAuthorize, apply channelLedgerApplyReply) (channel.Receipt, bool, error) {
	if apply == nil {
		return channel.Receipt{}, false, errors.New("channel ledger reply requires apply")
	}
	var (
		receipt channel.Receipt
		fresh   bool
	)
	err := updateChannelLedger(ctx, store, spaceID, authorize, func(current json.RawMessage, state *channelLedgerState, access channelLedgerAccess) (json.RawMessage, error) {
		if incoming.Message.Source != access.Binding {
			return nil, fmt.Errorf("%w: message source is not the authorized binding", channel.ErrIdentity)
		}
		if incoming.Request.Task != access.Task || incoming.Request.Scope != access.Scope || incoming.Request.RequestID != access.RequestID {
			return nil, fmt.Errorf("%w: message request is not the authorized request", channel.ErrScope)
		}
		self, err := state.Registry.Resolve(access.Binding, access.Scope)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", channel.ErrIdentity, err)
		}
		if self != access.PersonID {
			return nil, fmt.Errorf("%w: binding no longer resolves to the requester", channel.ErrIdentity)
		}
		receipt, fresh, err = state.Inbox.Receive(state.Registry, incoming, func(personID string) (channel.Disposition, error) {
			var disp channel.Disposition
			if personID != self {
				return disp, fmt.Errorf("%w: inbox resolved another person", channel.ErrIdentity)
			}
			var root map[string]json.RawMessage
			if len(current) > 0 {
				if err := json.Unmarshal(current, &root); err != nil {
					return disp, fmt.Errorf("decode collab record: %w", err)
				}
			}
			cur, ok := root["person"]
			if ok && !channelPersonObject(cur) {
				return disp, fmt.Errorf("person field is not a JSON object")
			}
			nextPerson, disp, err := apply(cur, personID)
			if err != nil {
				return disp, err
			}
			switch disp {
			case channel.DispositionConflict, channel.DispositionDuplicate, channel.DispositionArchived:
				if nextPerson != nil {
					return disp, fmt.Errorf("%w: %v reply must not write person", channel.ErrConflict, disp)
				}
			}
			if nextPerson != nil {
				if !channelPersonObject(nextPerson) {
					return disp, fmt.Errorf("person reply must be a JSON object")
				}
				if current, err = mergeCollabSnapshot(current, "person", nextPerson); err != nil {
					return disp, err
				}
			}
			return disp, nil
		})
		if err != nil {
			return nil, err
		}
		return current, nil
	})
	if err != nil {
		return channel.Receipt{}, false, err
	}
	return receipt, fresh, nil
}

// channelPersonObject 判断 raw 是否为 JSON 对象（null 不算）。
func channelPersonObject(raw json.RawMessage) bool {
	var obj map[string]json.RawMessage
	return json.Unmarshal(raw, &obj) == nil && obj != nil
}
