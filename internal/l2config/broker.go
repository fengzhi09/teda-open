package l2config

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/pelletier/go-toml/v2"
	"go.yaml.in/yaml/v3"

	"teda/internal/backend"
	"teda/internal/goalcheck"
	"teda/internal/runmodel"
)

// 凭据相关环境变量名。值只存在于后台进程与容器环境，不进入任务、档位、事件、argv 或日志。
const (
	mcodeKeyEnv = "TEDA_L2_KEY"
	// mcodeAuthEnv / mcodeAuthStateEnv 只承载 OAuth 隔离桥接写入 tmpfs 的最小 auth.json 与 auth-state.json；
	// launcher 写盘后通过 boot.unset 从子进程环境中清除，bootSpec 与日志均不含令牌明文。
	mcodeAuthEnv      = "TEDA_L2_MCODE_AUTH"
	mcodeAuthStateEnv = "TEDA_L2_MCODE_AUTH_STATE"
	codexAuthEnv      = "TEDA_L2_CODEX_AUTH"
	piAuthEnv         = "TEDA_L2_PI_AUTH"
	// codexSecretsEnv 以 JSON 数组承载配置里的敏感叶子值，供执行器的脱敏器逐项识别；launcher 用后即删。
	codexSecretsEnv = "TEDA_L2_CODEX_SECRETS"
	codexLineBase   = "TEDA_L2_CODEX_L"
	codexMaxLines   = 24
)

var (
	envRefPattern = regexp.MustCompile(`^\$\{([A-Za-z_][A-Za-z0-9_]*)\}$`)
	codexTopKeys  = []string{"model", "model_provider", "model_reasoning_effort", "model_reasoning_summary", "model_verbosity", "approval_policy", "sandbox_mode"}
)

// SourceError 只携带凭据源问题的类别，绝不携带文件内容或解析错误原文。
type SourceError struct{ Kind string }

func (e *SourceError) Error() string { return "credential broker: " + e.Kind }

func sourceErr(kind string) error { return &SourceError{Kind: kind} }

type bootFile struct {
	Base       string   `json:"base,omitempty"`
	Path       string   `json:"path"`
	Content    string   `json:"content,omitempty"`
	ContentEnv string   `json:"content_env,omitempty"`
	LinesEnv   []string `json:"lines_env,omitempty"`
}

type bootSpec struct {
	Files      []bootFile `json:"files"`
	Unset      []string   `json:"unset"`
	SetEnv     [][]string `json:"set_env,omitempty"`
	SetEnvPath [][]string `json:"set_env_path,omitempty"`
	Cmd        []string   `json:"cmd"`
	// CA 让固定 launcher 用当前 Node 内置的公共根为本次容器或沙箱生成 PEM，只对子进程设置 Env 指向的变量。
	CA *bootCA `json:"ca,omitempty"`
}

// Codex 固定镜像内没有任何系统 CA。启动器用当前固定 Node 发行版内置的 Mozilla 公共根在容器 /tmp 下
// 生成 0600 的 PEM，并只对 Codex 子进程设置 SSL_CERT_FILE；不读取宿主证书，不关闭 TLS 校验。
// 自定义或企业 CA 不在本契约内，需另行登记。
const (
	caModeNodeBundled = "node_bundled"
	codexCAPath       = "/tmp/teda-ca/bundle.pem"
	codexCAEnv        = "SSL_CERT_FILE"
	codexCAMaxBytes   = 1 << 18
)

type bootCA struct {
	Mode     string `json:"mode"`
	Base     string `json:"base,omitempty"`
	Path     string `json:"path"`
	Env      string `json:"env"`
	MaxBytes int    `json:"max_bytes"`
}

// profileCAMode 是各档位固定的公共 CA 模式，并入档位摘要。
func profileCAMode(agent string) string {
	if agent == AgentCodex {
		return caModeNodeBundled
	}
	return ""
}

type recipe struct {
	agent    string
	model    string
	modelRef string
	provider string
	names    []string
	stamp    string
	// route 非 nil 时（仅 Docker 档位），运行专用 Resolve 会为该次运行建立受控 CONNECT relay。
	route *proxyRoute
}

// Broker 按 RuntimeProfile.Ref 选择既有的宿主凭据源，只取出指定供应商与模型的必要字段。
type Broker struct {
	home    string
	recipes map[string]recipe
	routes  map[string]proxyRoute

	relayMu      sync.Mutex
	relays       map[*relay]struct{}
	relaysClosed bool
}

// NewBroker 创建凭据解析器。此时不读取任何宿主配置，也不启动任何 listener。
func NewBroker() *Broker {
	home, _ := os.UserHomeDir()
	return newBrokerWithHome(home)
}

func newBrokerWithHome(home string) *Broker {
	return &Broker{home: home, recipes: map[string]recipe{}, routes: map[string]proxyRoute{}, relays: map[*relay]struct{}{}}
}

// Close 拒绝新的 relay 并关闭全部现有 relay 的 listener 与连接；幂等。
func (b *Broker) Close() {
	b.relayMu.Lock()
	b.relaysClosed = true
	live := b.relays
	b.relays = map[*relay]struct{}{}
	b.relayMu.Unlock()
	for r := range live {
		r.Close()
	}
}

// startTrackedRelay 为一次运行建立 Docker 侧 relay，runCtx 结束、Broker 关闭或已达上限时关闭且不留 listener。
func (b *Broker) startTrackedRelay(ctx context.Context, route proxyRoute) (*relay, error) {
	return b.startTrackedRelayWith(ctx, func() (*relay, error) {
		return startRelay(route)
	})
}

func (b *Broker) startTrackedRelayWith(ctx context.Context, factory func() (*relay, error)) (*relay, error) {
	if err := ctx.Err(); err != nil {
		return nil, sourceErr("run_context_canceled")
	}
	b.relayMu.Lock()
	if b.relaysClosed || len(b.relays) >= brokerMaxRelays {
		b.relayMu.Unlock()
		return nil, sourceErr("proxy_relay_limit")
	}
	r, err := factory()
	if err != nil {
		b.relayMu.Unlock()
		return nil, err
	}
	b.relays[r] = struct{}{}
	b.relayMu.Unlock()
	go func() {
		select {
		case <-ctx.Done():
		case <-r.closed:
		}
		r.Close()
		b.relayMu.Lock()
		delete(b.relays, r)
		b.relayMu.Unlock()
	}()
	if err := ctx.Err(); err != nil {
		r.Close()
		return nil, sourceErr("run_context_canceled")
	}
	return r, nil
}

func (b *Broker) relayCount() int {
	b.relayMu.Lock()
	defer b.relayMu.Unlock()
	return len(b.relays)
}

// Profiles 把配置里的档位变成受信登记项，并探测凭据源是否可用。探测只保留类别结论，不启动任何 listener。
func (b *Broker) Profiles(cfg *Config) ([]backend.TaskProfile, error) {
	return b.buildProfiles(cfg)
}

func (b *Broker) buildProfiles(cfg *Config) ([]backend.TaskProfile, error) {
	dockerArgv, err := launcherArgv()
	if err != nil {
		return nil, err
	}
	for _, rc := range cfg.ProxyRoutes {
		nr, err := normalizeProxyRoute(rc)
		if err != nil {
			return nil, err
		}
		b.routes[rc.Ref] = nr
	}
	out := make([]backend.TaskProfile, 0, len(cfg.Profiles))
	registry := registryLines(cfg)
	for _, p := range cfg.Profiles {
		iso := cfg.ProfileIsolation(p)
		if iso == IsolationBoxLite {
			item, _, _ := cfg.boxLiteProfile(p, registry)
			out = append(out, item)
			continue
		}
		network, mode := profileNetwork(cfg, p)
		var route *proxyRoute
		if p.ProxyRoute != "" {
			nr, ok := b.routes[p.ProxyRoute]
			if !ok {
				return nil, configErr("profile 的 proxy_route 未在 proxy_routes 登记")
			}
			route = &nr
		}

		names, err := b.credentialNames(p.Agent)
		if err != nil {
			return nil, err
		}
		if p.Agent == AgentMcode && p.Provider != minimaxAuthProvider {
			// 非 OAuth 桥接的 mcode 档位保持原有凭据变量名集合与档位摘要不变。
			names = []string{BootEnv, mcodeKeyEnv}
		}
		argv := dockerArgv
		image := profileImage(cfg, p)
		digest := profileDigest(p, image, argv, network, names, registry, route)
		rec := recipe{
			agent: p.Agent, model: p.Model, modelRef: p.ModelRef, provider: p.Provider,
			names: names, stamp: p.CredentialStamp, route: route,
		}

		runtimeModel := p.ModelRef
		if p.Agent == AgentMcode && p.Provider == minimaxAuthProvider {
			// 容器内 mcode 以 minimax 内建 provider 通告 ACP model 选项，统一由隔离 config.yaml 的
			// defaultModel / defaultModelVariant 生效，避免别名 model_ref 不在通告值列表而被拒绝。
			runtimeModel = ""
		}
		rp := runmodel.RuntimeProfile{
			Ref: p.Ref, Digest: digest, Image: image, Argv: argv,
			Model: runtimeModel, CredentialEnvNames: names, Network: network,
		}
		b.recipes[p.Ref] = rec
		item := backend.TaskProfile{Ref: p.Ref, Label: p.Label, Agent: p.Agent, Model: p.Model, ModelRef: p.ModelRef,
			Runtime: rp, NetworkMode: mode, Available: true}
		if isModelUnconfigured(p.Model, p.ModelRef) {
			item.Available = false
			item.UnavailableReason = unconfiguredProfileReason(b.home, p.Agent)
		} else {
			stamp, destination, err := b.describe(p.Agent, p.Provider, p.Model)
			if route != nil && destination != "" {
				destination += " · " + route.label()
			}
			item.Destination = destination
			switch {
			case err != nil:
				item.Available = false
				item.UnavailableReason = fmt.Sprintf("凭据源不可用（%s）。", sourceKind(err))
			case rec.stamp != "" && stamp != rec.stamp:
				item.Available = false
				item.UnavailableReason = "宿主的供应商、端点或模型配置与登记时不一致，已停用。请重新运行 teda init 确认后再用。"
			default:
				if p.Agent == AgentMcode && (strings.HasPrefix(p.ModelRef, "m:") || p.Provider == minimaxAuthProvider) {
					if verr := b.validateMcodeRecipe(b.recipes[p.Ref]); verr != nil {
						item.Available = false
						item.UnavailableReason = fmt.Sprintf("凭据源不可用（%s）。", sourceKind(verr))
					}
				}
			}
		}
		out = append(out, item)
	}
	return out, nil
}

// registryLines 是启动登记的规范化清单（按 ref 排序，顺序无关），并入每个档位摘要与配置修订。
func registryLines(cfg *Config) []string {
	var lines []string
	if cfg.Workspace != nil {
		lines = append(lines, fmt.Sprintf("board_workspace=%s|%s|%s", cfg.Workspace.ID, cfg.Workspace.Label, cfg.Workspace.Root))
	}
	workspaces := make([]WorkspaceConfig, len(cfg.Workspaces))
	copy(workspaces, cfg.Workspaces)
	sort.Slice(workspaces, func(i, j int) bool { return workspaces[i].Ref < workspaces[j].Ref })
	for _, w := range workspaces {
		lines = append(lines, fmt.Sprintf("workspace=%s|%s|%s", w.Ref, w.Label, canonicalPath(w.Path)))
		reads := make([]ReadRootConfig, len(w.ReadOnly))
		copy(reads, w.ReadOnly)
		sort.Slice(reads, func(i, j int) bool { return reads[i].Ref < reads[j].Ref })
		for _, r := range reads {
			lines = append(lines, fmt.Sprintf("read=%s|%s|%s|%s", w.Ref, r.Ref, r.Label, canonicalPath(r.Path)))
		}
		evidence := slices.Clone(w.EvidenceVerifiers)
		sort.Slice(evidence, func(i, j int) bool { return evidence[i].Ref < evidence[j].Ref })
		for _, verifier := range evidence {
			lines = append(lines, fmt.Sprintf("evidence_verifier=%s|%s|%s", w.Ref, verifier.Ref, verifier.Digest()))
		}
		if len(w.RequiredEvidenceByVerifier) > 0 {
			policies := make(map[string][]goalcheck.RequiredCheck, len(w.RequiredEvidenceByVerifier))
			for ref, checks := range w.RequiredEvidenceByVerifier {
				policies[ref] = goalcheck.CanonicalRequiredChecks(checks)
			}
			raw, _ := json.Marshal(policies)
			digest := sha256.Sum256(raw)
			lines = append(lines, fmt.Sprintf("required_evidence=%s|%x", w.Ref, digest))
		}
		for _, vRef := range cfg.BoundVerifiers(w.Ref) {
			lines = append(lines, fmt.Sprintf("binding=%s|%s", w.Ref, vRef))
		}
	}
	verifiers := make([]VerifierConfig, len(cfg.Verifiers))
	copy(verifiers, cfg.Verifiers)
	sort.Slice(verifiers, func(i, j int) bool { return verifiers[i].Ref < verifiers[j].Ref })
	for _, v := range verifiers {
		lines = append(lines, fmt.Sprintf("verifier=%s|%s|%s|%s|%s|%t", v.Ref, v.Label, v.Image, canonicalPath(v.ReadRoot), strings.Join(v.Argv, " "), v.ExitOnly))
		for _, c := range v.Checks {
			lines = append(lines, fmt.Sprintf("check=%s|%s|%s", v.Ref, c.Name, strings.Join(c.Args, " ")))
		}
		for _, p := range v.AllowedPaths {
			lines = append(lines, fmt.Sprintf("allow=%s|%s", v.Ref, p))
		}
	}
	if cfg.BoxLite != nil {
		lines = append(lines, "boxlite="+cfg.boxLiteDigest())
	}
	lines = append(lines, adviserSandboxRegistryLines(cfg)...)
	return lines
}

// checkStamp 每次运行都重新核对凭据源的非秘密配置；与登记时的指纹不一致即拒绝，不自动换供应商。
func (b *Broker) checkStamp(r recipe) error {
	stamp, _, err := b.describe(r.agent, r.provider, r.model)
	if err != nil {
		return err
	}
	if r.stamp != "" && stamp != r.stamp {
		return sourceErr("credential_source_changed")
	}
	return nil
}

func (b *Broker) describe(agent, provider, model string) (string, string, error) {

	var meta map[string]any
	destination := ""
	switch agent {
	case AgentMcode:
		if provider == minimaxAuthProvider {
			return b.describeMinimaxAuth(provider, model)
		}
		data, err := b.readHost(".minimax/config.yaml", 8<<20)
		if err != nil {
			return "", "", err
		}
		var doc map[string]any
		if yaml.Unmarshal(data, &doc) != nil {
			return "", "", sourceErr("credential_source_malformed")
		}
		providers, _ := doc["custom_provider"].(map[string]any)
		pv, _ := providers[provider].(map[string]any)
		if pv == nil {
			return "", "", sourceErr("provider_not_configured")
		}
		if enabled, ok := pv["enabled"].(bool); ok && !enabled {
			return "", "", sourceErr("provider_disabled")
		}
		options, _ := pv["options"].(map[string]any)
		baseURL, _ := options["baseURL"].(string)
		baseURL = strings.TrimSpace(baseURL)
		models, _ := pv["models"].(map[string]any)
		modelMeta := models[model]
		if modelMeta == nil || baseURL == "" || !mcodeModelAllowedByWhitelist(pv, model) {
			return "", "", sourceErr("model_not_configured")
		}
		key, err := b.resolveLiteral(options["apiKey"])
		if err != nil {
			return "", "", err
		}
		if strings.ContainsAny(key, "\x00\r\n") {
			return "", "", sourceErr("credential_value_not_injectable")
		}
		authMode, _ := options["authMode"].(string)
		api, _ := pv["api"].(string)
		meta = map[string]any{
			"provider":      provider,
			"model":         model,
			"api":           api,
			"auth_mode":     authMode,
			"base_url":      baseURL,
			"model_options": scrubSensitive(modelMeta),
		}
		destination = provider + " · " + endpointLabel(baseURL)
	case AgentCodex:
		data, err := b.readHost(".codex/config.toml", 2<<20)
		if err != nil {
			return "", "", err
		}
		var doc map[string]any
		if toml.Unmarshal(data, &doc) != nil {
			return "", "", sourceErr("credential_source_malformed")
		}
		selected, _ := doc["model_provider"].(string)
		if selected == "" {
			selected = "openai"
		}
		var table any
		if providers, ok := doc["model_providers"].(map[string]any); ok {
			if raw, ok := providers[selected].(map[string]any); ok {
				if codexNeedsHostEnv(raw) {
					return "", "", sourceErr("provider_env_auth_unsupported")
				}
				table = scrubSensitive(raw)
			}
		}
		meta = map[string]any{"model": model, "provider": selected, "provider_table": table, "reasoning_effort": doc["model_reasoning_effort"]}
		destination = "codex · " + selected
		var customBaseURL string
		if pv, ok := table.(map[string]any); ok {
			if u, _ := pv["base_url"].(string); strings.TrimSpace(u) != "" {
				customBaseURL = strings.TrimSpace(u)
				destination += " · " + endpointLabel(customBaseURL)
			}
		}
	case AgentPi:
		data, err := b.readHost(".pi/agent/settings.json", 4<<20)
		if err != nil {
			return "", "", err
		}
		var settings map[string]any
		if json.Unmarshal(data, &settings) != nil {
			return "", "", sourceErr("credential_source_malformed")
		}
		meta = map[string]any{
			"model":           model,
			"provider":        provider,
			"defaultProvider": settings["defaultProvider"],
			"defaultModel":    settings["defaultModel"],
		}
		destination = "pi"
		if strings.TrimSpace(provider) != "" {
			destination += " · " + strings.TrimSpace(provider)
		}
	default:
		return "", "", sourceErr("unknown_profile")
	}
	raw, err := json.Marshal(meta)
	if err != nil {
		return "", "", sourceErr("credential_source_malformed")
	}
	sum := sha256.Sum256(append([]byte(agent+"|"), raw...))
	return hex.EncodeToString(sum[:]), destination, nil
}

// endpointLabel 只保留协议与主机，不输出路径、查询或凭据。
func endpointLabel(raw string) string {
	if raw == "" {
		return "默认端点"
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "未识别端点"
	}
	return u.Scheme + "://" + u.Host
}

// Resolve 是 execution.CredentialResolver。每次运行重新读取宿主配置，以拿到刷新后的令牌；
// Docker 下登记了代理路由的档位在此为本次运行建立随 runCtx 释放的 relay；
func (b *Broker) Resolve(ctx context.Context, profile runmodel.RuntimeProfile) (map[string]string, error) {
	vals, r, err := b.resolveValues(profile.Ref)
	if err != nil {
		return nil, err
	}
	if r.route != nil {
		rl, err := b.startTrackedRelay(ctx, *r.route)
		if err != nil {
			return nil, err
		}
		for k, v := range rl.proxyEnv() {
			vals[k] = v
		}
	}
	return vals, nil
}

// resolveValues 是没有副作用的凭据解析：只读宿主配置并校验返回值，不启动任何 listener。
func (b *Broker) resolveValues(ref string) (map[string]string, recipe, error) {
	r, ok := b.recipes[ref]
	if !ok {
		return nil, r, sourceErr("unknown_profile")
	}
	if isModelUnconfigured(r.model, r.modelRef) {
		return nil, r, sourceErr("model_not_configured")
	}
	stamp, _, err := b.describe(r.agent, r.provider, r.model)
	if err != nil {
		return nil, r, err
	}
	if r.stamp != "" && stamp != r.stamp {
		return nil, r, sourceErr("credential_source_changed")
	}
	var vals map[string]string
	switch r.agent {
	case AgentMcode:
		vals, err = b.resolveMcode(r)
	case AgentCodex:
		vals, err = b.resolveCodex(r)
	case AgentPi:
		vals, err = b.resolvePi(r)
	default:
		err = sourceErr("unknown_profile")
	}
	if err != nil {
		return nil, r, err
	}
	allowed := map[string]bool{}
	for _, n := range r.names {
		allowed[n] = true
	}
	for k, v := range vals {
		if !allowed[k] {
			return nil, r, sourceErr("internal_name_mismatch")
		}
		if strings.ContainsAny(v, "\x00\r\n") {
			return nil, r, sourceErr("credential_value_not_injectable")
		}
	}
	return vals, r, nil
}

// Probe 执行一次纯解析并丢弃结果，只返回类别错误；它绝不启动 relay 或 listener。
func (b *Broker) Probe(ref string) error {
	_, _, err := b.resolveValues(ref)
	return err
}

func sourceKind(err error) string {
	var se *SourceError
	if errors.As(err, &se) {
		return se.Kind
	}
	return "unknown"
}

func (b *Broker) credentialNames(agent string) ([]string, error) {
	switch agent {
	case AgentMcode:
		return []string{BootEnv, mcodeKeyEnv, mcodeAuthEnv, mcodeAuthStateEnv}, nil
	case AgentPi:
		return []string{BootEnv, piAuthEnv}, nil
	case AgentCodex:
		// 代理变量名先登记：登记了路由的运行才会由 Resolve 返回它们的值，未登记路由的运行不设置任何代理。
		names := []string{BootEnv, codexAuthEnv, codexSecretsEnv}
		names = append(names, proxyEnvNames()...)
		for i := 0; i < codexMaxLines; i++ {
			names = append(names, fmt.Sprintf("%s%02d", codexLineBase, i))
		}
		return names, nil
	default:
		return nil, sourceErr("unknown_profile")
	}
}

func (b *Broker) readHost(rel string, max int64) ([]byte, error) {
	if b.home == "" {
		return nil, sourceErr("credential_source_missing")
	}
	f, err := os.Open(filepath.Join(b.home, rel))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, sourceErr("credential_source_missing")
		}
		return nil, sourceErr("credential_source_unreadable")
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > max {
		return nil, sourceErr("credential_source_unreadable")
	}
	data, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil || int64(len(data)) > max {
		return nil, sourceErr("credential_source_unreadable")
	}
	return data, nil
}

func bootValue(boot bootSpec) (string, error) {
	raw, err := json.Marshal(boot)
	if err != nil {
		return "", sourceErr("boot_not_serializable")
	}
	return string(raw), nil
}

// validateMcodeRecipe 只读核对已登记的 mcode ACP model_ref 与宿主模型元信息是否一致，
// 不修改配置、不回退其它模型，也不泄露敏感字段。
func (b *Broker) validateMcodeRecipe(r recipe) error {
	if r.provider == minimaxAuthProvider {
		return b.validateMinimaxAuthMcodeRecipe(r)
	}
	doc, err := readMcodeHostDoc(b)
	if err != nil {
		return err
	}
	providers, _ := doc["custom_provider"].(map[string]any)
	provider, _ := providers[r.provider].(map[string]any)
	if provider == nil {
		return sourceErr("provider_not_configured")
	}
	if enabled, ok := provider["enabled"].(bool); ok && !enabled {
		return sourceErr("provider_disabled")
	}
	models, _ := provider["models"].(map[string]any)
	meta := models[r.model]
	if meta == nil || !mcodeModelAllowedByWhitelist(provider, r.model) {
		return sourceErr("model_not_configured")
	}
	_, _, err = mcodeResolveRecipeVariant(r.provider, r.model, r.modelRef, meta)
	return err
}

// resolveMcode 构造只含目标供应商与单个模型的隔离配置；apiKey 写成完整环境引用，由 mcode 在容器内展开。
func (b *Broker) resolveMcode(r recipe) (map[string]string, error) {
	if r.provider == minimaxAuthProvider {
		return b.resolveMinimaxAuthMcode(r)
	}
	data, err := b.readHost(".minimax/config.yaml", 8<<20)
	if err != nil {
		return nil, err
	}
	var doc map[string]any
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, sourceErr("credential_source_malformed")
	}
	providers, _ := doc["custom_provider"].(map[string]any)
	provider, _ := providers[r.provider].(map[string]any)
	if provider == nil {
		return nil, sourceErr("provider_not_configured")
	}
	if enabled, ok := provider["enabled"].(bool); ok && !enabled {
		return nil, sourceErr("provider_disabled")
	}
	options, _ := provider["options"].(map[string]any)
	baseURL, _ := options["baseURL"].(string)
	baseURL = strings.TrimSpace(baseURL)
	key, err := b.resolveLiteral(options["apiKey"])
	if err != nil {
		return nil, err
	}
	models, _ := provider["models"].(map[string]any)
	meta := models[r.model]
	if meta == nil || baseURL == "" || !mcodeModelAllowedByWhitelist(provider, r.model) {
		return nil, sourceErr("model_not_configured")
	}
	needDefaultVariant, defaultModelVariant, err := mcodeResolveRecipeVariant(r.provider, r.model, r.modelRef, meta)
	if err != nil {
		return nil, err
	}
	authMode, _ := options["authMode"].(string)
	if authMode == "" {
		authMode = "api-key"
	}
	kind, _ := provider["kind"].(string)
	if kind == "" {
		kind = "custom"
	}
	api, _ := provider["api"].(string)
	minimal := map[string]any{
		"defaultModel":     "custom_provider:" + r.provider + "/" + r.model,
		"advisor":          map[string]any{"enabled": false},
		"defaultAdvisor":   map[string]any{"enabled": false},
		"dataContribution": map[string]any{"enabled": false},
		"custom_provider": map[string]any{r.provider: map[string]any{
			"kind": kind, "enabled": true, "api": api,
			"options":   map[string]any{"baseURL": baseURL, "authMode": authMode, "apiKey": "${" + mcodeKeyEnv + "}"},
			"models":    map[string]any{r.model: meta},
			"whitelist": []string{r.model},
		}},
	}
	if needDefaultVariant {
		minimal["defaultModelVariant"] = defaultModelVariant
	}
	body, err := json.Marshal(minimal)
	if err != nil {
		return nil, sourceErr("credential_source_malformed")
	}
	boot := bootSpec{
		Files: []bootFile{
			{Path: "/tmp/mdata/config.yaml", Content: string(body)},
			{Path: "/home/teda/.minimax/config.yaml", Content: string(body)},
		},
		Unset: []string{BootEnv},
		Cmd:   []string{mcodeCLI, "acp"},
	}
	value, err := bootValue(boot)
	if err != nil {
		return nil, err
	}
	return map[string]string{BootEnv: value, mcodeKeyEnv: key}, nil
}

const (
	minimaxAuthProvider    = "minimax-auth"
	mcodeManagedProviderID = "minimax"
	mcodeOAuthBuildEnv     = "prod"
	mcodeOAuthClientID     = "mcode-public"
	mcodeOAuthAudience     = "agent-backend"
	mcodeOAuthScope        = "agent.default"
	mcodeContainerDataDir  = "/tmp/mdata"
	mcodeOAuthMaxBytes     = 1 << 20
	mcodeManagedCNBaseURL  = "https://agent.minimaxi.com/mavis/api/v1/llm/v1"
	mcodeManagedENBaseURL  = "https://agent.minimax.io/mavis/api/v1/llm/v1"
)

type minimaxAuthRecord struct {
	accessToken  string
	refreshToken string
	expiresAtMs  int64
	generation   int64
	loginEpoch   string
	region       string
}

type minimaxAuthPlan struct {
	model               string
	region              string
	baseURL             string
	meta                map[string]any
	credential          minimaxAuthRecord
	needDefaultVariant  bool
	defaultModelVariant string
}

// describeMinimaxAuth 只把非秘密模型配置与 OAuth 域计入 stamp；令牌轮换不改变 stamp，
// 但凭据文件缺失或损坏会让档位在登记探测时显示不可用。
func (b *Broker) describeMinimaxAuth(provider, model string) (string, string, error) {
	cred, err := b.readMinimaxAuthOAuth()
	if err != nil {
		return "", "", err
	}
	doc, err := b.readOptionalMcodeHostDoc()
	if err != nil {
		return "", "", err
	}
	meta, baseURL := minimaxAuthModelMeta(doc, model, cred.region)
	info := map[string]any{
		"provider":      provider,
		"model":         model,
		"api":           "anthropic-messages",
		"auth_mode":     "managed-login",
		"base_url":      baseURL,
		"model_options": scrubSensitive(meta),
		"oauth_region":  cred.region,
	}
	raw, err := json.Marshal(info)
	if err != nil {
		return "", "", sourceErr("credential_source_malformed")
	}
	sum := sha256.Sum256(append([]byte(AgentMcode+"|"), raw...))
	return hex.EncodeToString(sum[:]), provider + " · " + endpointLabel(baseURL), nil
}

func (b *Broker) readOptionalMcodeHostDoc() (map[string]any, error) {
	doc, err := readMcodeHostDoc(b)
	if err != nil {
		if sourceKind(err) == "credential_source_missing" {
			return map[string]any{}, nil
		}
		return nil, err
	}
	if doc == nil {
		doc = map[string]any{}
	}
	return doc, nil
}

func minimaxAuthModelMeta(doc map[string]any, model, region string) (map[string]any, string) {
	baseURL := mcodeManagedCNBaseURL
	if region == "en" {
		baseURL = mcodeManagedENBaseURL
	}
	var meta map[string]any
	provider, _ := doc["provider"].(map[string]any)
	pm, _ := provider[mcodeManagedProviderID].(map[string]any)
	if pm != nil {
		if opts, _ := pm["options"].(map[string]any); opts != nil {
			if u, _ := opts["baseURL"].(string); strings.TrimSpace(u) != "" && !hasControlChars(u) {
				baseURL = strings.TrimSpace(u)
			}
		}
		if models, _ := pm["models"].(map[string]any); models != nil {
			if m, _ := models[model].(map[string]any); m != nil {
				meta = m
			}
		}
	}
	if meta == nil {
		meta = map[string]any{"name": model, "reasoning": true}
	}
	return meta, baseURL
}

// parseMinimaxAuthModelRef 支持 m:minimax-auth:<model>、:u / :v:<variant> 与 minimax-auth/<model>，
// 与 custom_provider 的 model_ref 解析分开，不改变既有 parseMcodeDefaultModel 的行为。
func parseMinimaxAuthModelRef(raw string) (parsedMcodeDefaultModel, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return parsedMcodeDefaultModel{}, sourceErr("default_model_unsupported")
	}
	if strings.HasPrefix(raw, minimaxAuthProvider+"/") {
		model, err := url.PathUnescape(strings.TrimPrefix(raw, minimaxAuthProvider+"/"))
		if err != nil || !validMinimaxAuthModel(model) {
			return parsedMcodeDefaultModel{}, sourceErr("default_model_unsupported")
		}
		return parsedMcodeDefaultModel{provider: minimaxAuthProvider, model: model, variantMode: mcodeVariantAuto}, nil
	}
	if !strings.HasPrefix(raw, "m:") {
		return parsedMcodeDefaultModel{}, sourceErr("default_model_unsupported")
	}
	parts := strings.Split(strings.TrimPrefix(raw, "m:"), ":")
	var encProvider, encModel, encVariant string
	var mode mcodeVariantMode
	switch {
	case len(parts) == 2:
		encProvider, encModel = parts[0], parts[1]
		mode = mcodeVariantAuto
	case len(parts) == 3 && parts[2] == "u":
		// ACP 的 :u 表示不强制指定变体，落到模型默认变体。
		encProvider, encModel = parts[0], parts[1]
		mode = mcodeVariantAuto
	case len(parts) == 4 && parts[2] == "v":
		encProvider, encModel, encVariant = parts[0], parts[1], parts[3]
		mode = mcodeVariantExplicit
	default:
		return parsedMcodeDefaultModel{}, sourceErr("default_model_unsupported")
	}
	provider, err1 := url.PathUnescape(encProvider)
	model, err2 := url.PathUnescape(encModel)
	variant := ""
	var err3 error
	if mode == mcodeVariantExplicit {
		variant, err3 = url.PathUnescape(encVariant)
	}
	if err1 != nil || err2 != nil || err3 != nil || provider != minimaxAuthProvider ||
		!validMinimaxAuthModel(model) || hasControlChars(variant) {
		return parsedMcodeDefaultModel{}, sourceErr("default_model_unsupported")
	}
	return parsedMcodeDefaultModel{provider: provider, model: model, variantMode: mode, variant: variant}, nil
}

func validMinimaxAuthModel(model string) bool {
	return model != "" && strings.TrimSpace(model) == model && !hasControlChars(model)
}

func (b *Broker) readMinimaxAuthOAuth() (minimaxAuthRecord, error) {
	candidates := []struct{ rel, region string }{
		{".minimax/auth/prod/cn/mcode-public/auth.json", "cn"},
		{".minimax/auth/prod/en/mcode-public/auth.json", "en"},
		{".minimax/auth/prod/mcode-public/auth.json", ""},
		{".minimax/auth/prod/cn/auth.json", "cn"},
		{".minimax/auth/prod/en/auth.json", "en"},
		{".minimax/auth/prod/auth.json", ""},
	}
	for _, cand := range candidates {
		data, err := b.readHost(cand.rel, mcodeOAuthMaxBytes)
		if err != nil {
			if sourceKind(err) == "credential_source_missing" {
				continue
			}
			return minimaxAuthRecord{}, err
		}
		rec, err := parseMinimaxAuthPayload(data)
		if err != nil {
			return minimaxAuthRecord{}, err
		}
		region := cand.region
		if region == "" {
			region = b.minimaxAuthStateRegion(cand.rel)
		}
		rec.region = region
		return rec, nil
	}
	return minimaxAuthRecord{}, sourceErr("credential_source_missing")
}

func (b *Broker) minimaxAuthStateRegion(authRel string) string {
	stateRel := strings.TrimSuffix(authRel, "auth.json") + "auth-state.json"
	data, err := b.readHost(stateRel, mcodeOAuthMaxBytes)
	if err != nil || !json.Valid(data) {
		return "cn"
	}
	var state map[string]any
	if json.Unmarshal(data, &state) != nil {
		return "cn"
	}
	if r, _ := state["region"].(string); r == "cn" || r == "en" {
		return r
	}
	return "cn"
}

func parseMinimaxAuthPayload(data []byte) (minimaxAuthRecord, error) {
	if !json.Valid(data) {
		return minimaxAuthRecord{}, sourceErr("credential_source_malformed")
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var doc map[string]any
	if err := dec.Decode(&doc); err != nil || doc == nil {
		return minimaxAuthRecord{}, sourceErr("credential_source_malformed")
	}
	if rawRecords, has := doc["records"]; has {
		records, ok := rawRecords.(map[string]any)
		if !ok {
			return minimaxAuthRecord{}, sourceErr("credential_source_malformed")
		}
		for _, key := range sortedKeys(records) {
			recMap, ok := records[key].(map[string]any)
			if !ok {
				continue
			}
			if rec, ok := minimaxAuthRecordFromMap(recMap); ok {
				return rec, nil
			}
		}
		return minimaxAuthRecord{}, sourceErr("credential_source_malformed")
	}
	if rec, ok := minimaxAuthRecordFromMap(doc); ok {
		return rec, nil
	}
	return minimaxAuthRecord{}, sourceErr("credential_source_malformed")
}

func minimaxAuthRecordFromMap(m map[string]any) (minimaxAuthRecord, bool) {
	at, _ := m["accessToken"].(string)
	rt, _ := m["refreshToken"].(string)
	at = strings.TrimSpace(at)
	rt = strings.TrimSpace(rt)
	if at == "" || rt == "" || strings.ContainsAny(at, "\x00\r\n") || strings.ContainsAny(rt, "\x00\r\n") {
		return minimaxAuthRecord{}, false
	}
	expiresAt, ok := minimaxAuthInt64(m["expiresAtMs"])
	if !ok || expiresAt <= 0 {
		expiresAt = time.Now().Add(time.Hour).UnixMilli()
	}
	gen, ok := minimaxAuthInt64(m["generation"])
	if !ok || gen < 0 {
		gen = 0
	}
	loginEpoch, _ := m["loginEpoch"].(string)
	if strings.ContainsAny(loginEpoch, "\x00\r\n") {
		loginEpoch = ""
	}
	return minimaxAuthRecord{
		accessToken:  at,
		refreshToken: rt,
		expiresAtMs:  expiresAt,
		generation:   gen,
		loginEpoch:   loginEpoch,
	}, true
}

func minimaxAuthInt64(v any) (int64, bool) {
	n, ok := v.(json.Number)
	if !ok {
		return 0, false
	}
	if i, err := n.Int64(); err == nil {
		return i, true
	}
	f, err := n.Float64()
	if err != nil {
		return 0, false
	}
	return int64(f), true
}

func (b *Broker) resolveMinimaxAuthPlan(r recipe) (*minimaxAuthPlan, error) {
	parsed, err := parseMinimaxAuthModelRef(r.modelRef)
	if err != nil {
		return nil, err
	}
	if r.model == "" {
		return nil, sourceErr("model_not_configured")
	}
	if parsed.provider != minimaxAuthProvider || parsed.model != r.model {
		return nil, sourceErr("default_model_unsupported")
	}
	cred, err := b.readMinimaxAuthOAuth()
	if err != nil {
		return nil, err
	}
	doc, err := b.readOptionalMcodeHostDoc()
	if err != nil {
		return nil, err
	}
	meta, baseURL := minimaxAuthModelMeta(doc, r.model, cred.region)
	resolved, err := resolveMcodeVariant(meta, parsed)
	if err != nil {
		return nil, err
	}
	plan := &minimaxAuthPlan{
		model:      r.model,
		region:     cred.region,
		baseURL:    baseURL,
		meta:       meta,
		credential: cred,
	}
	if resolved.hasVariant {
		if resolved.variant != "" {
			plan.needDefaultVariant = true
			plan.defaultModelVariant = resolved.variant
		} else if parsed.variantMode == mcodeVariantExplicit {
			plan.needDefaultVariant = true
		}
	}
	return plan, nil
}

func (b *Broker) validateMinimaxAuthMcodeRecipe(r recipe) error {
	_, err := b.resolveMinimaxAuthPlan(r)
	return err
}

// resolveMinimaxAuthMcode 把宿主的 mcode-public OAuth 登录态映射为容器内 minimax 内建 provider 的
// managed-login 配置与最小 auth 文件。明文令牌只经 ContentEnv 环境变量传递，bootSpec 内不含令牌，
// 写盘后 launcher 删除对应环境变量；容器内刷新只写容器 tmpfs，不回写宿主 auth 目录。
func (b *Broker) resolveMinimaxAuthMcode(r recipe) (map[string]string, error) {
	plan, err := b.resolveMinimaxAuthPlan(r)
	if err != nil {
		return nil, err
	}
	minimal := map[string]any{
		"defaultModel":       mcodeManagedProviderID + "/" + plan.model,
		"minimaxModelSource": "token_plan",
		"advisor":            map[string]any{"enabled": false},
		"defaultAdvisor":     map[string]any{"enabled": false},
		"dataContribution":   map[string]any{"enabled": false},
		"provider": map[string]any{mcodeManagedProviderID: map[string]any{
			"enabled": true,
			"npm":     "@ai-sdk/anthropic",
			"api":     "anthropic-messages",
			"options": map[string]any{
				"baseURL":  plan.baseURL,
				"authMode": "managed-login",
			},
			"models":    map[string]any{plan.model: plan.meta},
			"whitelist": []string{plan.model},
		}},
	}
	if plan.needDefaultVariant {
		minimal["defaultModelVariant"] = plan.defaultModelVariant
	}
	configBody, err := json.Marshal(minimal)
	if err != nil {
		return nil, sourceErr("credential_source_malformed")
	}

	authHome := mcodeContainerDataDir + "/auth"
	namespaceDir := authHome + "/" + mcodeOAuthBuildEnv + "/" + plan.region + "/" + mcodeOAuthClientID
	// mcode 的记录 account 键包含 authHome 哈希，容器内 authHome 与宿主不同，必须按容器路径重算。
	accountSum := sha256.Sum256([]byte(authHome + "\x00" + mcodeOAuthClientID))
	service := "com.minimax.mcode.oauth." + mcodeOAuthBuildEnv + "." + plan.region
	recordKey := service + "\x00" + base64.RawURLEncoding.EncodeToString(accountSum[:])

	scopes := []string{mcodeOAuthScope}
	cred := plan.credential
	record := map[string]any{
		"schemaVersion": 1,
		"accessToken":   cred.accessToken,
		"refreshToken":  cred.refreshToken,
		"tokenType":     "Bearer",
		"clientId":      mcodeOAuthClientID,
		"scopes":        scopes,
		"audience":      mcodeOAuthAudience,
		"expiresAtMs":   cred.expiresAtMs,
		"generation":    cred.generation,
	}
	if cred.loginEpoch != "" {
		record["loginEpoch"] = cred.loginEpoch
	}
	authBody, err := json.Marshal(map[string]any{
		"schemaVersion": 1,
		"records":       map[string]any{recordKey: record},
	})
	if err != nil {
		return nil, sourceErr("credential_source_malformed")
	}
	stateBody, err := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"status":        "authenticated",
		"storeKind":     "file",
		"clientId":      mcodeOAuthClientID,
		"scopes":        scopes,
		"audience":      mcodeOAuthAudience,
		"buildEnv":      mcodeOAuthBuildEnv,
		"region":        plan.region,
		"generation":    cred.generation,
		"expiresAtMs":   cred.expiresAtMs,
	})
	if err != nil {
		return nil, sourceErr("credential_source_malformed")
	}

	boot := bootSpec{
		Files: []bootFile{
			{Path: mcodeContainerDataDir + "/config.yaml", Content: string(configBody)},
			{Path: "/home/teda/.minimax/config.yaml", Content: string(configBody)},
			{Path: namespaceDir + "/auth.json", ContentEnv: mcodeAuthEnv},
			{Path: namespaceDir + "/auth-state.json", ContentEnv: mcodeAuthStateEnv},
		},
		Unset:  []string{BootEnv, mcodeAuthEnv, mcodeAuthStateEnv},
		SetEnv: [][]string{{"MAVIS_REGION", plan.region}, {"MAVIS_BUILD_ENV", mcodeOAuthBuildEnv}},
		Cmd:    []string{mcodeCLI, "acp"},
	}
	bootJSON, err := bootValue(boot)
	if err != nil {
		return nil, err
	}
	return map[string]string{
		BootEnv:           bootJSON,
		mcodeAuthEnv:      string(authBody),
		mcodeAuthStateEnv: string(stateBody),
	}, nil
}

// providerTable 取出唯一被复制的 provider 表；没有自定义 provider 时为空。
func providerTable(minimal map[string]any) map[string]any {
	providers, _ := minimal["model_providers"].(map[string]any)
	for _, v := range providers {
		if table, ok := v.(map[string]any); ok {
			return table
		}
	}
	return nil
}

func sortedKeys(table map[string]any) []string {
	keys := make([]string, 0, len(table))
	for k := range table {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// leafKind 是 provider 表里一个字符串叶子的类别。秘密值进脱敏清单并从 stamp 抹去；
// env_key、env_http_headers 存的是环境变量名而不是密钥值，原名留在 stamp 里以绑定凭据来源。
type leafKind int

const (
	leafPlain leafKind = iota
	leafSecret
	leafEnvName
)

var sensitiveLeafPattern = regexp.MustCompile(`(?i)token|key|secret|password|auth|cookie|credential`)

func sensitiveLeaf(key string) bool { return sensitiveLeafPattern.MatchString(key) }

// childKind 判定键 key 下值的类别。env_key 是单个环境变量名，env_http_headers 是认证头到环境变量名的表：
// 名字参与 stamp、不进秘密清单，并优先于敏感名匹配。http_headers 内的叶子与敏感名下的叶子都是秘密值，
// 嵌套表与列表继承所在容器的类别。
func childKind(parent leafKind, key string, val any) leafKind {
	switch key {
	case "env_key":
		if _, ok := val.(string); ok {
			return leafEnvName
		}
		return leafPlain
	case "env_http_headers":
		return leafEnvName
	case "http_headers":
		return leafSecret
	}
	if parent != leafPlain {
		return parent
	}
	if sensitiveLeaf(key) {
		return leafSecret
	}
	return leafPlain
}

type providerLeaf struct {
	path  string
	value string
	kind  leafKind
}

// providerLeaves 按路径字典序列出 toml.Unmarshal 结果里的全部字符串叶子，递归进入嵌套表与列表。
func providerLeaves(v any) []providerLeaf {
	var out []providerLeaf
	var walk func(v any, path []string, parent leafKind)
	walk = func(v any, path []string, parent leafKind) {
		switch t := v.(type) {
		case map[string]any:
			for _, k := range sortedKeys(t) {
				walk(t[k], append(path, k), childKind(parent, k, t[k]))
			}
		case []any:
			for _, e := range t {
				walk(e, path, parent)
			}
		case string:
			out = append(out, providerLeaf{path: strings.Join(path, "."), value: t, kind: parent})
		}
	}
	walk(v, nil, leafPlain)
	return out
}

// codexNeedsHostEnv 判定 provider 是否要在运行时读取宿主环境变量。本 broker 只复制 config.toml 与 auth.json，
// 不注入宿主环境，这类档位必须明确不可用，而不是可用却必然失败；内置 openai 与仅用 http_headers 的 provider 不受影响。
func codexNeedsHostEnv(table map[string]any) bool {
	if name, _ := table["env_key"].(string); name != "" {
		return true
	}
	headers, _ := table["env_http_headers"].(map[string]any)
	return len(headers) > 0
}

// scrubSensitive 递归复制 provider 表，把秘密叶子替换成固定标记（空值保留为空），环境变量名与非秘密配置原样保留：
// stamp 只覆盖端点、认证方式与凭据来源的变量名，单纯轮换秘密值不改变 stamp。
func scrubSensitive(v any) any { return scrubNode(v, leafPlain) }

func scrubNode(v any, kind leafKind) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			out[k] = scrubNode(val, childKind(kind, k, val))
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = scrubNode(e, kind)
		}
		return out
	case string:
		if kind == leafSecret && t != "" {
			return "<set>"
		}
	}
	return v
}

func (b *Broker) resolveLiteral(v any) (string, error) {
	text, _ := v.(string)
	if text == "" {
		return "", sourceErr("api_key_not_configured")
	}
	if m := envRefPattern.FindStringSubmatch(text); m != nil {
		if value, ok := os.LookupEnv(m[1]); ok && value != "" {
			return value, nil
		}
		return "", sourceErr("api_key_env_unresolved")
	}
	return text, nil
}

// resolveCodex 用 TOML 解析器读取宿主配置，只复制顶层模型选择与当前选中的那一个 provider，
// 连同 auth.json 一起经内存环境交给容器内启动器写入 tmpfs 的 CODEX_HOME。
func (b *Broker) resolveCodex(r recipe) (map[string]string, error) {
	tomlData, err := b.readHost(".codex/config.toml", 2<<20)
	if err != nil {
		return nil, err
	}
	var doc map[string]any
	if err := toml.Unmarshal(tomlData, &doc); err != nil {
		return nil, sourceErr("credential_source_malformed")
	}
	model, _ := doc["model"].(string)
	if model != r.model {
		return nil, sourceErr("host_model_mismatch")
	}
	authData, err := b.readHost(".codex/auth.json", 1<<20)
	if err != nil {
		return nil, err
	}
	var compact bytes.Buffer
	if !json.Valid(authData) {
		return nil, sourceErr("credential_source_malformed")
	}
	if err := json.Compact(&compact, authData); err != nil {
		return nil, sourceErr("credential_source_malformed")
	}
	minimal := map[string]any{}
	for _, k := range codexTopKeys {
		if v, ok := doc[k]; ok {
			minimal[k] = v
		}
	}
	if selected, _ := doc["model_provider"].(string); selected != "" {
		if providers, ok := doc["model_providers"].(map[string]any); ok {
			if pv, ok := providers[selected].(map[string]any); ok {
				minimal["model_providers"] = map[string]any{selected: pv}
			}
		}
	}
	text, err := toml.Marshal(minimal)
	if err != nil {
		return nil, sourceErr("credential_source_malformed")
	}
	lines := []string{}
	for _, line := range strings.Split(strings.ReplaceAll(string(text), "\r", ""), "\n") {
		if strings.TrimSpace(line) != "" {
			lines = append(lines, line)
		}
	}
	if len(lines) == 0 || len(lines) > codexMaxLines {
		return nil, sourceErr("codex_config_too_large")
	}
	// 选中 provider 表里的秘密叶子（含 http_headers 等嵌套表与列表）逐项交给执行器的脱敏器识别；
	// env_key / env_http_headers 这类环境变量名不是秘密，不进入清单。
	var secrets []string
	for _, l := range providerLeaves(providerTable(minimal)) {
		if l.kind == leafSecret && l.value != "" {
			secrets = append(secrets, l.value)
		}
	}
	secretJSON, err := json.Marshal(secrets)
	if err != nil {
		return nil, sourceErr("credential_source_malformed")
	}
	vals := map[string]string{BootEnv: "", codexAuthEnv: compact.String(), codexSecretsEnv: string(secretJSON)}
	lineNames := make([]string, 0, len(lines))
	for i, line := range lines {
		name := fmt.Sprintf("%s%02d", codexLineBase, i)
		lineNames = append(lineNames, name)
		vals[name] = line
	}
	boot := bootSpec{
		CA: &bootCA{Mode: caModeNodeBundled, Path: codexCAPath, Env: codexCAEnv, MaxBytes: codexCAMaxBytes},
		Files: []bootFile{
			{Path: "/tmp/codex-home/auth.json", ContentEnv: codexAuthEnv},
			{Path: "/tmp/codex-home/config.toml", LinesEnv: lineNames},
		},
		// 宿主或镜像可能带入的其它 CA 来源一律清除，只保留启动器本次生成的 Node 内置公共根。
		Unset:  append([]string{BootEnv, codexAuthEnv, codexSecretsEnv, codexCAEnv, "SSL_CERT_DIR", "NODE_EXTRA_CA_CERTS", "CODEX_CA_CERTIFICATE"}, lineNames...),
		SetEnv: [][]string{{"CODEX_HOME", "/tmp/codex-home"}},
		Cmd:    []string{codexCLI},
	}
	value, err := bootValue(boot)
	if err != nil {
		return nil, err
	}
	vals[BootEnv] = value
	return vals, nil
}

// resolvePi 读取宿主 ~/.pi/agent/settings.json 与 auth.json，在隔离目录启动原生 pi --mode rpc。
func (b *Broker) resolvePi(r recipe) (map[string]string, error) {
	settingsRaw, err := b.readHost(".pi/agent/settings.json", 4<<20)
	if err != nil {
		return nil, err
	}
	var settings map[string]any
	if err := json.Unmarshal(settingsRaw, &settings); err != nil {
		return nil, sourceErr("credential_source_malformed")
	}
	authRaw, err := b.readHost(".pi/agent/auth.json", 4<<20)
	if err != nil {
		return nil, sourceErr("api_key_not_configured")
	}
	var authCheck map[string]any
	if err := json.Unmarshal(authRaw, &authCheck); err != nil || len(authCheck) == 0 {
		return nil, sourceErr("api_key_not_configured")
	}
	minimal := map[string]any{
		"quietStartup": true,
	}
	if p := strings.TrimSpace(r.provider); p != "" {
		minimal["defaultProvider"] = p
	}
	if m := strings.TrimSpace(r.model); m != "" && m != "pi-default" {
		minimal["defaultModel"] = m
	}
	body, err := json.Marshal(minimal)
	if err != nil {
		return nil, sourceErr("credential_source_malformed")
	}
	cmd := []string{piCLI, "--mode", "rpc"}
	if strings.TrimSpace(r.model) != "" && r.model != "pi-default" {
		cmd = append(cmd, "--model", r.model)
	}
	boot := bootSpec{
		Files: []bootFile{
			{Path: "/tmp/pi-home/settings.json", Content: string(body)},
			{Path: "/tmp/pi-home/auth.json", ContentEnv: piAuthEnv},
		},
		Unset:  []string{BootEnv, piAuthEnv},
		SetEnv: [][]string{{"PI_CODING_AGENT_DIR", "/tmp/pi-home"}},
		Cmd:    cmd,
	}
	value, err := bootValue(boot)
	if err != nil {
		return nil, err
	}
	return map[string]string{BootEnv: value, piAuthEnv: string(bytes.TrimSpace(authRaw))}, nil
}
