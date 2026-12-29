package uiprotocol

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
)

// FuncL4Overview 返回 L4 跨域总控主视图的只读聚合快照。
// 严格遵循分层边界：L4 仅汇总各项目 L3 上报的目标状态与 Bot 活跃摘要，不越级直查 L2 执行细节。
const FuncL4Overview = "ui.l4.overview"

// L4 跨项目四列状态泳道标识（方案 C 定案）。
const (
	L4LanePendingDecision = "pending_decision"
	L4LaneRunning         = "running"
	L4LanePlayableReview  = "playable_review"
	L4LaneBacklog         = "backlog"
)

// L4OverviewArgs 是 ui.l4.overview 的严格入参。
type L4OverviewArgs struct {
	baseArgs
	ExpectedBackendInstanceID string `json:"expected_backend_instance_id"`
	ExpectedWorkspaceID       string `json:"expected_workspace_id,omitempty"`
	// WindowHours 为用量汇总窗口小时数，默认 4（对应每 4 小时进度会），范围 [0, 168]。
	WindowHours int `json:"window_hours,omitempty"`
}

// DecodeL4OverviewArgs 严格校验 ui.l4.overview 入参，拒绝未知字段与越界值。
func DecodeL4OverviewArgs(raw []byte) (L4OverviewArgs, error) {
	var out L4OverviewArgs
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil {
		return L4OverviewArgs{}, err
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return L4OverviewArgs{}, errors.New("unexpected trailing JSON token")
	}
	if strings.TrimSpace(out.APIVersion) != APIVersion {
		return L4OverviewArgs{}, errors.New("api_version must be 1")
	}
	if strings.TrimSpace(out.RequestID) == "" {
		return L4OverviewArgs{}, errors.New("request_id is required")
	}
	if strings.TrimSpace(out.ExpectedBackendInstanceID) == "" {
		return L4OverviewArgs{}, errors.New("expected_backend_instance_id is required")
	}
	if out.WindowHours < 0 || out.WindowHours > 168 {
		return L4OverviewArgs{}, errors.New("window_hours out of range [0, 168]")
	}
	return out, nil
}

// L4LaneGoalCard 是 L4 四列泳道中的单张目标摘要卡（由 L3 上报）。
type L4LaneGoalCard struct {
	ProjectID      string `json:"project_id"`
	ProjectLabel   string `json:"project_label"`
	ProjectIcon    string `json:"project_icon,omitempty"`
	GoalID         string `json:"goal_id"`
	GoalTitle      string `json:"goal_title"`
	GoalRevision   uint64 `json:"goal_revision"`
	Lane           string `json:"lane"`
	StageLabel     string `json:"stage_label"`
	ProgressPct    int    `json:"progress_pct"`
	AcceptanceDone int    `json:"acceptance_done,omitempty"`
	AcceptanceAll  int    `json:"acceptance_all,omitempty"`
	PendingBadge   string `json:"pending_badge,omitempty"`
	LeadBotRef     string `json:"lead_bot_ref,omitempty"`
	LeadBotName    string `json:"lead_bot_name,omitempty"`
	ActiveTaskID   string `json:"active_task_id,omitempty"`
	ActiveRunID    string `json:"active_run_id,omitempty"`
	UpdatedAt      string `json:"updated_at,omitempty"`
}

// L4SwimlaneOut 表示 L4 主视图的一列状态泳道。
type L4SwimlaneOut struct {
	Lane  string           `json:"lane"`
	Title string           `json:"title"`
	Cards []L4LaneGoalCard `json:"cards"`
}

// L4BotSummaryOut 表示 L4 顶部「全局活跃 Bot 状态条」中的单个 Bot 摘要（由 L3 上报）。
type L4BotSummaryOut struct {
	AgentRef      string `json:"agent_ref"`
	Role          string `json:"role"`
	Name          string `json:"name"`
	Layer         string `json:"layer"`
	State         string `json:"state"`
	StatusLabel   string `json:"status_label"`
	ProjectID     string `json:"project_id,omitempty"`
	GoalID        string `json:"goal_id,omitempty"`
	TaskID        string `json:"task_id,omitempty"`
	RunID         string `json:"run_id,omitempty"`
	Isolated      bool   `json:"isolated,omitempty"`
	ProgressLabel string `json:"progress_label,omitempty"`
}

// L4UsageSummaryOut 是 L4 进度会窗口内的脱敏用量汇总。
type L4UsageSummaryOut struct {
	WindowHours int    `json:"window_hours"`
	WindowLabel string `json:"window_label"`
	TotalTokens int64  `json:"total_tokens"`
	ToolCalls   int    `json:"tool_calls"`
}

// L4FeedbackBucketOut 表示一层（或汇总范围）的真实反馈聚合指标。
// 比率与困惑度均值在无分母样本时为 nil（JSON 为 null），绝不以 0 冒充缺测。
type L4FeedbackBucketOut struct {
	Layer                string   `json:"layer,omitempty"`
	Handlings            int      `json:"handlings"`
	SelfResolved         int      `json:"self_resolved"`
	SelfResolutionRate   *float64 `json:"self_resolution_rate"`
	Escalated            int      `json:"escalated"`
	DirectResolved       int      `json:"direct_resolved"`
	DirectResolutionRate *float64 `json:"direct_resolution_rate"`
	FinalResolved        int      `json:"final_resolved"`
	FinalResolutionRate  *float64 `json:"final_resolution_rate"`
	ConfusionMean        *float64 `json:"confusion_mean"`
	ConfusionValid       int      `json:"confusion_valid"`
	ConfusionApplicable  int      `json:"confusion_applicable"`
}

// L4FeedbackDailyOut 表示按自然日（YYYY-MM-DD）汇总的困惑度与本层自解决率序列点。
type L4FeedbackDailyOut struct {
	Date                string                         `json:"date"`
	Handlings           int                            `json:"handlings"`
	SelfResolved        int                            `json:"self_resolved"`
	SelfResolutionRate  *float64                       `json:"self_resolution_rate"`
	ConfusionMean       *float64                       `json:"confusion_mean"`
	ConfusionValid      int                            `json:"confusion_valid"`
	ConfusionApplicable int                            `json:"confusion_applicable"`
	ByLayer             map[string]L4FeedbackBucketOut `json:"by_layer,omitempty"`
}

// L4FeedbackMetricsOut 是 ui.l4.overview 中的困惑度与逐层自解决率快照。
// SourceStatus 取 ok / empty / unavailable；非 ok 时所有比率与均值为 nil。
type L4FeedbackMetricsOut struct {
	SourceStatus         string                         `json:"source_status"`
	Note                 string                         `json:"note"`
	SourceBinding        string                         `json:"source_binding,omitempty"`
	Handlings            int                            `json:"handlings"`
	SelfResolved         int                            `json:"self_resolved"`
	SelfResolutionRate   *float64                       `json:"self_resolution_rate"`
	Escalated            int                            `json:"escalated"`
	DirectResolved       int                            `json:"direct_resolved"`
	DirectResolutionRate *float64                       `json:"direct_resolution_rate"`
	FinalResolved        int                            `json:"final_resolved"`
	FinalResolutionRate  *float64                       `json:"final_resolution_rate"`
	ConfusionMean        *float64                       `json:"confusion_mean"`
	ConfusionValid       int                            `json:"confusion_valid"`
	ConfusionApplicable  int                            `json:"confusion_applicable"`
	ByLayer              map[string]L4FeedbackBucketOut `json:"by_layer"`
	Daily                []L4FeedbackDailyOut           `json:"daily"`
}

// L4OverviewOut 是 ui.l4.overview 的聚合只读输出。
type L4OverviewOut struct {
	Base
	ObservedAt      string                `json:"observed_at"`
	Lanes           []L4SwimlaneOut       `json:"lanes"`
	ActiveBots      []L4BotSummaryOut     `json:"active_bots"`
	UsageSummary    L4UsageSummaryOut     `json:"usage_summary"`
	FeedbackMetrics *L4FeedbackMetricsOut `json:"feedback_metrics,omitempty"`
}
