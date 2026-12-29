package execution

import (
	"strings"
	"testing"
)

// 执行器的脱敏契约是精确字符串值加 JSON 敏感叶子。BootEnv 里的 TOML 行本身作为整段值被遮蔽，
// 同批凭据里明确的 secret JSON 叶子也被遮蔽；TOML 内部键值不在契约内，不在此断言。
// 嵌套 provider 的 TOML 叶子是否进入事件，仍需 integration Broker 侧按真实注入路径验证。
func TestRedactorBootEnvTomlLineWithExplicitSecretJSONLeaves(t *testing.T) {
	toml := "[model_providers.teda]\nname = \"teda\"\nenv_key = \"TEDA_L2_PROVIDER_KEY\"\nbase_url = \"https://example.invalid/v1\"\n"
	secretJSON := `{"type":"api_key","api_key":"sk-leaf-value-7741","nested":{"token":"tok-nested-5512","note":"harmless"}}`
	r := newRedactor(map[string]string{"CODEX_BOOT_ENV_TOML": toml, "TEDA_L2_CODEX_SECRETS": secretJSON})
	for _, leaked := range []string{toml, "sk-leaf-value-7741", "tok-nested-5512"} {
		if got := r.redact("agent echoed " + leaked); strings.Contains(got, leaked) {
			t.Fatalf("contract-covered value %q leaked: %q", leaked, got)
		}
	}
	if got := r.redact("agent echoed harmless"); !strings.Contains(got, "harmless") {
		t.Fatalf("non-sensitive leaf must stay readable: %q", got)
	}
}
