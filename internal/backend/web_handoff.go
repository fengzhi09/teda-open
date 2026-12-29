package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"teda/internal/uiprotocol"
)

// 受管交接状态常量。
const (
	WebManagedStateNone    = "none"
	WebManagedStateReady   = "ready"
	WebManagedStateActive  = "active"
	WebManagedStateStopped = "stopped"
	WebManagedStatePaused  = "paused"
	WebManagedStateError   = "error"
)

// 受管交接错误分类，供内部映射为稳定 HTTP 状态与 uiprotocol 错误码。
var (
	ErrWebManagedNotConfigured    = errors.New("当前工程尚未登记受管执行服务")
	ErrWebManagedNotRunning       = errors.New("受管执行服务已登记但尚未运行")
	ErrWebManagedInstanceMismatch = errors.New("受管执行服务实例已变化或与预期不符")
	ErrWebManagedConfigMismatch   = errors.New("受管执行服务配置修订已变化或与预期不符")
	ErrWebManagedVerifyFailed     = errors.New("受管执行服务身份或权限核验未通过")
	ErrWebManagedSessionExpired   = errors.New("受管执行服务侧网页会话已失效")
	ErrWebManagedProtocolMismatch = errors.New("受管执行服务协议版本与当前后台不兼容")
)

// WebManagedTarget 描述经本机受信宿主核验通过的同用户、同工程、同配置受管目标实例身份。
// 绝不含本机路径、URL、原生凭据或会话 Cookie。
type WebManagedTarget struct {
	InstanceID     string `json:"instance_id"`
	WorkspaceID    string `json:"workspace_id"`
	ConfigRevision string `json:"config_revision,omitempty"`
	TaskMode       string `json:"task_mode,omitempty"`
	ExecutionReady bool   `json:"execution_ready"`
	Reason         string `json:"reason,omitempty"`
}

// WebManagedStatus 描述当前工程受管服务的只读发现状态（零副作用，不拉起任何进程）。
type WebManagedStatus struct {
	State  string            `json:"state"`
	Target *WebManagedTarget `json:"target,omitempty"`
	Reason string            `json:"reason,omitempty"`
}

// WebHandoffHint 随 /web/session 与 /web/handoff 返回，提示同工程受管交接状态；
// 绝不含路径、URL、命令、原生凭据或会话 Cookie。
type WebHandoffHint struct {
	State          string `json:"state"`
	TargetInstance string `json:"target_instance_id,omitempty"`
	ConfigRevision string `json:"config_revision,omitempty"`
	WorkspaceID    string `json:"workspace_id,omitempty"`
	ExecutionReady bool   `json:"execution_ready,omitempty"`
	Reason         string `json:"reason,omitempty"`
}

// WebHandoffOut 是 POST /web/handoff 的成功输出；含轮换后的新 CSRF 与当前绑定实例。
type WebHandoffOut struct {
	CSRF               string          `json:"csrf"`
	ExpiresAt          time.Time       `json:"expires_at"`
	InstanceID         string          `json:"instance_id"`
	PreviousInstanceID string          `json:"previous_instance_id,omitempty"`
	Switched           bool            `json:"switched"`
	Revoked            bool            `json:"revoked,omitempty"`
	Handoff            *WebHandoffHint `json:"handoff,omitempty"`
}

// WebManagedAssertion 是网页向受信宿主转交的一条声明式验收断言。
// 只允许干净相对路径与普通数据，绝不含命令、宿主路径或凭据；由受管准备在私有目录生成固定验收器。
type WebManagedAssertion struct {
	Kind     string          `json:"kind"`
	Name     string          `json:"name,omitempty"`
	Path     string          `json:"path"`
	Text     string          `json:"text,omitempty"`
	JSONPath []string        `json:"json_path,omitempty"`
	Value    json.RawMessage `json:"value,omitempty"`
}

// WebManagedPreflightRequest 是 /web/managed/preflight 的严格入参。
// Profile 可选：留空时只返回宿主可用的基础 Agent 候选，不计算具体档位计划；
// 给出时只读计算该档位、隔离类型与验收断言对应的准备计划摘要，绝不写配置或启动进程。
type WebManagedPreflightRequest struct {
	Profile    string                `json:"profile,omitempty"`
	Isolation  string                `json:"isolation,omitempty"`
	Assertions []WebManagedAssertion `json:"assertions,omitempty"`
}

// WebManagedCandidate 是宿主只读探测到的一个可选基础 Agent 档位；仅用于展示与显式选择，
// 不代表已选定，也不包含凭据或本机路径。
type WebManagedCandidate struct {
	Agent      string `json:"agent"`
	AgentLabel string `json:"agent_label,omitempty"`
	Provider   string `json:"provider,omitempty"`
	Model      string `json:"model,omitempty"`
	ModelRef   string `json:"model_ref,omitempty"`
	Available  bool   `json:"available"`
	Reason     string `json:"reason,omitempty"`
}

// WebManagedPreflightOut 是供同一网页首次准备执行服务对接的零副作用只读预检输出。
// 仅包含非密结构化摘要、计划指纹与缺口修复说明，绝不含路径、命令或凭据。
type WebManagedPreflightOut struct {
	ReviewProof      string                `json:"review_proof,omitempty"`
	Ready            bool                  `json:"ready"`
	Registered       bool                  `json:"registered"`
	Running          bool                  `json:"running"`
	WorkspaceID      string                `json:"workspace_id,omitempty"`
	ConfigRevision   string                `json:"config_revision,omitempty"`
	InstanceID       string                `json:"instance_id,omitempty"`
	PlanDigest       string                `json:"plan_digest,omitempty"`
	Agent            string                `json:"agent,omitempty"`
	AgentLabel       string                `json:"agent_label,omitempty"`
	Provider         string                `json:"provider,omitempty"`
	Model            string                `json:"model,omitempty"`
	ModelRef         string                `json:"model_ref,omitempty"`
	Isolation        string                `json:"isolation,omitempty"`
	PersistenceScope string                `json:"persistence_scope,omitempty"`
	Candidates       []WebManagedCandidate `json:"candidates,omitempty"`
	UnavailableKind  string                `json:"unavailable_kind,omitempty"`
	Reason           string                `json:"reason,omitempty"`
	Remediation      string                `json:"remediation,omitempty"`
	MissingFields    []string              `json:"missing_fields,omitempty"`
}

// WebManagedPrepareRequest 是 /web/managed/prepare 的严格入参。
// 只允许枚举化的基础 Agent、隔离档位与声明式验收断言；工程根由受信宿主构造时固定，绝不接受路径。
// WorkspaceID 与 PlanDigest 必须来自用户刚看过的 /web/managed/preflight 结果，用于确认快照未被替换。
type WebManagedPrepareRequest struct {
	Profile     string                `json:"profile"`
	Isolation   string                `json:"isolation,omitempty"`
	Assertions  []WebManagedAssertion `json:"assertions,omitempty"`
	WorkspaceID string                `json:"workspace_id,omitempty"`
	PlanDigest  string                `json:"plan_digest,omitempty"`
}

// WebManagedPrepareOut 是受信宿主完成准备后的非密摘要；绝不包含本机路径、URL、命令或凭据。
type WebManagedPrepareOut struct {
	ReviewProof      string `json:"review_proof,omitempty"`
	Ready            bool   `json:"ready"`
	Registered       bool   `json:"registered"`
	Running          bool   `json:"running"`
	WorkspaceID      string `json:"workspace_id,omitempty"`
	ConfigRevision   string `json:"config_revision,omitempty"`
	InstanceID       string `json:"instance_id,omitempty"`
	PlanDigest       string `json:"plan_digest,omitempty"`
	Agent            string `json:"agent,omitempty"`
	Model            string `json:"model,omitempty"`
	Isolation        string `json:"isolation,omitempty"`
	PersistenceScope string `json:"persistence_scope,omitempty"`
	Reason           string `json:"reason,omitempty"`
}

// WebManagedPrepareError 是受信宿主准备失败时返回的结构化原因；只含可展示的说明，不含路径或凭据。
type WebManagedPrepareError struct {
	Kind        string
	Reason      string
	Remediation string
	Retryable   bool
}

func (e *WebManagedPrepareError) Error() string {
	if e == nil || strings.TrimSpace(e.Reason) == "" {
		return "受管执行服务准备失败"
	}
	return e.Reason
}

// WebManagedSession 表示由本机受信宿主为单个已建立的网页会话建立的、一对一绑定目标受管实例的受控网页会话。
// 只允许向核验固定的同工程受管实例 /web/api 派发白名单 RPC 与显式注销，绝非通用代理。
type WebManagedSession interface {
	Target() WebManagedTarget
	ExpiresAt() time.Time
	CallAPI(ctx context.Context, funcName string, funcArgs json.RawMessage, uiRevision string) (status int, raw []byte, err error)
	CheckAlive(ctx context.Context) error
	Logout(ctx context.Context) error
}

// webManagedSessionRevoker 是受管会话可选实现的本地撤权钩子：切换或撤回时立即阻断尚未发出的旧写入，
// 不执行网络注销；真正注销仍由 Logout 在锁外完成。
type webManagedSessionRevoker interface{ RevokeLocal() }

// WebManagedCandidateSession 是受管会话可选实现的只读候选附件接口：
// 只接受 source/apk/web 三类固定路径与强类型取件请求，绝不接受浏览器 URL，也不跟随重定向。
type WebManagedCandidateSession interface {
	OpenCandidate(ctx context.Context, kind string, args uiprotocol.WebCandidateDownloadRequest, revision string) (*http.Response, error)
}

// WebManagedHandoff 由本机受信宿主（共享临时后台模式）注入，封装同用户/同工程/同配置的
// 受管发现、显式会话交接与只读准备预检，绝不接受网页传路径、命令或凭据。
type WebManagedHandoff interface {
	Probe(ctx context.Context, localWorkspaceID string) WebManagedStatus
	OpenSession(ctx context.Context, localWorkspaceID, expectedInstanceID, expectedConfigRevision string) (WebManagedSession, error)
	VerifyTarget(ctx context.Context, localWorkspaceID string, target WebManagedTarget) error
	Preflight(ctx context.Context, localWorkspaceID string, req WebManagedPreflightRequest) WebManagedPreflightOut
	Prepare(ctx context.Context, localWorkspaceID string, req WebManagedPrepareRequest) (WebManagedPrepareOut, error)
}

type webHandoffRequest struct {
	Action                 string `json:"action,omitempty"`
	ExpectedInstanceID     string `json:"expected_instance_id,omitempty"`
	ExpectedConfigRevision string `json:"expected_config_revision,omitempty"`
}

// parseWebExpectedInstanceID 读取 func_args 顶层 expected_backend_instance_id 的非空值。
// 未给出、空串、非对象或键重复时按首个出现的键处理；值不是字符串时返回参数错误。
// 该函数只做本地解析，绝不触发网络请求。
func parseWebExpectedInstanceID(rawArgs json.RawMessage) (string, *uiprotocol.Problem) {
	dec := json.NewDecoder(bytes.NewReader(rawArgs))
	tok, err := dec.Token()
	if err != nil {
		return "", nil
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return "", nil
	}
	var expected string
	seen := false
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return "", nil
		}
		key, ok := keyTok.(string)
		if !ok {
			return "", nil
		}
		var val json.RawMessage
		if err := dec.Decode(&val); err != nil {
			return "", nil
		}
		if strings.EqualFold(key, "expected_backend_instance_id") {
			if seen {
				return "", problem(uiprotocol.CodeInvalidArgument, "expected_backend_instance_id 不得重复。", false)
			}
			seen = true
			var s string
			if err := json.Unmarshal(val, &s); err != nil {
				return "", problem(uiprotocol.CodeInvalidArgument, "expected_backend_instance_id 必须是字符串。", false)
			}
			expected = strings.TrimSpace(s)
		}
	}
	return expected, nil
}

// guardWebExpectedInstanceID 在跨实例交接后的受控派发前校验 func_args 中的 expected_backend_instance_id：
// 若调用方显式携带了期望实例 ID，但与当前会话绑定目标不一致（含大小写变体），直接拒绝，绝不向目标实例转发。
func guardWebExpectedInstanceID(rawArgs json.RawMessage, boundInstanceID string) *uiprotocol.Problem {
	if strings.TrimSpace(boundInstanceID) == "" {
		return nil
	}
	expected, prob := parseWebExpectedInstanceID(rawArgs)
	if prob != nil {
		return prob
	}
	if expected != "" && expected != boundInstanceID {
		return problem(uiprotocol.CodeBackendChanged, "请求绑定的后台实例与当前已交接的受管实例不一致，已阻止跨实例写入。", false)
	}
	return nil
}

// extractResponseInstanceID 提取受管实例响应 JSON 中的顶层 instance_id，用于核验响应未错位。
func extractResponseInstanceID(raw []byte) string {
	var base struct {
		InstanceID string `json:"instance_id"`
	}
	if err := json.Unmarshal(raw, &base); err != nil {
		return ""
	}
	return strings.TrimSpace(base.InstanceID)
}

func mapManagedHandoffError(err error) (int, string, string, bool) {
	switch {
	case errors.Is(err, ErrWebManagedNotConfigured):
		return http.StatusNotFound, uiprotocol.CodeNotFound, "当前工程尚未登记受管执行服务，保留原临时服务。", false
	case errors.Is(err, ErrWebManagedNotRunning):
		return http.StatusServiceUnavailable, uiprotocol.CodeDependencyUnavailable, "受管执行服务已登记但尚未运行，请先启动后重试。", true
	case errors.Is(err, ErrWebManagedInstanceMismatch):
		return http.StatusConflict, uiprotocol.CodeBackendChanged, "受管执行服务实例已变化，请刷新确认后再交接。", false
	case errors.Is(err, ErrWebManagedConfigMismatch):
		return http.StatusConflict, uiprotocol.CodeRegistrationChanged, "受管执行服务配置修订已变化，请刷新确认后再交接。", false
	case errors.Is(err, ErrWebManagedSessionExpired):
		return http.StatusConflict, uiprotocol.CodeBackendChanged, "受管执行服务侧网页会话已失效或实例已重启，请重新确认。", false
	case errors.Is(err, ErrWebManagedVerifyFailed):
		return http.StatusForbidden, uiprotocol.CodeAccessDenied, "受管执行服务同用户、同工程或同配置核验未通过，已拒绝交接。", false
	case errors.Is(err, ErrWebManagedProtocolMismatch):
		return http.StatusUpgradeRequired, uiprotocol.CodeVersionUnsupported,
			"受管执行服务协议版本与当前后台不兼容，已拒绝交接；请重启并匹配同一版本的 teda 与 teda-backend。", false
	default:
		return http.StatusBadGateway, uiprotocol.CodeDependencyUnavailable, "连接同工程受管执行服务失败，已保留原对话与草稿，可稍后重试。", true
	}
}

func webHandoffHintFromStatus(st WebManagedStatus) *WebHandoffHint {
	hint := &WebHandoffHint{
		State:  strings.TrimSpace(st.State),
		Reason: strings.TrimSpace(st.Reason),
	}
	if hint.State == "" {
		hint.State = WebManagedStateNone
	}
	if st.Target != nil {
		hint.TargetInstance = strings.TrimSpace(st.Target.InstanceID)
		hint.ConfigRevision = strings.TrimSpace(st.Target.ConfigRevision)
		hint.WorkspaceID = strings.TrimSpace(st.Target.WorkspaceID)
		hint.ExecutionReady = st.Target.ExecutionReady
		if hint.Reason == "" {
			hint.Reason = strings.TrimSpace(st.Target.Reason)
		}
	}
	return hint
}

func webHandoffHintFromTarget(state string, target WebManagedTarget, reason string) *WebHandoffHint {
	msg := strings.TrimSpace(reason)
	if msg == "" {
		msg = strings.TrimSpace(target.Reason)
	}
	return &WebHandoffHint{
		State:          state,
		TargetInstance: strings.TrimSpace(target.InstanceID),
		ConfigRevision: strings.TrimSpace(target.ConfigRevision),
		WorkspaceID:    strings.TrimSpace(target.WorkspaceID),
		ExecutionReady: target.ExecutionReady,
		Reason:         msg,
	}
}
