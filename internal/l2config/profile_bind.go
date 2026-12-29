package l2config

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"strings"

	"github.com/pelletier/go-toml/v2"
	"go.yaml.in/yaml/v3"
)

// PreviewAgentProfile 只读读取受信本机宿主非秘密配置，返回与首次自动登记完全一致的档位配置、
// 非秘密凭据指纹与精确的 Agent/Provider/Model/ModelRef；缺失或不受支持时返回类别错误，绝不伪造。
func PreviewAgentProfile(agent string) (ProfileConfig, error) {
	home, _ := os.UserHomeDir()
	return resolveHostAgentProfile(home, strings.TrimSpace(agent))
}

func resolveHostAgentProfile(home, agent string) (ProfileConfig, error) {
	b := newBrokerWithHome(home)
	switch agent {
	case AgentMcode:
		return resolveMcodeHostProfile(b)
	case AgentCodex:
		return resolveCodexHostProfile(b)
	case AgentPi:
		return resolvePiHostProfile(b)
	default:
		return ProfileConfig{}, sourceErr("unknown_profile")
	}
}

func unconfiguredProfilePreset(agent string) ProfileConfig {
	switch agent {
	case AgentMcode:
		return ProfileConfig{
			Ref:      AgentMcode,
			Agent:    AgentMcode,
			Label:    AgentMcode,
			Model:    hostModelUnreadable,
			ModelRef: hostModelUnreadable,
		}
	case AgentCodex:
		return ProfileConfig{
			Ref:      AgentCodex,
			Agent:    AgentCodex,
			Label:    "Codex",
			Model:    hostModelUnreadable,
			ModelRef: hostModelUnreadable,
		}
	case AgentPi:
		return ProfileConfig{
			Ref:      AgentPi,
			Agent:    AgentPi,
			Label:    "Pi",
			Model:    hostModelUnreadable,
			ModelRef: hostModelUnreadable,
		}
	default:
		return ProfileConfig{}
	}
}

func canonicalPresetAgent(name string) (string, bool) {
	switch strings.TrimSpace(name) {
	case AgentMcode:
		return AgentMcode, true
	case AgentCodex:
		return AgentCodex, true
	case AgentPi:
		return AgentPi, true
	default:
		return "", false
	}
}

func unconfiguredProfileReason(home, agent string) string {
	if _, err := resolveHostAgentProfile(home, agent); err != nil {
		switch kind := sourceKind(err); kind {
		case "default_model_unsupported", "model_variant_unsupported", "provider_disabled",
			"provider_not_configured", "provider_env_auth_unsupported", "credential_source_malformed",
			"api_key_not_configured", "api_key_env_unresolved", "credential_value_not_injectable",
			"execution_preference_unreadable", "execution_preference_malformed":
			return fmt.Sprintf("宿主未配置可用的 %s 模型（%s），该档位不可用。请先调整宿主配置，再重新运行 teda init 确认。", agent, kind)
		}
	}
	return fmt.Sprintf("宿主未配置 %s 的模型，该档位不可用。请先在宿主完成配置，再重新运行 teda init 确认。", agent)
}

func resolveMcodeHostProfile(b *Broker) (ProfileConfig, error) {
	doc, err := readMcodeHostDoc(b)
	if err != nil {
		return ProfileConfig{}, err
	}
	var parsed parsedMcodeDefaultModel
	pref, err := readMcodeExecutionPreference()
	if err != nil {
		return ProfileConfig{}, err
	}
	if pref != nil {
		parsed = parsedMcodeDefaultModel{
			provider: pref.provider,
			model:    pref.model,
		}
	} else {
		rawDefault, _ := doc["defaultModel"].(string)
		rawDefault = strings.TrimSpace(rawDefault)
		if rawDefault == "" {
			return ProfileConfig{}, sourceErr("model_not_configured")
		}
		parsed, err = parseMcodeDefaultModel(rawDefault)
		if err != nil {
			return ProfileConfig{}, err
		}
	}
	// 只按明确指定的供应商与模型精确查找单个 custom_provider 与模型，不枚举、不猜测也不替换其它配置。
	prof, _, err := resolveMcodeCustomProviderProfile(b, doc, parsed)
	return prof, err
}

func readMcodeHostDoc(b *Broker) (map[string]any, error) {
	data, err := b.readHost(".minimax/config.yaml", 8<<20)
	if err != nil {
		return nil, err
	}
	var doc map[string]any
	if yaml.Unmarshal(data, &doc) != nil {
		return nil, sourceErr("credential_source_malformed")
	}
	return doc, nil
}

func resolveMcodeCustomProviderProfile(b *Broker, doc map[string]any, parsed parsedMcodeDefaultModel) (ProfileConfig, string, error) {
	if !refPattern.MatchString(parsed.provider) {
		return ProfileConfig{}, "", sourceErr("provider_not_configured")
	}
	if parsed.model == "" || strings.TrimSpace(parsed.model) != parsed.model || hasControlChars(parsed.model) {
		return ProfileConfig{}, "", sourceErr("model_not_configured")
	}
	providers, _ := doc["custom_provider"].(map[string]any)
	pv, _ := providers[parsed.provider].(map[string]any)
	if pv == nil {
		return ProfileConfig{}, "", sourceErr("provider_not_configured")
	}
	if enabled, ok := pv["enabled"].(bool); ok && !enabled {
		return ProfileConfig{}, "", sourceErr("provider_disabled")
	}
	options, _ := pv["options"].(map[string]any)
	baseURL, _ := options["baseURL"].(string)
	if strings.TrimSpace(baseURL) == "" {
		return ProfileConfig{}, "", sourceErr("model_not_configured")
	}
	models, _ := pv["models"].(map[string]any)
	meta := models[parsed.model]
	if meta == nil || !mcodeModelAllowedByWhitelist(pv, parsed.model) {
		return ProfileConfig{}, "", sourceErr("model_not_configured")
	}
	if _, ok := meta.(map[string]any); !ok {
		return ProfileConfig{}, "", sourceErr("credential_source_malformed")
	}
	variant, err := resolveMcodeVariant(meta, parsed)
	if err != nil {
		return ProfileConfig{}, "", err
	}
	stamp, destination, err := b.describe(AgentMcode, parsed.provider, parsed.model)
	if err != nil {
		return ProfileConfig{}, "", err
	}
	return ProfileConfig{
		Ref:             AgentMcode,
		Agent:           AgentMcode,
		Label:           "mcode · " + parsed.model,
		Model:           parsed.model,
		ModelRef:        formatMcodeACPModelRef(parsed.provider, parsed.model, variant),
		Provider:        parsed.provider,
		CredentialStamp: stamp,
	}, destination, nil
}

func resolveCodexHostProfile(b *Broker) (ProfileConfig, error) {
	data, err := b.readHost(".codex/config.toml", 2<<20)
	if err != nil {
		return ProfileConfig{}, err
	}
	var doc map[string]any
	if toml.Unmarshal(data, &doc) != nil {
		return ProfileConfig{}, sourceErr("credential_source_malformed")
	}
	model, _ := doc["model"].(string)
	model = strings.TrimSpace(model)
	if model == "" || hasControlChars(model) {
		return ProfileConfig{}, sourceErr("model_not_configured")
	}
	stamp, _, err := b.describe(AgentCodex, "", model)
	if err != nil {
		return ProfileConfig{}, err
	}
	return ProfileConfig{
		Ref:             AgentCodex,
		Agent:           AgentCodex,
		Label:           "Codex · " + model,
		Model:           model,
		ModelRef:        model,
		CredentialStamp: stamp,
	}, nil
}

func resolvePiHostProfile(b *Broker) (ProfileConfig, error) {
	data, err := b.readHost(".pi/agent/settings.json", 4<<20)
	if err != nil {
		return ProfileConfig{}, err
	}
	var settings struct {
		DefaultProvider string `json:"defaultProvider"`
		DefaultModel    string `json:"defaultModel"`
		Model           string `json:"model"`
	}
	if json.Unmarshal(data, &settings) != nil {
		return ProfileConfig{}, sourceErr("credential_source_malformed")
	}
	// 确认宿主存在非空 .pi/agent/auth.json（不输出任何密钥内容）
	authData, err := b.readHost(".pi/agent/auth.json", 4<<20)
	if err != nil {
		return ProfileConfig{}, sourceErr("api_key_not_configured")
	}
	var authCheck map[string]any
	if json.Unmarshal(authData, &authCheck) != nil || len(authCheck) == 0 {
		return ProfileConfig{}, sourceErr("api_key_not_configured")
	}
	model := strings.TrimSpace(settings.DefaultModel)
	if model == "" {
		model = strings.TrimSpace(settings.Model)
	}
	if model == "" {
		model = strings.TrimSpace(os.Getenv("PI_MODEL"))
	}
	if model == "" {
		model = "pi-default"
	}
	if hasControlChars(model) {
		return ProfileConfig{}, sourceErr("model_not_configured")
	}
	provider := strings.TrimSpace(settings.DefaultProvider)
	if provider == "" {
		provider = strings.TrimSpace(os.Getenv("PI_PROVIDER"))
	}
	stamp, _, err := b.describe(AgentPi, provider, model)
	if err != nil {
		return ProfileConfig{}, err
	}
	return ProfileConfig{
		Ref:             AgentPi,
		Agent:           AgentPi,
		Label:           "Pi · " + model,
		Model:           model,
		ModelRef:        model,
		Provider:        provider,
		CredentialStamp: stamp,
	}, nil
}

type mcodeVariantMode int

const (
	mcodeVariantAuto mcodeVariantMode = iota
	mcodeVariantUnset
	mcodeVariantExplicit
)

type mcodeACPVariant struct {
	hasVariant bool
	variant    string
}

type parsedMcodeDefaultModel struct {
	provider    string
	model       string
	variantMode mcodeVariantMode
	variant     string
}

// parseMcodeDefaultModel 仅接受受支持的 custom_provider 模型标识：
//   - custom_provider:<provider>/<model>
//   - ACP 编码格式 m:<encodeURIComponent("custom_provider:"+provider)>:<encodeURIComponent(model)>:u
//   - ACP 编码格式 m:<encodeURIComponent("custom_provider:"+provider)>:<encodeURIComponent(model)>:v:<encodeURIComponent(variant)>
func parseMcodeDefaultModel(raw string) (parsedMcodeDefaultModel, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return parsedMcodeDefaultModel{}, sourceErr("model_not_configured")
	}
	if strings.HasPrefix(raw, "custom_provider:") {
		rest := strings.TrimPrefix(raw, "custom_provider:")
		provider, model, ok := strings.Cut(rest, "/")
		if !ok || !refPattern.MatchString(provider) || model == "" || strings.TrimSpace(model) != model || hasControlChars(model) {
			return parsedMcodeDefaultModel{}, sourceErr("default_model_unsupported")
		}
		return parsedMcodeDefaultModel{provider: provider, model: model, variantMode: mcodeVariantAuto}, nil
	}
	if strings.HasPrefix(raw, "m:") {
		parts := strings.Split(strings.TrimPrefix(raw, "m:"), ":")
		var (
			encProvider string
			encModel    string
			encVariant  string
			mode        mcodeVariantMode
		)
		switch {
		case len(parts) == 3 && parts[2] == "u":
			encProvider, encModel = parts[0], parts[1]
			mode = mcodeVariantUnset
		case len(parts) == 4 && parts[0] == "custom_provider" && parts[3] == "u":
			if parts[1] == "" {
				return parsedMcodeDefaultModel{}, sourceErr("default_model_unsupported")
			}
			encProvider = "custom_provider:" + parts[1]
			encModel = parts[2]
			mode = mcodeVariantUnset
		case len(parts) == 4 && parts[2] == "v":
			encProvider, encModel, encVariant = parts[0], parts[1], parts[3]
			mode = mcodeVariantExplicit
		case len(parts) == 5 && parts[0] == "custom_provider" && parts[3] == "v":
			if parts[1] == "" {
				return parsedMcodeDefaultModel{}, sourceErr("default_model_unsupported")
			}
			encProvider = "custom_provider:" + parts[1]
			encModel, encVariant = parts[2], parts[4]
			mode = mcodeVariantExplicit
		default:
			return parsedMcodeDefaultModel{}, sourceErr("default_model_unsupported")
		}
		if encProvider == "" || encModel == "" {
			return parsedMcodeDefaultModel{}, sourceErr("default_model_unsupported")
		}
		providerID, err1 := url.PathUnescape(encProvider)
		model, err2 := url.PathUnescape(encModel)
		var (
			variant string
			err3    error
		)
		if mode == mcodeVariantExplicit {
			variant, err3 = url.PathUnescape(encVariant)
		}
		if err1 != nil || err2 != nil || err3 != nil {
			return parsedMcodeDefaultModel{}, sourceErr("default_model_unsupported")
		}
		if !strings.HasPrefix(providerID, "custom_provider:") {
			return parsedMcodeDefaultModel{}, sourceErr("default_model_unsupported")
		}
		provider := strings.TrimPrefix(providerID, "custom_provider:")
		if !refPattern.MatchString(provider) || model == "" || strings.TrimSpace(model) != model || hasControlChars(model) || hasControlChars(variant) {
			return parsedMcodeDefaultModel{}, sourceErr("default_model_unsupported")
		}
		return parsedMcodeDefaultModel{
			provider:    provider,
			model:       model,
			variantMode: mode,
			variant:     variant,
		}, nil
	}
	return parsedMcodeDefaultModel{}, sourceErr("default_model_unsupported")
}

type mcodeReasoningState int

const (
	mcodeReasoningAbsent mcodeReasoningState = iota
	mcodeReasoningFalse
	mcodeReasoningTrue
)

func mcodeModelReasoningState(meta map[string]any) (mcodeReasoningState, error) {
	if meta == nil {
		return mcodeReasoningAbsent, nil
	}
	raw, ok := meta["reasoning"]
	if !ok || raw == nil {
		return mcodeReasoningAbsent, nil
	}
	v, ok := raw.(bool)
	if !ok {
		return mcodeReasoningAbsent, sourceErr("credential_source_malformed")
	}
	if v {
		return mcodeReasoningTrue, nil
	}
	return mcodeReasoningFalse, nil
}

func mcodeEnabledVariants(meta map[string]any) (map[string]bool, error) {
	if meta == nil {
		return nil, nil
	}
	rawVariants, ok := meta["variants"]
	if !ok || rawVariants == nil {
		return nil, nil
	}
	variants, ok := rawVariants.(map[string]any)
	if !ok {
		return nil, sourceErr("credential_source_malformed")
	}
	var out map[string]bool
	for name, raw := range variants {
		if raw == nil {
			continue
		}
		enabled := false
		switch v := raw.(type) {
		case bool:
			enabled = v
		case map[string]any:
			if disabled, ok := v["disabled"].(bool); ok && disabled {
				enabled = false
			} else if en, ok := v["enabled"].(bool); ok && !en {
				enabled = false
			} else {
				enabled = true
			}
		}
		if !enabled {
			continue
		}
		if out == nil {
			out = map[string]bool{}
		}
		if name == "none-thinking" {
			out[""] = true
		} else {
			out[name] = true
		}
	}
	return out, nil
}

func mcodeExplicitThinkingConfig(meta map[string]any) (mode string, defaultValue string, ok bool) {
	if meta == nil {
		return "", "", false
	}
	tc, ok := meta["thinking_config"].(map[string]any)
	if !ok || tc == nil {
		return "", "", false
	}
	mode, _ = tc["mode"].(string)
	switch mode {
	case "forced_on", "forced_off":
		return mode, "", true
	case "switchable":
		dv, _ := tc["default_value"].(string)
		if dv == "" {
			dv, _ = tc["defaultValue"].(string)
		}
		if dv != "true" && dv != "false" {
			dv = ""
		}
		return mode, dv, true
	default:
		return "", "", false
	}
}

func mcodeHasEffortOptions(meta map[string]any) bool {
	if meta == nil {
		return false
	}
	thinking, _ := meta["thinking"].(map[string]any)
	if thinking == nil {
		return false
	}
	switch list := thinking["effortOptions"].(type) {
	case []any:
		for _, item := range list {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				return true
			}
		}
	case []string:
		for _, s := range list {
			if strings.TrimSpace(s) != "" {
				return true
			}
		}
	}
	return false
}

func mcodeModelDefaultVariant(meta map[string]any) (string, bool) {
	if meta == nil {
		return "", false
	}
	raw, ok := meta["defaultVariant"]
	if !ok {
		return "", false
	}
	s, ok := raw.(string)
	if !ok {
		return "", false
	}
	switch s {
	case "thinking":
		return "thinking", true
	case "", "none-thinking":
		return "", true
	default:
		return "", false
	}
}

// resolveMcodeVariant 按真实 mcode ACP 语义解析 custom_provider 模型的最终 variant：
//   - reasoning 缺失：mcode 隐式开启可切换思考且默认关闭，对应 :v:
//   - reasoning 显式 false：mcode 不生成思考变体，对应 :u
//   - reasoning 显式 true：默认开启思考，对应 :v:thinking
//   - 显式 :u / :v:<variant> 来源必须与模型声明一致，矛盾一律返回 model_variant_unsupported。
func resolveMcodeVariant(meta any, parsed parsedMcodeDefaultModel) (mcodeACPVariant, error) {
	metaMap, ok := meta.(map[string]any)
	if meta != nil && !ok {
		return mcodeACPVariant{}, sourceErr("credential_source_malformed")
	}
	reasoningState, err := mcodeModelReasoningState(metaMap)
	if err != nil {
		return mcodeACPVariant{}, err
	}
	enabledVariants, err := mcodeEnabledVariants(metaMap)
	if err != nil {
		return mcodeACPVariant{}, err
	}
	tcMode, tcDefault, hasExplicitTC := mcodeExplicitThinkingConfig(metaMap)
	hasEffortOptions := mcodeHasEffortOptions(metaMap)

	effectiveMode := ""
	effectiveDefault := ""
	switch {
	case hasExplicitTC:
		effectiveMode = tcMode
		effectiveDefault = tcDefault
	case hasEffortOptions:
		effectiveMode = "forced_on"
	case reasoningState == mcodeReasoningTrue:
		effectiveMode = "switchable"
		effectiveDefault = "true"
	case reasoningState == mcodeReasoningAbsent:
		effectiveMode = "switchable"
		effectiveDefault = "false"
	case reasoningState == mcodeReasoningFalse:
		effectiveMode = ""
	}

	var defaultVariant mcodeACPVariant
	switch effectiveMode {
	case "forced_on":
		defaultVariant = mcodeACPVariant{hasVariant: true, variant: "thinking"}
	case "forced_off":
		defaultVariant = mcodeACPVariant{hasVariant: true, variant: ""}
	case "switchable":
		if dv, hasDV := mcodeModelDefaultVariant(metaMap); hasDV {
			defaultVariant = mcodeACPVariant{hasVariant: true, variant: dv}
		} else if effectiveDefault == "true" {
			defaultVariant = mcodeACPVariant{hasVariant: true, variant: "thinking"}
		} else {
			defaultVariant = mcodeACPVariant{hasVariant: true, variant: ""}
		}
	default:
		defaultVariant = mcodeACPVariant{hasVariant: false}
	}

	switch parsed.variantMode {
	case mcodeVariantAuto:
		if len(enabledVariants) > 0 {
			if !defaultVariant.hasVariant || !enabledVariants[defaultVariant.variant] {
				return mcodeACPVariant{}, sourceErr("model_variant_unsupported")
			}
			return defaultVariant, nil
		}
		return defaultVariant, nil

	case mcodeVariantUnset:
		if len(enabledVariants) > 0 || defaultVariant.hasVariant {
			return mcodeACPVariant{}, sourceErr("model_variant_unsupported")
		}
		return mcodeACPVariant{hasVariant: false}, nil

	case mcodeVariantExplicit:
		if len(enabledVariants) > 0 {
			if enabledVariants[parsed.variant] {
				return mcodeACPVariant{hasVariant: true, variant: parsed.variant}, nil
			}
			return mcodeACPVariant{}, sourceErr("model_variant_unsupported")
		}
		switch parsed.variant {
		case "":
			if effectiveMode == "switchable" || effectiveMode == "forced_off" {
				return mcodeACPVariant{hasVariant: true, variant: ""}, nil
			}
			return mcodeACPVariant{}, sourceErr("model_variant_unsupported")
		case "thinking":
			if hasExplicitTC && (effectiveMode == "forced_on" || effectiveMode == "switchable") {
				return mcodeACPVariant{hasVariant: true, variant: "thinking"}, nil
			}
			if hasEffortOptions || reasoningState == mcodeReasoningTrue ||
				(defaultVariant.hasVariant && defaultVariant.variant == "thinking") {
				return mcodeACPVariant{hasVariant: true, variant: "thinking"}, nil
			}
			return mcodeACPVariant{}, sourceErr("model_variant_unsupported")
		default:
			return mcodeACPVariant{}, sourceErr("model_variant_unsupported")
		}
	default:
		return mcodeACPVariant{}, sourceErr("model_variant_unsupported")
	}
}

// mcodeResolveRecipeVariant 校验已登记的 mcode ACP model_ref 与当前宿主模型元信息是否兼容；
// 若已登记的是与自动默认不同的显式 variant（如 reasoning: true 显式选 :v: 或自定义 :v:high），
// 返回 needDefaultModelVariant=true 及需写入容器配置的 defaultModelVariant，使真实 mcode 通告并接受该标识。
func mcodeResolveRecipeVariant(provider, model, modelRef string, meta any) (needDefaultModelVariant bool, defaultModelVariant string, err error) {
	if !strings.HasPrefix(modelRef, "m:") {
		return false, "", nil
	}
	parsed, err := parseMcodeDefaultModel(modelRef)
	if err != nil {
		return false, "", err
	}
	if parsed.provider != provider || parsed.model != model {
		return false, "", sourceErr("default_model_unsupported")
	}
	resolved, err := resolveMcodeVariant(meta, parsed)
	if err != nil {
		return false, "", err
	}
	if !resolved.hasVariant {
		return false, "", nil
	}
	autoVariant, autoErr := resolveMcodeVariant(meta, parsedMcodeDefaultModel{
		provider:    provider,
		model:       model,
		variantMode: mcodeVariantAuto,
	})
	if autoErr != nil || !autoVariant.hasVariant || autoVariant.variant != resolved.variant {
		return true, resolved.variant, nil
	}
	return false, "", nil
}

func mcodeModelAllowedByWhitelist(pv map[string]any, model string) bool {
	raw, ok := pv["whitelist"]
	if !ok || raw == nil {
		return true
	}
	switch list := raw.(type) {
	case []any:
		if len(list) == 0 {
			return true
		}
		for _, item := range list {
			if s, ok := item.(string); ok && s == model {
				return true
			}
		}
		return false
	case []string:
		if len(list) == 0 {
			return true
		}
		for _, s := range list {
			if s == model {
				return true
			}
		}
		return false
	default:
		return false
	}
}

func formatMcodeACPModelRef(provider, model string, variant mcodeACPVariant) string {
	base := "m:" + encodeURIComponent("custom_provider:"+provider) + ":" + encodeURIComponent(model)
	if !variant.hasVariant {
		return base + ":u"
	}
	return base + ":v:" + encodeURIComponent(variant.variant)
}

func encodeURIComponent(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	const upperHex = "0123456789ABCDEF"
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '!' || c == '~' || c == '*' || c == '\'' || c == '(' || c == ')' {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(upperHex[c>>4])
		b.WriteByte(upperHex[c&0x0f])
	}
	return b.String()
}

func hasControlChars(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}
