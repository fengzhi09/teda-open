package runmodel

import (
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// UsageTokenKind 标明执行器报告的 Token 证据类型。只有 UsageTokenReceipt 是本次调用的可信回执，
// 可以计入实际用量；上下文窗口占用、窗口上限与事件计数都不是本次消耗，必须保持未知。
type UsageTokenKind string

const (
	// UsageTokenReceipt 是本次调用输入或输出的可信回执。
	UsageTokenReceipt UsageTokenKind = "receipt"
	// UsageTokenContext 是会话累计的上下文窗口占用，不是本次调用消耗。
	UsageTokenContext UsageTokenKind = "context_window"
	// UsageTokenWindow 是上下文窗口上限，不是本次调用消耗。
	UsageTokenWindow UsageTokenKind = "max_window"
	// UsageTokenUnknown 表示没有取得用量证据，Reason 必须说明缺项。
	UsageTokenUnknown UsageTokenKind = "unknown"
)

// Known 报告证据类型是否属于封闭集合。
func (k UsageTokenKind) Known() bool {
	return oneOf(k, UsageTokenReceipt, UsageTokenContext, UsageTokenWindow, UsageTokenUnknown)
}

// UsageTokens 是一侧（输入或输出）的用量证据。非回执证据的 Count 必须为 0，
// 上下文占用等数值另放在 UsageEvidence 的专用字段，绝不冒充本次消耗。
type UsageTokens struct {
	Kind   UsageTokenKind `json:"kind"`
	Count  int64          `json:"count"`
	Source string         `json:"source,omitempty"`
	Reason string         `json:"reason,omitempty"`
}

// ReceiptTokens 构造本次调用的可信回执用量；source 说明回执来源。
func ReceiptTokens(count int64, source string) UsageTokens {
	return UsageTokens{Kind: UsageTokenReceipt, Count: count, Source: source}
}

// UnknownUsageTokens 构造未知用量；reason 说明缺项。
func UnknownUsageTokens(reason string) UsageTokens {
	return UsageTokens{Kind: UsageTokenUnknown, Reason: reason}
}

// Validate 拒绝负用量、未知证据类型、缺失来源或缺失未知原因。
func (u UsageTokens) Validate() error {
	if u.Count < 0 {
		return fmt.Errorf("%w: usage count must not be negative", ErrInvalid)
	}
	if !validUsageLabel(u.Source, 256) || !validUsageLabel(u.Reason, 256) {
		return fmt.Errorf("%w: usage source or reason is invalid", ErrInvalid)
	}
	switch u.Kind {
	case UsageTokenReceipt:
		if strings.TrimSpace(u.Source) == "" || u.Reason != "" {
			return fmt.Errorf("%w: receipt usage requires a source and no reason", ErrInvalid)
		}
	case UsageTokenContext, UsageTokenWindow, UsageTokenUnknown:
		if u.Count != 0 || strings.TrimSpace(u.Reason) == "" {
			return fmt.Errorf("%w: non-receipt usage must keep count zero and state a reason", ErrInvalid)
		}
	default:
		return fmt.Errorf("%w: unknown usage token kind %q", ErrInvalid, u.Kind)
	}
	return nil
}

// UsageEvidence 是执行器对一次运行用量观察的规范化报告。
//
// Run 绑定运行，Phase 标明所属阶段（execute、plan、implement 等），Provider 与模型名只用于核算，
// 不切换实际模型。Input/Output 只有在 Kind 为 UsageTokenReceipt 时才可作为本次消耗；
// ContextTokens 与 WindowTokens 只描述会话上下文窗口，不参与计费。
// ReceiptID 是可选的稳定回执标识：同目标下相同 ReceiptID 幂等去重、载荷不同报错冲突，
// 不同 ReceiptID 即使数值相同也独立计量。ReceiptID 必须标识一份不可变回执；
// 数值会变化的会话累计快照不要复用同一 ReceiptID（否则按冲突处理），此时应省略 ReceiptID。
// Cumulative 为 true 表示这是会话累计证据，覆盖同一 Run+Phase 的先前证据，汇总时只计一次。
// SubagentSession 非空表示该证据归属本次运行下已证实的原生子运行会话，仍归同一目标核算；
// IncludedInParent 为 true 表示该子运行成本已被父运行汇总回执覆盖，避免同一目标重复计费。
// 证据不得包含密钥、提示词、模型输出正文、流式内容或私有路径。
type UsageEvidence struct {
	Run              RunID       `json:"run"`
	Phase            string      `json:"phase"`
	SubagentSession  string      `json:"subagentSession,omitempty"`
	IncludedInParent bool        `json:"includedInParent,omitempty"`
	ReceiptID        string      `json:"receiptId,omitempty"`
	Provider         string      `json:"provider,omitempty"`
	RequestedModel   string      `json:"requestedModel,omitempty"`
	ActualModel      string      `json:"actualModel,omitempty"`
	Input            UsageTokens `json:"input"`
	Output           UsageTokens `json:"output"`
	ContextTokens    *int64      `json:"contextTokens,omitempty"`
	WindowTokens     *int64      `json:"windowTokens,omitempty"`
	Cumulative       bool        `json:"cumulative,omitempty"`
	Source           string      `json:"source,omitempty"`
	At               time.Time   `json:"at"`
}

// Validate 校验运行、阶段、模型标签与两侧用量证据。
func (e UsageEvidence) Validate() error {
	if e.Run == "" {
		return fmt.Errorf("%w: usage evidence run must be set", ErrInvalid)
	}
	if !validUsageLabel(e.Phase, 64) || strings.TrimSpace(e.Phase) == "" {
		return fmt.Errorf("%w: usage evidence phase is invalid", ErrInvalid)
	}
	if e.SubagentSession != "" && (!validUsageLabel(e.SubagentSession, 128) || strings.TrimSpace(e.SubagentSession) != e.SubagentSession) {
		return fmt.Errorf("%w: usage evidence subagent session is invalid", ErrInvalid)
	}
	if e.IncludedInParent && e.SubagentSession == "" {
		return fmt.Errorf("%w: included_in_parent requires subagent_session", ErrInvalid)
	}
	if e.ReceiptID != "" && (!validUsageLabel(e.ReceiptID, 128) || strings.TrimSpace(e.ReceiptID) != e.ReceiptID) {
		return fmt.Errorf("%w: usage evidence receipt id is invalid", ErrInvalid)
	}
	if !validUsageLabel(e.Provider, 256) || !validUsageLabel(e.RequestedModel, 256) || !validUsageLabel(e.ActualModel, 256) {
		return fmt.Errorf("%w: usage evidence model or provider label is invalid", ErrInvalid)
	}
	if !validUsageLabel(e.Source, 256) {
		return fmt.Errorf("%w: usage evidence source is invalid", ErrInvalid)
	}
	if e.At.IsZero() {
		return fmt.Errorf("%w: usage evidence time must be set", ErrInvalid)
	}
	if err := e.Input.Validate(); err != nil {
		return err
	}
	if err := e.Output.Validate(); err != nil {
		return err
	}
	if e.ContextTokens != nil && *e.ContextTokens < 0 {
		return fmt.Errorf("%w: context tokens must not be negative", ErrInvalid)
	}
	if e.WindowTokens != nil && *e.WindowTokens < 0 {
		return fmt.Errorf("%w: window tokens must not be negative", ErrInvalid)
	}
	if e.ContextTokens != nil && e.WindowTokens != nil && *e.ContextTokens > *e.WindowTokens {
		return fmt.Errorf("%w: context tokens exceed the reported window", ErrInvalid)
	}
	return nil
}

// HasReceipt 报告输入与输出是否都取得了本次调用的可信回执。
func (e UsageEvidence) HasReceipt() bool {
	return e.Input.Kind == UsageTokenReceipt && e.Output.Kind == UsageTokenReceipt
}

// ValidUsagePhase 报告阶段标识是否可用于核算记录。
func ValidUsagePhase(phase string) bool {
	return validUsageLabel(phase, 64) && strings.TrimSpace(phase) != ""
}

func validUsageLabel(s string, max int) bool {
	if !utf8.ValidString(s) || len(s) > max {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}
