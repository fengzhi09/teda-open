package backend

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"teda/internal/privatepath"
	"teda/internal/uiprotocol"
)

// 旧版严格解码正文，且会重写整份目标账本。时间只作为同目录的可选索引，
// 不能因索引缺失、损坏或权限异常阻断正文。索引不存原文、路径或用户标识。
type messageTimes map[string]string

func messageTimeKey(parts ...any) string {
	raw, _ := json.Marshal(parts)
	return shortHash("", string(raw), 32)
}

func validMessageTime(value string) bool {
	t, err := time.Parse(time.RFC3339Nano, value)
	return err == nil && !t.IsZero() && t.UTC().Format(time.RFC3339Nano) == value
}

// 使用与正文一致的原子写和 2 MiB 读取上限。目录、文件都须私有且不是链接。
func timeIndexSafe(path string, create bool) bool {
	dir := filepath.Dir(path)
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || !privatepath.Owned(dir, info) {
		return false
	}
	info, err = os.Lstat(path)
	if os.IsNotExist(err) {
		return create
	}
	return err == nil && info.Mode().IsRegular() && privatepath.Owned(path, info)
}

func readMessageTimes(main string) messageTimes {
	path := main + ".times"
	if !timeIndexSafe(path, false) {
		return nil
	}
	raw, err := readChatHistoryBytes(path)
	var times messageTimes
	if err != nil || uiprotocol.DecodeStrict(raw, &times) != nil {
		return nil
	}
	return times
}

func (times messageTimes) restore(key string, value *string) {
	if t := times[key]; t != "" && validMessageTime(t) {
		*value = t
	}
}

func (times messageTimes) detach(key string, value *string) {
	if *value != "" && validMessageTime(*value) {
		times[key] = *value
	}
	*value = ""
}

// 必须先提交正文。崩溃或空间不足时，仍可用旧索引核对没有改变的消息。
func (times messageTimes) save(main string) {
	path := main + ".times"
	if !timeIndexSafe(path, true) {
		return
	}
	if len(times) == 0 {
		_ = os.Remove(path)
		return
	}
	raw, err := json.Marshal(times)
	if err == nil && len(raw) <= chatHistoryMaxFileBytes {
		_ = writeChatHistoryAtomic(filepath.Dir(path), filepath.Base(path), raw)
	}
}

func (r chatHistoryRecord) visitTimes(partition string, visit func(string, *string)) {
	for i := range r.Entries {
		e := &r.Entries[i]
		key := messageTimeKey(filepath.Base(partition), r.ConversationRef, r.AgentRef, e.Seq, e.Kind, e.PlanningAction, e.Text)
		visit(key, &e.CreatedAt)
	}
}

func visitGoalTimes(main string, turns []goalTurnRecord, visit func(string, *string)) {
	scope := filepath.Base(filepath.Dir(main))
	for i := range turns {
		r := &turns[i]
		key := messageTimeKey(scope, filepath.Base(main), r.Instance, r.Scope, r.Sequence, r.CommandID, r.GoalRevision, r.Digest, r.SenderKind, r.FromAgentRef, r.ToAgentRef, r.Input)
		visit(key, &r.InputAt)
		if r.Reply != "" {
			visit(messageTimeKey(key, "reply", r.Reply), &r.ReplyAt)
		} else {
			r.ReplyAt = ""
		}
	}
}
