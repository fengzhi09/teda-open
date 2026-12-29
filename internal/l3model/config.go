// Package l3model 提供 L3 独立通用推理模型与固定顾问模型的统一受信配置及 OpenAI 兼容流式调用客户端。
// 配置优先读取显式注入、本机 XDG 配置与受信 TEDA_L3_* 环境变量；绝不读取诊断模型环境变量，
// 绝不静默外发，也不在日志、错误或展示信息中泄露 API 密钥。
package l3model

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Mode 表示 L3 对话配置模式。
const (
	// ModeDefault 沿用既有只读顾问 Agent（mcode / codex-acp）。
	ModeDefault = "default"
	// ModeIndependent 使用独立通用推理模型（OpenAI chat/completions 兼容）。
	ModeIndependent = "independent"
	// ModeFixedAdviser 固定一个现成顾问 Agent 与精确模型身份。
	ModeFixedAdviser = "fixed_adviser"
)

// 受信环境变量名；与诊断模型 TEDA_MODEL_* 严格隔离，绝不混用。
const (
	EnvConfigPath   = "TEDA_L3_CONFIG"
	EnvMode         = "TEDA_L3_MODE"
	EnvModelBaseURL = "TEDA_L3_MODEL_BASE_URL"
	EnvModelName    = "TEDA_L3_MODEL_NAME"
	EnvModelAPIKey  = "TEDA_L3_MODEL_API_KEY"
	EnvModelKeyEnv  = "TEDA_L3_MODEL_API_KEY_ENV"
	EnvModelLabel   = "TEDA_L3_MODEL_LABEL"
	EnvAdviserAgent = "TEDA_L3_ADVISER_AGENT"
	EnvAdviserModel = "TEDA_L3_ADVISER_MODEL"
)

// DefaultConfigRelPath 是 XDG 配置目录下的默认 L3 配置文件相对路径。
const DefaultConfigRelPath = "teda/l3_model.json"

// 传输层合理保护默认值（不是产品次数或业务时限门槛）。
const (
	DefaultDialTimeout     = 15 * time.Second
	DefaultResponseTimeout = 0 // 0 表示不额外截断流式长响应，仅受调用方 ctx 控制
	MaxResponseLineBytes   = 1 << 20
)

// Config 是 L3 模型/固定顾问的统一配置。
type Config struct {
	Mode    string        `json:"mode,omitempty"`
	Model   ModelConfig   `json:"model,omitempty"`
	Adviser AdviserConfig `json:"adviser,omitempty"`
	// Source 记录配置来源（"explicit" | "xdg" | "env" | "default"），仅用于状态展示，不含路径或凭据。
	Source string `json:"-"`
}

// ModelConfig 描述独立通用推理模型（OpenAI chat/completions 兼容）。
type ModelConfig struct {
	BaseURL string `json:"base_url,omitempty"`
	Model   string `json:"model,omitempty"`
	// APIKeyEnv 优先于明文 APIKey：从指定环境变量读取令牌，避免配置文件落盘明文密钥。
	APIKeyEnv string `json:"api_key_env,omitempty"`
	// APIKey 仅在内存或 0600 本机配置文件中使用，绝不输出到日志、UI、命令行或子进程。
	APIKey string `json:"api_key,omitempty"`
	Label  string `json:"label,omitempty"`
	// TimeoutSeconds 可选单轮传输超时（秒）；<=0 表示不设额外业务硬时限，由取消上下文控制。
	TimeoutSeconds int `json:"timeout_seconds,omitempty"`
	// PresalesOpeningReasoningBudgetTokens opts this local model into the provider's
	// reasoning_budget_tokens extension for confirmed, streaming presales starts.
	PresalesOpeningReasoningBudgetTokens int `json:"presales_opening_reasoning_budget_tokens,omitempty"`
}

// AdviserConfig 描述固定顾问 Agent 与精确模型身份。
type AdviserConfig struct {
	AgentRef string `json:"agent_ref,omitempty"`
	Model    string `json:"model,omitempty"`
}

// LoadOptions 控制统一配置加载来源；测试可注入临时 XDG 路径与环境变量读取函数。
type LoadOptions struct {
	// Explicit 为宿主显式注入的最高优先级配置；非 nil 时优先于 XDG 与环境变量。
	Explicit *Config
	// ConfigPath 为显式指定的配置文件路径；为空时按 TEDA_L3_CONFIG -> XDG_CONFIG_HOME/teda/l3_model.json 解析。
	ConfigPath string
	// Getenv 可注入环境变量读取函数；为 nil 时使用 os.Getenv。
	Getenv func(string) string
}

// Load 按优先级加载 L3 配置：显式注入 > 本机 XDG 配置文件 > 受信 TEDA_L3_* 环境变量 > 默认只读顾问。
// 绝不读取 TEDA_MODEL_* 诊断模型环境变量；若显式配置了模式但参数不合法，返回脱敏错误。
func Load(opts LoadOptions) (Config, error) {
	getenv := opts.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	if opts.Explicit != nil {
		cfg := *opts.Explicit
		cfg.Source = "explicit"
		return finalizeConfig(cfg, getenv)
	}
	path := strings.TrimSpace(opts.ConfigPath)
	if path == "" {
		path = strings.TrimSpace(getenv(EnvConfigPath))
	}
	if path == "" {
		path = defaultXDGConfigPath(getenv)
	}
	if path != "" {
		if raw, err := os.ReadFile(path); err == nil {
			var cfg Config
			if err := json.Unmarshal(raw, &cfg); err != nil {
				return Config{}, errors.New("l3model: L3 配置文件 JSON 格式无效")
			}
			cfg.Source = "xdg"
			return finalizeConfig(cfg, getenv)
		} else if !errors.Is(err, os.ErrNotExist) {
			return Config{}, errors.New("l3model: 无法读取 L3 配置文件")
		}
	}
	if envCfg, ok := loadFromEnv(getenv); ok {
		envCfg.Source = "env"
		return finalizeConfig(envCfg, getenv)
	}
	return Config{Mode: ModeDefault, Source: "default"}, nil
}

func defaultXDGConfigPath(getenv func(string) string) string {
	if xdg := strings.TrimSpace(getenv("XDG_CONFIG_HOME")); xdg != "" {
		return filepath.Join(xdg, DefaultConfigRelPath)
	}
	if dir, err := os.UserConfigDir(); err == nil && strings.TrimSpace(dir) != "" {
		return filepath.Join(dir, DefaultConfigRelPath)
	}
	return ""
}

func loadFromEnv(getenv func(string) string) (Config, bool) {
	mode := strings.TrimSpace(getenv(EnvMode))
	baseURL := strings.TrimSpace(getenv(EnvModelBaseURL))
	modelName := strings.TrimSpace(getenv(EnvModelName))
	apiKey := strings.TrimSpace(getenv(EnvModelAPIKey))
	apiKeyEnv := strings.TrimSpace(getenv(EnvModelKeyEnv))
	label := strings.TrimSpace(getenv(EnvModelLabel))
	advAgent := strings.TrimSpace(getenv(EnvAdviserAgent))
	advModel := strings.TrimSpace(getenv(EnvAdviserModel))

	if mode == "" && baseURL == "" && modelName == "" && advAgent == "" && advModel == "" {
		return Config{}, false
	}
	cfg := Config{
		Mode: mode,
		Model: ModelConfig{
			BaseURL:   baseURL,
			Model:     modelName,
			APIKey:    apiKey,
			APIKeyEnv: apiKeyEnv,
			Label:     label,
		},
		Adviser: AdviserConfig{
			AgentRef: advAgent,
			Model:    advModel,
		},
	}
	return cfg, true
}

func finalizeConfig(cfg Config, getenv func(string) string) (Config, error) {
	cfg.Mode = strings.TrimSpace(cfg.Mode)
	cfg.Model.BaseURL = strings.TrimSpace(cfg.Model.BaseURL)
	cfg.Model.Model = strings.TrimSpace(cfg.Model.Model)
	cfg.Model.APIKeyEnv = strings.TrimSpace(cfg.Model.APIKeyEnv)
	cfg.Model.APIKey = strings.TrimSpace(cfg.Model.APIKey)
	cfg.Model.Label = strings.TrimSpace(cfg.Model.Label)
	cfg.Adviser.AgentRef = strings.TrimSpace(cfg.Adviser.AgentRef)
	cfg.Adviser.Model = strings.TrimSpace(cfg.Adviser.Model)

	if cfg.Mode == "" {
		switch {
		case cfg.Model.BaseURL != "" || cfg.Model.Model != "":
			cfg.Mode = ModeIndependent
		case cfg.Adviser.AgentRef != "" || cfg.Adviser.Model != "":
			cfg.Mode = ModeFixedAdviser
		default:
			cfg.Mode = ModeDefault
		}
	}

	switch cfg.Mode {
	case ModeDefault:
		return cfg, nil
	case ModeIndependent:
		if cfg.Model.BaseURL == "" || cfg.Model.Model == "" {
			return Config{}, errors.New("l3model: 独立推理模型需要配置 base_url 与 model")
		}
		if _, err := ChatCompletionsEndpoint(cfg.Model.BaseURL); err != nil {
			return Config{}, err
		}
		if cfg.Model.APIKey == "" && cfg.Model.APIKeyEnv != "" {
			cfg.Model.APIKey = strings.TrimSpace(getenv(cfg.Model.APIKeyEnv))
		}
		if cfg.Model.Label == "" {
			cfg.Model.Label = fmt.Sprintf("独立推理模型（%s）", cfg.Model.Model)
		}
		return cfg, nil
	case ModeFixedAdviser:
		if cfg.Adviser.AgentRef == "" || cfg.Adviser.Model == "" {
			return Config{}, errors.New("l3model: 固定顾问模式需要同时指定 agent_ref 与 model")
		}
		return cfg, nil
	default:
		return Config{}, fmt.Errorf("l3model: 不支持的 L3 模式：%s", cfg.Mode)
	}
}

// ChatCompletionsEndpoint 校验并返回 OpenAI 兼容 /chat/completions 地址。
// 只允许 https 或本机回环 http（localhost / 127.0.0.1 / ::1），拒绝内嵌凭据。
func ChatCompletionsEndpoint(base string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(base))
	if err != nil || u.Host == "" {
		return "", errors.New("l3model: 模型地址无效")
	}
	if u.User != nil {
		return "", errors.New("l3model: 模型地址不允许内嵌凭据")
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
	case "http":
		host := strings.ToLower(u.Hostname())
		if host != "localhost" && host != "127.0.0.1" && host != "::1" {
			return "", errors.New("l3model: 模型地址只允许 https 或本机回环 http")
		}
	default:
		return "", errors.New("l3model: 模型地址只允许 https 或本机回环 http")
	}
	path := strings.TrimRight(u.Path, "/")
	if !strings.HasSuffix(path, "/chat/completions") {
		path += "/chat/completions"
	}
	u.Path = path
	u.RawQuery = ""
	u.Fragment = ""
	return u.String(), nil
}

// IsSecretEnvKey 判断环境变量名是否属于 L3 私有配置，供子进程环境过滤使用。
func IsSecretEnvKey(name string) bool {
	upper := strings.ToUpper(strings.TrimSpace(name))
	return strings.HasPrefix(upper, "TEDA_L3_")
}
