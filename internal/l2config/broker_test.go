package l2config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"teda/internal/runmodel"
)

// brokerFor 用与 init 相同的档位身份装配解析器；凭据全部来自合成 HOME。
func brokerFor(t *testing.T) *Broker {
	t.Helper()
	b := NewBroker()
	if _, err := b.Profiles(&Config{Isolation: IsolationDocker, Profiles: []ProfileConfig{
		{Ref: "mcode-glm54", Agent: AgentMcode, Model: "glm-5.4", ModelRef: "m", Provider: "zai-max"},
		{Ref: "codex", Agent: AgentCodex, Model: "gpt-test", ModelRef: "gpt-test"},
		{Ref: "pi", Agent: AgentPi, Model: "gemini-4-neon", ModelRef: "gemini-4-neon", Provider: "google-ai-ultra"},
	}}); err != nil {
		t.Fatal(err)
	}
	return b
}

// syntheticHome 只放测试用的假配置与假令牌，不读取宿主真实配置。
func syntheticHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	write := func(rel, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(home, rel)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(home, rel), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(".minimax/config.yaml", "defaultModel: other\nadvisor:\n  enabled: true\ncustom_provider:\n  zai-max:\n    kind: custom\n    enabled: true\n    api: anthropic-messages\n    options:\n      baseURL: https://example.invalid/v1\n      apiKey: sk-test-secret\n      authMode: api-key\n    models:\n      glm-5.4:\n        reasoning: true\n      glm-other: {}\n  other-provider:\n    options:\n      apiKey: sk-other-secret\n")
	write(".codex/config.toml", "model = \"gpt-test\"\nmodel_provider = \"bee\"\n[mcp_servers.x]\ncommand = \"mcp-leak\"\n[model_providers.bee]\nname = \"bee\"\nbase_url = \"https://example.invalid\"\nexperimental_bearer_token = \"toml-secret\"\n[model_providers.other]\nname = \"other\"\nexperimental_bearer_token = \"other-secret\"\n")
	write(".codex/auth.json", "{\n  \"auth_mode\": \"test\",\n  \"tokens\": \"a\"\n}\n")
	write(".pi/agent/settings.json", `{"defaultProvider":"google-ai-ultra","defaultModel":"gemini-4-neon","quietStartup":true}`)
	write(".pi/agent/auth.json", `{"google-ai-ultra":{"apiKey":"pi-test-secret"}}`)
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	return home
}

func bootOf(t *testing.T, vals map[string]string) bootSpec {
	t.Helper()
	var boot bootSpec
	if err := json.Unmarshal([]byte(vals[BootEnv]), &boot); err != nil {
		t.Fatalf("boot 不是合法 JSON：%v", err)
	}
	return boot
}

func TestCodexCopiesOnlySelectedProviderWithRealTomlParser(t *testing.T) {
	syntheticHome(t)
	b := brokerFor(t)
	vals, err := b.Resolve(t.Context(), runmodel.RuntimeProfile{Ref: "codex"})
	if err != nil {
		t.Fatalf("codex 解析失败：%v", err)
	}
	boot := bootOf(t, vals)
	var config strings.Builder
	for _, name := range boot.Files[1].LinesEnv {
		config.WriteString(vals[name] + "\n")
	}
	text := config.String()
	// go-toml 以单引号字面量输出字符串，与双引号语义相同；这里只断言字段与值成对出现。
	for _, want := range []string{"model = ", "gpt-test", "[model_providers.bee]", "experimental_bearer_token = ", "toml-secret"} {
		if !strings.Contains(text, want) {
			t.Fatalf("选中 provider 的必需字段缺失：%s\n%s", want, text)
		}
	}
	for _, leak := range []string{"other-secret", "mcp-leak", "model_providers.other"} {
		if strings.Contains(text, leak) {
			t.Fatalf("复制了未选中的内容 %q", leak)
		}
	}
	if strings.Contains(vals[BootEnv], "toml-secret") || strings.Contains(vals[BootEnv], `"tokens":"a"`) {
		t.Fatal("秘密值进入了非秘密的启动描述")
	}
	if vals[codexAuthEnv] != `{"auth_mode":"test","tokens":"a"}` {
		t.Fatal("auth.json 必须以单行紧凑 JSON 经内存传递")
	}
	if vals["TEDA_L2_CODEX_L00"] == "" || strings.ContainsAny(vals["TEDA_L2_CODEX_L00"], "\r\n") {
		t.Fatal("配置行必须逐行经环境传递")
	}
}

func TestPiProfileSupportedAndClaudePermanentlyRejected(t *testing.T) {
	home := syntheticHome(t)
	if IsSupportedExecutionAgent("claude") || IsSupportedExecutionAgent("claude-opus") {
		t.Fatal("claude / claude-opus 必须被永久拒绝")
	}
	if !IsSupportedExecutionAgent(AgentPi) {
		t.Fatal("pi 必须被接受为原生 L2 执行器")
	}
	if _, err := profilePresets(home, []string{"claude"}); err == nil {
		t.Fatal("--profile claude 必须被拒绝")
	}
	presets, err := profilePresets(home, []string{"pi"})
	if err != nil || len(presets) != 1 || presets[0].Agent != AgentPi || presets[0].Model != "gemini-4-neon" {
		t.Fatalf("pi 预设解析不符合预期: presets=%+v err=%v", presets, err)
	}
	b := brokerFor(t)
	vals, err := b.Resolve(t.Context(), runmodel.RuntimeProfile{Ref: "pi"})
	if err != nil {
		t.Fatalf("pi broker 解析失败: %v", err)
	}
	if strings.Contains(vals[BootEnv], "pi-test-secret") {
		t.Fatal("pi 密钥不得进入非秘密的启动描述")
	}
	if !strings.Contains(vals[piAuthEnv], "pi-test-secret") {
		t.Fatal("pi 密钥必须经专用环境变量传递")
	}
}

// 不能按供用户选择的档位名、相似镜像名或模型名授予可执行挂载。
func TestMcodeShimRegistration(t *testing.T) {
	id := strings.TrimPrefix(DefaultImage, "teda-l2@")
	for _, tc := range []struct {
		agent, image string
		want         bool
	}{
		{AgentMcode, DefaultImage, true}, {AgentMcode, id, true},
		{AgentPi, DefaultImage, false}, {AgentCodex, DefaultImage, false},
		{AgentMcode, "custom@" + id, false}, {AgentMcode, "teda-l2@sha256:" + strings.Repeat("a", 64), false},
		{AgentMcode, "boxlite:mcode", false},
	} {
		if needsMcodeShims(tc.agent, tc.image) != tc.want {
			t.Errorf("wrong mcode shim grant: %s %s", tc.agent, tc.image)
		}
	}
}
