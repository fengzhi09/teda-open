package l2config

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"teda/internal/backend"
	"teda/internal/boxlite"
	"teda/internal/execution"
	"teda/internal/runmodel"
)

const (
	IsolationBoxLite = "boxlite"

	boxLiteModelTimeout = 85 * time.Second
)

type BoxLiteConfig struct {
	Runtime boxlite.Registration    `json:"runtime" yaml:"runtime"`
	Models  map[string]BoxLiteModel `json:"models" yaml:"models"`
}

type BoxLiteModel struct {
	Endpoint string `json:"endpoint" yaml:"endpoint"`
	Model    string `json:"model" yaml:"model"`
	KeyEnv   string `json:"key_env,omitempty" yaml:"key_env,omitempty"`
}

type BoxLitePreflight struct {
	Report           boxlite.Report          `json:"report"`
	OfflineVerified  bool                    `json:"offline_verified"`
	RouteConfigured  bool                    `json:"route_configured"`
	RealCallVerified bool                    `json:"real_call_verified"`
	Reason           string                  `json:"reason,omitempty"`
	Failure          BoxLitePreflightFailure `json:"-"`
}

type BoxLitePreflightFailure string

const (
	BoxLiteRegistrationUnavailable BoxLitePreflightFailure = "boxlite_registration_unavailable"
	BoxLiteRouteUnavailable        BoxLitePreflightFailure = "boxlite_route_unavailable"
	BoxLiteCredentialUnavailable   BoxLitePreflightFailure = "boxlite_credential_unavailable"
	BoxLiteOfflineTimeout          BoxLitePreflightFailure = "boxlite_offline_timeout"
	BoxLiteOfflineCanceled         BoxLitePreflightFailure = "boxlite_offline_canceled"
	BoxLiteOfflineFailed           BoxLitePreflightFailure = "boxlite_offline_failed"
)

// FailureReason describes observed readiness evidence without exposing host or guest diagnostics.
func (r BoxLitePreflight) FailureReason() string {
	var reason string
	switch r.Failure {
	case BoxLiteRegistrationUnavailable:
		reason = "本机 BoxLite 运行登记缺失或无效。"
	case BoxLiteRouteUnavailable:
		reason = "所选 Agent 的宿主模型路由缺失或无效。"
	case BoxLiteCredentialUnavailable:
		reason = "所选 Agent 的宿主模型凭据缺失或不可用。"
	case BoxLiteOfflineTimeout:
		reason = "BoxLite 离线检查超时。"
	case BoxLiteOfflineCanceled:
		reason = "BoxLite 离线检查已取消。"
	default:
		reason = "BoxLite 离线检查失败。"
	}
	if code := r.Report.ExitCode; code != nil && *code != 0 {
		reason += fmt.Sprintf("acpx 退出码为 %d。", *code)
	}
	return reason
}

var boxLiteModelName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_./:-]{0,127}$`)
var boxLiteKeyEnv = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)

func LoadBoxLiteRegistration(path string) (*BoxLiteConfig, error) {
	if path == "" {
		path = os.Getenv("TEDA_BOXLITE_REGISTRATION")
	}
	if path == "" {
		return nil, configErr("缺少 BoxLite 运行登记")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, configErr("无法读取 BoxLite 运行登记")
	}
	defer file.Close()
	const max = 1 << 20
	data, err := io.ReadAll(io.LimitReader(file, max+1))
	if err != nil || len(data) > max {
		return nil, configErr("BoxLite 运行登记无法读取或超出 1MiB")
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var cfg BoxLiteConfig
	if dec.Decode(&cfg) != nil || dec.Decode(new(any)) != io.EOF {
		return nil, configErr("BoxLite 运行登记 JSON 非法或含未知字段")
	}
	return &cfg, nil
}

func (c *BoxLiteConfig) runner(base string) (*boxlite.Runner, error) {
	if c == nil {
		return nil, configErr("缺少 BoxLite 运行登记")
	}
	return boxlite.New(c.Runtime, filepath.Join(base, "boxlite-state"))
}

func (c *BoxLiteConfig) model(profile ProfileConfig) (BoxLiteModel, error) {
	if c == nil {
		return BoxLiteModel{}, configErr("缺少 BoxLite 运行登记")
	}
	m, ok := c.Models[profile.Agent]
	if !ok || !boxLiteModelName.MatchString(m.Model) {
		return m, configErr("缺少所选 Agent 支持的宿主模型路由")
	}
	if !isModelUnconfigured(profile.Model, profile.ModelRef) && m.Model != profile.Model {
		return m, configErr("宿主模型路由与所选档位的实际模型不同")
	}
	return m, m.validate(profile.Agent)
}

func (m BoxLiteModel) validate(agent string) error {
	target, err := url.Parse(m.Endpoint)
	if err != nil || target.Hostname() == "" || target.User != nil || target.RawQuery != "" ||
		target.Fragment != "" || target.RawPath != "" || target.Opaque != "" {
		return configErr("BoxLite 模型路由须为固定、无凭据的 HTTP 端点")
	}
	if target.Scheme != "https" && (target.Scheme != "http" || !net.ParseIP(target.Hostname()).IsLoopback()) {
		return configErr("BoxLite 模型路由须使用 HTTPS 或数字回环地址")
	}
	suffix := "/responses"
	if agent == AgentMcode {
		suffix = "/chat/completions"
	}
	if !strings.HasSuffix(target.Path, suffix) || strings.Contains(target.Path, "..") {
		return configErr("BoxLite 模型路由不支持选定 Agent 的协议")
	}
	if m.KeyEnv != "" && !boxLiteKeyEnv.MatchString(m.KeyEnv) {
		return configErr("BoxLite 模型的宿主凭据须登记环境变量名")
	}
	return nil
}

func (m BoxLiteModel) credential() (string, error) {
	if m.KeyEnv == "" {
		target, _ := url.Parse(m.Endpoint)
		if net.ParseIP(target.Hostname()).IsLoopback() {
			return "", nil
		}
		return "", configErr("缺少 BoxLite 模型的宿主凭据来源")
	}
	key := os.Getenv(m.KeyEnv)
	if key == "" || strings.ContainsAny(key, "\r\n\x00") {
		return "", configErr("BoxLite 模型的宿主凭据不可用")
	}
	return key, nil
}

// CheckBoxLiteModelBinding checks the registered host route and credential without calling the model.
func CheckBoxLiteModelBinding(cfg *BoxLiteConfig, profile ProfileConfig) (BoxLitePreflightFailure, error) {
	if cfg == nil {
		return BoxLiteRegistrationUnavailable, configErr("缺少 BoxLite 运行登记")
	}
	model, err := cfg.model(profile)
	if err != nil {
		return BoxLiteRouteUnavailable, err
	}
	if _, err := model.credential(); err != nil {
		return BoxLiteCredentialUnavailable, err
	}
	return "", nil
}

func PreflightBoxLite(ctx context.Context, cfg *BoxLiteConfig, base string, profile ProfileConfig) (report BoxLitePreflight, err error) {
	defer func() {
		if err != nil {
			report.Reason = report.FailureReason()
		}
	}()
	runner, err := cfg.runner(base)
	if err != nil {
		report.Failure = BoxLiteRegistrationUnavailable
		return report, err
	}
	modelFailure, modelErr := CheckBoxLiteModelBinding(cfg, profile)
	report.RouteConfigured = modelErr == nil
	report.Report, err = runner.CheckOffline(ctx, profile.Agent)
	report.OfflineVerified = err == nil
	if modelErr != nil {
		report.Failure = modelFailure
		return report, errors.Join(modelErr, err)
	}
	if err != nil {
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			report.Failure = BoxLiteOfflineTimeout
		case errors.Is(err, context.Canceled):
			report.Failure = BoxLiteOfflineCanceled
		default:
			report.Failure = BoxLiteOfflineFailed
		}
		return report, err
	}
	return report, nil
}

func modelPayload(body []byte) (map[string]any, error) {
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	var data map[string]any
	if decoder.Decode(&data) != nil || decoder.Decode(new(any)) != io.EOF || data["model"] != "teda" {
		return nil, errors.New("BoxLite 模型请求不符合已登记模型协议")
	}
	for _, key := range []string{"background", "previous_response_id", "conversation", "web_search_options"} {
		if data[key] != nil && data[key] != false {
			return nil, errors.New("BoxLite 当前授权禁止服务端状态与外部工具")
		}
	}
	if tools, ok := data["tools"].([]any); ok {
		for _, raw := range tools {
			tool, _ := raw.(map[string]any)
			switch tool["type"] {
			case "function", "custom", "local_shell", "namespace":
			default:
				return nil, errors.New("BoxLite 当前授权禁止外部工具")
			}
		}
	}
	return data, nil
}

func openBoxLiteGateway(spec runmodel.RunSpec, model BoxLiteModel) (boxlite.Forward, map[string]string, error) {
	return openBoxLiteModelGateway(model, func(boxlite.Route) bool { return spec.GrantEpoch != 0 }, false)
}

func openAdviserBoxLiteGateway(agent string, model BoxLiteModel) (boxlite.Forward, error) {
	route := boxlite.ModelResponses
	if agent == AgentMcode {
		route = boxlite.ModelCompletions
	}
	forward, _, err := openBoxLiteModelGateway(model, func(candidate boxlite.Route) bool { return candidate == route }, true)
	return forward, err
}

func openBoxLiteModelGateway(model BoxLiteModel, allowed func(boxlite.Route) bool, adviser bool) (boxlite.Forward, map[string]string, error) {
	key, err := model.credential()
	if err != nil {
		return nil, nil, err
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	client := &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return func(ctx context.Context, call boxlite.Call) (boxlite.Reply, error) {
		defer transport.CloseIdleConnections()
		if !allowed(call.Route) || ctx.Err() != nil ||
			(call.Route != boxlite.ModelResponses && call.Route != boxlite.ModelCompletions) ||
			call.Headers["content-encoding"] != "" {
			return boxlite.Reply{}, runmodel.ErrInvalid
		}
		data, err := modelPayload(call.Body)
		if err != nil {
			return boxlite.Reply{}, err
		}
		if adviser {
			delete(data, "tools")
			delete(data, "tool_choice")
			delete(data, "parallel_tool_calls")
			delete(data, "functions")
			delete(data, "function_call")
		}
		data["model"] = model.Model
		if call.Route == boxlite.ModelResponses {
			data["store"] = false
		}
		body, err := json.Marshal(data)
		if err != nil {
			return boxlite.Reply{}, runmodel.ErrInvalid
		}
		callCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		timeout := time.AfterFunc(boxLiteModelTimeout, cancel)
		defer timeout.Stop()
		request, err := http.NewRequestWithContext(callCtx, http.MethodPost, model.Endpoint, bytes.NewReader(body))
		if err != nil {
			return boxlite.Reply{}, configErr("BoxLite 宿主模型路由请求无法构造")
		}
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Accept", "application/json, text/event-stream")
		if key != "" {
			request.Header.Set("Authorization", "Bearer "+key)
		}
		response, err := client.Do(request)
		if err != nil {
			return boxlite.Reply{}, configErr("BoxLite 宿主模型请求未送达或状态待核对")
		}
		defer response.Body.Close()
		contentType, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type"))
		if response.StatusCode < 200 || response.StatusCode >= 300 ||
			(contentType != "application/json" && contentType != "text/event-stream") {
			return boxlite.Reply{}, fmt.Errorf("BoxLite 宿主模型返回 HTTP %d 或不支持的响应格式", response.StatusCode)
		}
		stream := contentType == "text/event-stream" && !adviser
		content, err := readBoxLiteModelResponse(response.Body, timeout, boxLiteModelTimeout, stream, key)
		if err != nil {
			return boxlite.Reply{}, err
		}
		if err := callCtx.Err(); err != nil {
			return boxlite.Reply{}, err
		}
		return boxlite.Reply{Status: response.StatusCode, Headers: map[string]string{"content-type": contentType}, Body: content}, nil
	}, map[string]string{"BOXLITE_MODEL_KEY": key}, nil
}

type boxLiteStreamReader struct {
	io.Reader
	timer *time.Timer
	idle  time.Duration
}

func (r boxLiteStreamReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if n > 0 {
		r.timer.Reset(r.idle)
	}
	return n, err
}

func readBoxLiteModelResponse(body io.Reader, timer *time.Timer, idle time.Duration, stream bool, key string) ([]byte, error) {
	limit := 1024 * 1024
	if stream {
		// The request timer covers response headers. A live L2 event stream
		// then extends it on progress within the parent task's context.
		timer.Reset(idle)
		body = boxLiteStreamReader{Reader: body, timer: timer, idle: idle}
		limit = boxlite.MaxModelStreamBytes
	}
	content, err := io.ReadAll(io.LimitReader(body, int64(limit)+1))
	if err != nil || len(content) > limit || (key != "" && bytes.Contains(content, []byte(key))) {
		return nil, configErr("BoxLite 宿主模型响应超限或无法安全转发")
	}
	if stream {
		content = withoutSSEComments(content)
	}
	return content, nil
}

func withoutSSEComments(content []byte) []byte {
	out := content[:0]
	for len(content) != 0 {
		end := bytes.IndexAny(content, "\r\n")
		switch {
		case end < 0:
			end = len(content)
		case content[end] == '\r' && end+1 < len(content) && content[end+1] == '\n':
			end += 2
		default:
			end++
		}
		if content[0] != ':' {
			out = append(out, content[:end]...)
		}
		content = content[end:]
	}
	return out
}

func (c *Config) boxLiteDigest() string {
	data, _ := json.Marshal(c.BoxLite)
	hash := sha256.Sum256(data)
	return hex.EncodeToString(hash[:])
}

func (c *Config) boxLiteProfile(p ProfileConfig, registry []string) (backend.TaskProfile, BoxLiteModel, error) {
	model, err := c.BoxLite.model(p)
	image := execution.BoxLiteImagePrefix + strings.Repeat("0", 64)
	if c.BoxLite != nil && c.BoxLite.Runtime.IndexSHA256 != "" {
		image = execution.BoxLiteImagePrefix + c.BoxLite.Runtime.IndexSHA256
	}
	command := []string{"acpx", "--deny-all", p.Agent}
	digest := profileDigest(p, image, command, false, nil, registry, nil)
	item := backend.TaskProfile{
		Ref: p.Ref, Label: p.Label, Agent: p.Agent, Model: p.Model, ModelRef: p.ModelRef,
		Destination: endpointLabel(model.Endpoint), NetworkMode: NetworkNone, Available: err == nil,
		Runtime: runmodel.RuntimeProfile{Ref: p.Ref, Digest: digest, Image: image, Argv: command, Model: p.ModelRef},
	}
	if err == nil {
		_, err = model.credential()
	}
	if err != nil {
		item.Available, item.UnavailableReason = false, err.Error()
	}
	return item, model, err
}

func BoxLiteProfilePreview(reg *BoxLiteConfig, agent string) (ProfileConfig, error) {
	if agent != AgentMcode && agent != AgentCodex {
		return ProfileConfig{}, configErr("BoxLite 档位只接受 mcode 或 codex")
	}
	if reg == nil {
		return ProfileConfig{}, configErr("缺少 BoxLite 运行登记")
	}
	model, ok := reg.Models[agent]
	if !ok || !boxLiteModelName.MatchString(model.Model) {
		return ProfileConfig{}, configErr("所选 Agent 缺少已登记模型路由")
	}
	if err := model.validate(agent); err != nil {
		return ProfileConfig{}, err
	}
	cfg := Config{BoxLite: reg}
	return ProfileConfig{
		Ref: agent, Agent: agent, Label: agent, Model: model.Model, ModelRef: model.Model,
		Provider: "teda-host", Isolation: IsolationBoxLite, Network: NetworkNone, CredentialStamp: cfg.boxLiteDigest(),
	}, nil
}
