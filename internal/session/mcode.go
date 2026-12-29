package session

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
)

// McodeToolCall 是一条经过类型校验的工具调用。
// Status 一律为 Unknown：本机没有确认 tool_call_status 的枚举值域，不猜 0 代表成功。
type McodeToolCall struct {
	Name   string
	ID     string
	Args   string
	Result string
}

// McodeMessage 是一条 mcode API 消息中允许进入快照的字段。
// thinking_content、thinking_duration_ms、raw_json 不在结构内，因此不可能进入快照。
type McodeMessage struct {
	MsgID        string
	TurnID       string
	Role         string
	Content      string
	Source       string
	FinishReason string
	Timestamp    int64
	Tools        []McodeToolCall
	ToolStatus   []string
}

// McodeMeta 是打开前核对过的会话元数据。
type McodeMeta struct {
	SessionID    string
	WorkspaceDir string
	Title        string
}

type rawMcodeTool struct {
	Name      string          `json:"tool_name"`
	ID        string          `json:"tool_call_id"`
	Args      json.RawMessage `json:"tool_call_args"`
	Result    json.RawMessage `json:"tool_call_result_data"`
	StatusRaw json.RawMessage `json:"tool_call_status"`
}

type rawMcodeMessage struct {
	MsgID        string         `json:"msg_id"`
	TurnID       string         `json:"turn_id"`
	Role         string         `json:"role"`
	Content      string         `json:"msg_content"`
	Source       string         `json:"source"`
	FinishReason string         `json:"finish_reason"`
	Timestamp    int64          `json:"timestamp"`
	Tools        []rawMcodeTool `json:"tool_calls"`
}

// DecodeMcodeMessages 只解析允许的字段；敏感字段在类型层面不存在。
// 工具参数与结果只接受字符串或 JSON 对象，其余类型记录为类型缺口。
func DecodeMcodeMessages(raw []byte) ([]McodeMessage, []string, error) {
	var payload struct {
		Messages []rawMcodeMessage `json:"messages"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, nil, fmt.Errorf("mcode 消息不是合法 JSON：%w", err)
	}
	gaps := []string{}
	out := make([]McodeMessage, 0, len(payload.Messages))
	for i, item := range payload.Messages {
		msg := McodeMessage{
			MsgID:        item.MsgID,
			TurnID:       item.TurnID,
			Role:         item.Role,
			Content:      item.Content,
			Source:       item.Source,
			FinishReason: item.FinishReason,
			Timestamp:    item.Timestamp,
		}
		for _, tool := range item.Tools {
			call := McodeToolCall{Name: tool.Name, ID: tool.ID}
			args, ok := scalarOrObject(tool.Args)
			if !ok {
				gaps = append(gaps, fmt.Sprintf("第 %d 条消息的工具 %s 参数类型未确认，未保留", i+1, tool.Name))
			}
			call.Args = args
			result, ok := scalarOrObject(tool.Result)
			if !ok {
				gaps = append(gaps, fmt.Sprintf("第 %d 条消息的工具 %s 结果类型未确认，未保留", i+1, tool.Name))
			}
			call.Result = result
			msg.Tools = append(msg.Tools, call)
			msg.ToolStatus = append(msg.ToolStatus, string(tool.StatusRaw))
		}
		out = append(out, msg)
	}
	return out, gaps, nil
}

func scalarOrObject(raw json.RawMessage) (string, bool) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return "", true
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return text, true
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err == nil {
		encoded, err := json.Marshal(obj)
		if err != nil {
			return "", false
		}
		return string(encoded), true
	}
	return "", false
}

// FromMcodeMessages 把只读 API 消息映射为冻结快照。
// Line 表示本次冻结的 API 消息逻辑证据行，不是磁盘 JSONL 行。
func FromMcodeMessages(meta McodeMeta, msgs []McodeMessage, gaps []string) *Snapshot {
	snap := &Snapshot{
		Path:      "mcode://session/" + meta.SessionID,
		SessionID: meta.SessionID,
		CWD:       meta.WorkspaceDir,
		byLine:    []int32{-1},
	}
	turnOf := map[string]int{}
	turn := 0
	digest := sha256.New()
	line := 0
	add := func(ev Event) {
		line++
		snap.byLine = append(snap.byLine, -1)
		ev.Ref.Line = line
		ev.Ref.SnapshotID = snap.ID
		snap.Events = append(snap.Events, ev)
		snap.byLine[line] = int32(len(snap.Events) - 1)
		fmt.Fprintf(digest, "%d|%s|%s|%s|%s|%s\n", line, ev.Kind, ev.Name, ev.Summary, ev.Raw, ev.Ref.CallID)
	}
	for _, msg := range msgs {
		if msg.TurnID != "" {
			if id, ok := turnOf[msg.TurnID]; ok {
				turn = id
			} else {
				turn = len(turnOf) + 1
				turnOf[msg.TurnID] = turn
			}
		} else if turn == 0 {
			turn = 1
		}
		kind := Other
		switch msg.Role {
		case "user":
			kind = User
		case "assistant":
			kind = Assistant
		}
		content := mcodeSafe(msg.Content)
		add(Event{
			Ref:        EvidenceRef{Turn: turn, CallID: mcodeSafe(msg.MsgID)},
			Kind:       kind,
			Name:       mcodeSafe(msg.Role),
			Summary:    ClipText(content, MaxSummaryRunes),
			Raw:        mcodeTruncateRaw(content),
			SourceType: "mcode:" + mcodeSafe(msg.Source),
		})
		for _, tool := range msg.Tools {
			name, args := mcodeSafe(tool.Name), mcodeSafe(tool.Args)
			addTool := func(kind Kind, text, source string) {
				add(Event{
					Ref:        EvidenceRef{Turn: turn, CallID: mcodeSafe(tool.ID)},
					Kind:       kind,
					Name:       name,
					Summary:    ClipText(text, MaxSummaryRunes),
					Raw:        mcodeTruncateRaw(text),
					Status:     Unknown,
					SourceType: source,
				})
			}
			addTool(Call, args, "mcode:tool_call")
			if tool.Result != "" {
				addTool(Result, mcodeSafe(tool.Result), "mcode:tool_result")
			}
		}
	}
	snap.Lines = line
	snap.ID = "snap-" + hex.EncodeToString(digest.Sum(nil)[:10])
	for i := range snap.Events {
		snap.Events[i].Ref.SnapshotID = snap.ID
	}
	for _, gap := range gaps {
		snap.Gaps = append(snap.Gaps, Gap{Message: mcodeSafe(gap)})
	}
	snap.Gaps = append(snap.Gaps, Gap{Message: "本快照来自 mcode 只读 API 消息，行号是本次冻结的逻辑证据行，不是磁盘 JSONL 行"})
	snap.Gaps = append(snap.Gaps, Gap{Message: "工具调用状态枚举未确认，全部保留为 unknown，没有显式可核验退出码"})
	return snap
}

// mcodeSafe 是 mcode 数据进入统一快照的唯一文本边界：先做结构凭据遮蔽，再过滤终端控制序列。
// 与 Codex 解析路径的 SafeText(Redact(...)) 保持同一契约，下游语义摘录可以继续信任快照已遮蔽。
func mcodeSafe(text string) string {
	return SafeText(Redact(text))
}

func mcodeTruncateRaw(text string) string {
	if len(text) <= MaxRawBytes {
		return text
	}
	return text[:MaxRawBytes]
}
