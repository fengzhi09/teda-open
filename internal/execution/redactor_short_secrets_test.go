package execution

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// 凭据环境变量名是 JSON 值唯一的名字。名字本身敏感时，值里没有键的数组元素继承敏感性，
// agent 单独回显数组里的短 token 也被遮蔽；非秘密 BootEnv 的普通 JSON 短值保持可读。
func TestRedactorSecretNamedEnvArrayLeavesInheritSensitivity(t *testing.T) {
	r := newRedactor(map[string]string{"TEDA_L2_CODEX_SECRETS": `["short-token","four"]`})
	for _, echo := range []string{"short-token", "four"} {
		if got, want := r.redact("agent echoed "+echo), "agent echoed [redacted]"; got != want {
			t.Errorf("echo %q: got %q, want %q", echo, got, want)
		}
	}
	if got, want := r.redact(`agent echoed ["short-token","four"]`), "agent echoed [redacted]"; got != want {
		t.Errorf("whole value: got %q, want %q", got, want)
	}
}

func TestRedactorSecretArrayLeavesOfEveryLengthFrom4To23(t *testing.T) {
	leaves := make([]string, 0, 20)
	for n := 4; n <= 23; n++ {
		leaves = append(leaves, fmt.Sprintf("t%02d%s", n, strings.Repeat("x", n-3)))
	}
	nested, _ := json.Marshal([]any{leaves, []string{"nested-leaf-77"}, map[string]string{"note": "keep-me", "token": "gamma-99"}})
	r := newRedactor(map[string]string{"TEDA_L2_CODEX_SECRETS": string(nested)})
	for _, leaf := range append(leaves, "nested-leaf-77", "gamma-99") {
		if got, want := r.redact("agent echoed "+leaf), "agent echoed [redacted]"; got != want {
			t.Errorf("leaf %q: got %q, want %q", leaf, got, want)
		}
	}
	if got, want := r.redact("agent echoed keep-me"), "agent echoed keep-me"; got != want {
		t.Errorf("object member under its own non-sensitive key must stay readable: got %q, want %q", got, want)
	}
}

func TestRedactorExplicitlySensitiveSingleCharacterLeafExactOutput(t *testing.T) {
	r := newRedactor(map[string]string{"TEDA_L2_CODEX_SECRETS": `["a"]`})
	if got, want := r.redact("echo a and pad"), "echo [redacted] [redacted]nd p[redacted]d"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestRedactorPlainBootJSONShortValuesStayReadable(t *testing.T) {
	r := newRedactor(map[string]string{
		"TEDA_L2_BOOT":        `{"model":"gpt","label":"dev"}`,
		"CODEX_BOOT_ENV_TOML": `["dev","gpt"]`,
	})
	for _, text := range []string{"model gpt label dev", "modes dev gpt"} {
		if got := r.redact(text); got != text {
			t.Errorf("non-secret short JSON values must stay readable: got %q, want %q", got, text)
		}
	}
}

func TestRedactorSensitiveKeyStillRecursesThroughObjects(t *testing.T) {
	r := newRedactor(map[string]string{"CRED": `{"type":"service_account","project_id":"teda-demo","token":{"access":"ya29.leaf-token-value"}}`})
	if got, want := r.redact("agent echoed ya29.leaf-token-value"), "agent echoed [redacted]"; got != want {
		t.Errorf("nested sensitive leaf: got %q, want %q", got, want)
	}
	if got, want := r.redact("project teda-demo type service_account"), "project teda-demo type service_account"; got != want {
		t.Errorf("non-sensitive members: got %q, want %q", got, want)
	}
}

func TestRedactorDirectValueAndOverlapLongestFirst(t *testing.T) {
	r := newRedactor(map[string]string{"TEDA_L2_CODEX_AUTH": "sk-secret-123456", "OTHER": "sk-secret-123456-extra-long"})
	for text, want := range map[string]string{
		"echo sk-secret-123456":            "echo [redacted]",
		"echo sk-secret-123456-extra-long": "echo [redacted]",
	} {
		if got := r.redact(text); got != want {
			t.Errorf("%q: got %q, want %q", text, got, want)
		}
	}
}
