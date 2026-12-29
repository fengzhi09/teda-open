package backend

import (
	"encoding/json"
	"fmt"

	"teda/internal/collab/channel"
	"teda/internal/collab/person"
)

type channelReminder struct {
	RequestID string
	Text      string
}

// projectChannelReminder 只读 current，不修改原快照。
func projectChannelReminder(current json.RawMessage, access channelLedgerAccess) (channelReminder, bool, error) {
	var snapshot struct {
		Channel *struct {
			Registry *channel.Registry `json:"registry"`
		} `json:"channel"`
	}
	if err := json.Unmarshal(current, &snapshot); err != nil {
		return channelReminder{}, false, err
	}
	if snapshot.Channel == nil || snapshot.Channel.Registry == nil {
		return channelReminder{}, false, nil
	}
	registry := snapshot.Channel.Registry
	if registry.SpaceID != access.Binding.SpaceID {
		return channelReminder{}, false, fmt.Errorf("channel registry space %q does not match binding space %q", registry.SpaceID, access.Binding.SpaceID)
	}
	task := access.Task
	complete := task.SpaceID != "" && task.ProjectID != "" && task.GoalID != "" && task.TaskID != ""
	active := access.RequestState == person.StatusPending || access.RequestState == person.StatusAccepted
	if !complete || !active || access.Binding.SpaceID != task.SpaceID || access.Scope.ProjectID != task.ProjectID || access.RequestID == "" {
		return channelReminder{}, false, nil
	}
	personID, err := registry.Resolve(access.Binding, access.Scope)
	if err != nil || personID != access.PersonID {
		return channelReminder{}, false, nil
	}
	return channelReminder{RequestID: access.RequestID, Text: "请在原任务查看待办"}, true, nil
}
