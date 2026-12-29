package l2config

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"

	"teda/internal/runmodel"
)

const (
	oauthTestAccess   = "fake-oauth-access-TOKEN-A1B2C3D4E5"
	oauthTestRefresh  = "fake-oauth-refresh-TOKEN-F6G7H8I9J0"
	oauthTestCustomK  = "sk-custom-provider-ONLY-KEY-Z9Y8"
	oauthTestOtherKey = "sk-other-provider-KEY-NO-LEAK-Q7W6"
)

func writeOAuthTestFile(t *testing.T, home, rel, body string) {
	t.Helper()
	full := filepath.Join(home, rel)
	if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func oauthTestRecordPayload(access, refresh string, generation int64) string {
	body, _ := json.Marshal(map[string]any{
		"schemaVersion": 1,
		"records": map[string]any{
			"com.minimax.mcode.oauth.prod.cn\x00synthetic-account": map[string]any{
				"schemaVersion": 1,
				"accessToken":   access,
				"refreshToken":  refresh,
				"tokenType":     "Bearer",
				"clientId":      "mcode-public",
				"scopes":        []string{"agent.default"},
				"audience":      "agent-backend",
				"expiresAtMs":   time.Now().Add(2 * time.Hour).UnixMilli(),
				"generation":    generation,
				"loginEpoch":    "test-epoch-1",
			},
		},
	})
	return string(body)
}

func writeOAuthTestState(t *testing.T, home, dirRel, region string, generation int64) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"status":        "authenticated",
		"storeKind":     "file",
		"clientId":      "mcode-public",
		"scopes":        []string{"agent.default"},
		"audience":      "agent-backend",
		"buildEnv":      "prod",
		"region":        region,
		"generation":    generation,
	})
	writeOAuthTestFile(t, home, dirRel+"/auth-state.json", string(body))
}

func oauthTestHostConfigYAML() string {
	return `defaultModel: custom_provider:minimax-cn/MiniMax-M4
provider:
  minimax:
    enabled: true
    options:
      baseURL: https://agent.minimaxi.com/mavis/api/v1/llm/v1
      authMode: managed-login
    models:
      MiniMax-M4:
        name: MiniMax-M4
        reasoning: true
        thinking_config:
          mode: forced_on
      MiniMax-M3.1-Flash:
        name: MiniMax-M3.1-Flash
        reasoning: true
        thinking_config:
          mode: switchable
          default_value: "false"
custom_provider:
  minimax-cn:
    kind: custom
    enabled: true
    api: anthropic-messages
    options:
      baseURL: https://example.invalid/anthropic
      authMode: api-key
      apiKey: ` + oauthTestCustomK + `
    models:
      MiniMax-M4:
        reasoning: true
        thinking_config:
          mode: forced_on
    whitelist: [MiniMax-M4]
  other-cp:
    kind: custom
    enabled: true
    options:
      baseURL: https://other.invalid/v1
      apiKey: ` + oauthTestOtherKey + `
`
}

// newOAuthTestHome 在临时 HOME 中构造假 OAuth 登录态与宿主配置，绝不触碰真实 ~/.minimax。
func newOAuthTestHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	writeOAuthTestFile(t, home, ".minimax/config.yaml", oauthTestHostConfigYAML())
	writeOAuthTestFile(t, home, ".minimax/auth/prod/cn/mcode-public/auth.json", oauthTestRecordPayload(oauthTestAccess, oauthTestRefresh, 7))
	writeOAuthTestState(t, home, ".minimax/auth/prod/cn/mcode-public", "cn", 7)
	return home
}

func oauthProfilesConfig(profiles ...ProfileConfig) *Config {
	return &Config{Version: 1, Isolation: IsolationDocker, Network: NetworkBridge, Profiles: profiles}
}

func assertNoOAuthSecretLeak(t *testing.T, where string, text string, secrets ...string) {
	t.Helper()
	all := append([]string{oauthTestCustomK, oauthTestOtherKey}, secrets...)
	for _, s := range all {
		if s != "" && strings.Contains(text, s) {
			t.Fatalf("%s 泄露了敏感内容（长度 %d）", where, len(s))
		}
	}
}

func assertEnvNamesContain(t *testing.T, names []string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !slices.Contains(names, w) {
			t.Fatalf("凭据环境变量白名单缺少 %s：%v", w, names)
		}
	}
}

func findBootFile(t *testing.T, boot bootSpec, path string) bootFile {
	t.Helper()
	for _, f := range boot.Files {
		if f.Path == path {
			return f
		}
	}
	t.Fatalf("boot.Files 缺少路径 %s", path)
	return bootFile{}
}

type decodedOAuthAuthFile struct {
	SchemaVersion int `json:"schemaVersion"`
	Records       map[string]struct {
		SchemaVersion int      `json:"schemaVersion"`
		AccessToken   string   `json:"accessToken"`
		RefreshToken  string   `json:"refreshToken"`
		TokenType     string   `json:"tokenType"`
		ClientID      string   `json:"clientId"`
		Scopes        []string `json:"scopes"`
		Audience      string   `json:"audience"`
		ExpiresAtMs   int64    `json:"expiresAtMs"`
		Generation    int64    `json:"generation"`
		LoginEpoch    string   `json:"loginEpoch"`
	} `json:"records"`
}

func decodeOAuthAuthFile(t *testing.T, raw string) decodedOAuthAuthFile {
	t.Helper()
	var doc decodedOAuthAuthFile
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatalf("隔离 auth.json 不是合法 JSON：%v", err)
	}
	return doc
}

func expectedContainerRecordKey(buildEnv, region string) string {
	sum := sha256.Sum256([]byte("/tmp/mdata/auth\x00mcode-public"))
	return "com.minimax.mcode.oauth." + buildEnv + "." + region + "\x00" + base64.RawURLEncoding.EncodeToString(sum[:])
}

func TestMinimaxAuthOAuthResolveProbeFormats(t *testing.T) {
	cases := []struct {
		name           string
		model          string
		modelRef       string
		wantDMV        bool
		wantDMVValue   string
		wantDefaultMod string
	}{
		{"bare m ref", "MiniMax-M4", "m:minimax-auth:MiniMax-M4", true, "thinking", "minimax/MiniMax-M4"},
		{"u suffix uses default variant", "MiniMax-M4", "m:minimax-auth:MiniMax-M4:u", true, "thinking", "minimax/MiniMax-M4"},
		{"explicit thinking variant", "MiniMax-M4", "m:minimax-auth:MiniMax-M4:v:thinking", true, "thinking", "minimax/MiniMax-M4"},
		{"slash ref", "MiniMax-M4", "minimax-auth/MiniMax-M4", true, "thinking", "minimax/MiniMax-M4"},
		{"model without host meta uses fallback", "MiniMax-Extra", "minimax-auth/MiniMax-Extra", true, "thinking", "minimax/MiniMax-Extra"},
		{"switchable explicit non-thinking", "MiniMax-M3.1-Flash", "m:minimax-auth:MiniMax-M3.1-Flash:v:", true, "", "minimax/MiniMax-M3.1-Flash"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := newOAuthTestHome(t)
			b := newBrokerWithHome(home)
			prof := ProfileConfig{Ref: "mcode-oauth", Agent: AgentMcode, Label: "mcode oauth", Model: tc.model, ModelRef: tc.modelRef, Provider: minimaxAuthProvider}
			items, err := b.Profiles(oauthProfilesConfig(prof))
			if err != nil {
				t.Fatalf("Profiles 失败：%v", err)
			}
			if len(items) != 1 || !items[0].Available {
				t.Fatalf("OAuth 档位应可用，实际：%+v", items)
			}
			assertEnvNamesContain(t, items[0].Runtime.CredentialEnvNames, BootEnv, mcodeAuthEnv, mcodeAuthStateEnv)
			if items[0].Runtime.Model != "" {
				t.Fatalf("Runtime.Model 应走容器 defaultModel 选择，实际 %q", items[0].Runtime.Model)
			}
			if err := b.Probe("mcode-oauth"); err != nil {
				t.Fatalf("Probe 失败：%v", err)
			}
			vals, err := b.Resolve(t.Context(), runmodel.RuntimeProfile{Ref: "mcode-oauth"})
			if err != nil {
				t.Fatalf("Resolve 失败：%v", err)
			}
			if len(vals) != 3 {
				t.Fatalf("Resolve 应只返回 3 个变量，实际键：%v", keysOf(vals))
			}
			assertEnvNamesContain(t, items[0].Runtime.CredentialEnvNames, keysOf(vals)...)
			assertNoOAuthSecretLeak(t, "BootEnv", vals[BootEnv], oauthTestAccess, oauthTestRefresh)

			boot := bootOf(t, vals)
			if !slices.Equal(boot.Cmd, []string{mcodeCLI, "acp"}) {
				t.Fatalf("boot.Cmd 错误：%v", boot.Cmd)
			}
			assertEnvNamesContain(t, boot.Unset, BootEnv, mcodeAuthEnv, mcodeAuthStateEnv)
			if !containsEnvPair(boot.SetEnv, "MAVIS_REGION", "cn") || !containsEnvPair(boot.SetEnv, "MAVIS_BUILD_ENV", "prod") {
				t.Fatalf("SetEnv 未固定 OAuth region/buildEnv：%v", boot.SetEnv)
			}

			for _, cfgPath := range []string{"/tmp/mdata/config.yaml", "/home/teda/.minimax/config.yaml"} {
				f := findBootFile(t, boot, cfgPath)
				if f.ContentEnv != "" || f.Content == "" {
					t.Fatalf("config.yaml 应直接内嵌非秘密内容：%+v", f)
				}
				assertNoOAuthSecretLeak(t, cfgPath, f.Content, oauthTestAccess, oauthTestRefresh)
				var cfgDoc map[string]any
				if err := yaml.Unmarshal([]byte(f.Content), &cfgDoc); err != nil {
					t.Fatalf("隔离 config.yaml 无法解析：%v", err)
				}
				if cfgDoc["defaultModel"] != tc.wantDefaultMod || cfgDoc["minimaxModelSource"] != "token_plan" {
					t.Fatalf("defaultModel / minimaxModelSource 不符：%v / %v", cfgDoc["defaultModel"], cfgDoc["minimaxModelSource"])
				}
				if cfgDoc["custom_provider"] != nil {
					t.Fatal("OAuth 隔离配置不应包含 custom_provider")
				}
				if rawDMV, has := cfgDoc["defaultModelVariant"]; has != tc.wantDMV || (tc.wantDMV && rawDMV != tc.wantDMVValue) {
					t.Fatalf("defaultModelVariant 不符：has=%v value=%v", has, rawDMV)
				}
				providerNode, _ := cfgDoc["provider"].(map[string]any)
				pm, _ := providerNode["minimax"].(map[string]any)
				if pm == nil {
					t.Fatalf("缺少 provider.minimax：%v", cfgDoc["provider"])
				}
				opts, _ := pm["options"].(map[string]any)
				if opts["authMode"] != "managed-login" || opts["apiKey"] != nil {
					t.Fatalf("minimax options 应为 managed-login 且无 apiKey：%v", opts)
				}
				models, _ := pm["models"].(map[string]any)
				if len(models) != 1 || models[tc.model] == nil {
					t.Fatalf("models 必须只含目标模型 %s：%v", tc.model, models)
				}
			}

			nsDir := "/tmp/mdata/auth/prod/cn/mcode-public"
			af := findBootFile(t, boot, nsDir+"/auth.json")
			if af.ContentEnv != mcodeAuthEnv || af.Content != "" {
				t.Fatalf("auth.json 必须经 ContentEnv 注入：%+v", af)
			}
			authDoc := decodeOAuthAuthFile(t, vals[mcodeAuthEnv])
			if authDoc.SchemaVersion != 1 || len(authDoc.Records) != 1 {
				t.Fatalf("隔离 auth.json 结构错误：%+v", authDoc)
			}
			rec, ok := authDoc.Records[expectedContainerRecordKey("prod", "cn")]
			if !ok {
				t.Fatal("auth.json 记录键未按容器 authHome 重算")
			}
			if rec.AccessToken != oauthTestAccess || rec.RefreshToken != oauthTestRefresh ||
				rec.TokenType != "Bearer" || rec.ClientID != "mcode-public" ||
				rec.Audience != "agent-backend" || !slices.Contains(rec.Scopes, "agent.default") ||
				rec.Generation != 7 || rec.LoginEpoch != "test-epoch-1" || rec.ExpiresAtMs <= 0 {
				t.Fatalf("隔离 auth.json 记录字段不符（不打印令牌）：gen=%d client=%s aud=%s", rec.Generation, rec.ClientID, rec.Audience)
			}

			sf := findBootFile(t, boot, nsDir+"/auth-state.json")
			if sf.ContentEnv != mcodeAuthStateEnv || sf.Content != "" {
				t.Fatalf("auth-state.json 必须经 ContentEnv 注入：%+v", sf)
			}
			assertNoOAuthSecretLeak(t, "auth-state.json", vals[mcodeAuthStateEnv], oauthTestAccess, oauthTestRefresh)
			var stateDoc map[string]any
			if err := json.Unmarshal([]byte(vals[mcodeAuthStateEnv]), &stateDoc); err != nil {
				t.Fatal("auth-state.json 解析失败")
			}
			if stateDoc["status"] != "authenticated" || stateDoc["region"] != "cn" || stateDoc["buildEnv"] != "prod" {
				t.Fatalf("auth-state.json 状态字段不符：status=%v region=%v", stateDoc["status"], stateDoc["region"])
			}

			assertNoOAuthSecretLeak(t, "Profile 输出", fmt.Sprintf("%+v", items), oauthTestAccess, oauthTestRefresh)
		})
	}
}

func containsEnvPair(pairs [][]string, key, value string) bool {
	return slices.ContainsFunc(pairs, func(p []string) bool {
		return len(p) == 2 && p[0] == key && p[1] == value
	})
}

func keysOf(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestMinimaxAuthOAuthCandidateLocationsAndRegion(t *testing.T) {
	cases := []struct {
		name         string
		authRel      string
		region       string
		stateRegion  string
		writeState   bool
		withHostYAML bool
	}{
		{"cn real layout without host config.yaml", ".minimax/auth/prod/cn/mcode-public/auth.json", "cn", "cn", true, false},
		{"en real layout default en endpoint", ".minimax/auth/prod/en/mcode-public/auth.json", "en", "en", true, false},
		{"flat mcode-public dir", ".minimax/auth/prod/mcode-public/auth.json", "cn", "cn", false, true},
		{"region direct dir", ".minimax/auth/prod/cn/auth.json", "cn", "cn", false, true},
		{"flat prod auth.json with state region en", ".minimax/auth/prod/auth.json", "en", "en", true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			if tc.withHostYAML {
				writeOAuthTestFile(t, home, ".minimax/config.yaml", oauthTestHostConfigYAML())
			}
			writeOAuthTestFile(t, home, tc.authRel, oauthTestRecordPayload(oauthTestAccess, oauthTestRefresh, 3))
			if tc.writeState {
				writeOAuthTestState(t, home, filepath.ToSlash(filepath.Dir(filepath.FromSlash(tc.authRel))), tc.stateRegion, 3)
			}
			b := newBrokerWithHome(home)
			items, err := b.Profiles(oauthProfilesConfig(ProfileConfig{
				Ref: "mcode-oauth", Agent: AgentMcode, Model: "MiniMax-M4", ModelRef: "minimax-auth/MiniMax-M4", Provider: minimaxAuthProvider,
			}))
			if err != nil || !items[0].Available {
				t.Fatalf("候选路径档位不可用：err=%v items=%+v", err, items)
			}
			vals, err := b.Resolve(t.Context(), runmodel.RuntimeProfile{Ref: "mcode-oauth"})
			if err != nil {
				t.Fatalf("Resolve 失败：%v", err)
			}
			boot := bootOf(t, vals)
			nsDir := "/tmp/mdata/auth/prod/" + tc.region + "/mcode-public"
			findBootFile(t, boot, nsDir+"/auth.json")
			findBootFile(t, boot, nsDir+"/auth-state.json")
			if !containsEnvPair(boot.SetEnv, "MAVIS_REGION", tc.region) {
				t.Fatalf("MAVIS_REGION 应为 %s：%v", tc.region, boot.SetEnv)
			}
			authDoc := decodeOAuthAuthFile(t, vals[mcodeAuthEnv])
			if _, ok := authDoc.Records[expectedContainerRecordKey("prod", tc.region)]; !ok {
				t.Fatalf("region %s 的记录键不匹配", tc.region)
			}
			if !tc.withHostYAML {
				var cfgDoc map[string]any
				cfgFile := findBootFile(t, boot, "/tmp/mdata/config.yaml")
				if err := yaml.Unmarshal([]byte(cfgFile.Content), &cfgDoc); err != nil {
					t.Fatal(err)
				}
				opts := cfgDoc["provider"].(map[string]any)["minimax"].(map[string]any)["options"].(map[string]any)
				wantBase := mcodeManagedCNBaseURL
				if tc.region == "en" {
					wantBase = mcodeManagedENBaseURL
				}
				if opts["baseURL"] != wantBase {
					t.Fatalf("默认 baseURL 不符：got=%v want=%s", opts["baseURL"], wantBase)
				}
			}
		})
	}
}

func TestMinimaxAuthOAuthMissingSource(t *testing.T) {
	for _, withYAML := range []bool{false, true} {
		home := t.TempDir()
		if withYAML {
			writeOAuthTestFile(t, home, ".minimax/config.yaml", oauthTestHostConfigYAML())
		}
		b := newBrokerWithHome(home)
		prof := ProfileConfig{Ref: "mcode-oauth", Agent: AgentMcode, Model: "MiniMax-M4", ModelRef: "m:minimax-auth:MiniMax-M4", Provider: minimaxAuthProvider}
		items, err := b.Profiles(oauthProfilesConfig(prof))
		if err != nil {
			t.Fatalf("Profiles 返回错误：%v", err)
		}
		if items[0].Available || !strings.Contains(items[0].UnavailableReason, "credential_source_missing") {
			t.Fatalf("缺失 OAuth 文件时档位不可用原因不符：%+v", items[0])
		}
		if err := b.Probe("mcode-oauth"); sourceKind(err) != "credential_source_missing" {
			t.Fatalf("Probe 期望 credential_source_missing，实际 %v", err)
		}
		vals, err := b.Resolve(t.Context(), runmodel.RuntimeProfile{Ref: "mcode-oauth"})
		if sourceKind(err) != "credential_source_missing" || vals != nil {
			t.Fatalf("Resolve 期望 credential_source_missing，实际 vals=%v err=%v", vals, err)
		}
	}

	t.Run("non regular file", func(t *testing.T) {
		home := t.TempDir()
		if err := os.MkdirAll(filepath.Join(home, ".minimax/auth/prod/cn/mcode-public/auth.json"), 0o700); err != nil {
			t.Fatal(err)
		}
		b := newBrokerWithHome(home)
		if err := b.validateMcodeRecipe(recipe{agent: AgentMcode, provider: minimaxAuthProvider, model: "MiniMax-M4", modelRef: "m:minimax-auth:MiniMax-M4"}); sourceKind(err) != "credential_source_unreadable" {
			t.Fatalf("目录形式的 auth.json 应返回 credential_source_unreadable，实际 %v", err)
		}
	})

	t.Run("oversized file", func(t *testing.T) {
		home := t.TempDir()
		big := make([]byte, mcodeOAuthMaxBytes+1)
		for i := range big {
			big[i] = 'x'
		}
		writeOAuthTestFile(t, home, ".minimax/auth/prod/cn/mcode-public/auth.json", string(big))
		b := newBrokerWithHome(home)
		vals, err := b.resolveMcode(recipe{agent: AgentMcode, provider: minimaxAuthProvider, model: "MiniMax-M4", modelRef: "m:minimax-auth:MiniMax-M4"})
		if sourceKind(err) != "credential_source_unreadable" || vals != nil {
			t.Fatalf("超限 auth.json 应被大小上限拦截，实际 err=%v", err)
		}
	})
}

func TestMinimaxAuthOAuthMalformedPayload(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"empty file", ""},
		{"truncated json", "{\"records\":"},
		{"array root", "[]"},
		{"empty object", "{}"},
		{"null records", "{\"records\":null}"},
		{"array records", "{\"records\":[]}"},
		{"empty records map", "{\"records\":{}}"},
		{"empty access token", `{"records":{"k":{"accessToken":"","refreshToken":"rt-secret-marker"}}}`},
		{"whitespace access token", `{"records":{"k":{"accessToken":"   ","refreshToken":"rt-secret-marker"}}}`},
		{"missing access token", `{"records":{"k":{"refreshToken":"rt-secret-marker"}}}`},
		{"missing refresh token", `{"records":{"k":{"accessToken":"at-secret-marker"}}}`},
		{"empty refresh token", `{"records":{"k":{"accessToken":"at-secret-marker","refreshToken":""}}}`},
		{"newline in token", `{"records":{"k":{"accessToken":"at-secret\nmarker","refreshToken":"rt-secret-marker"}}}`},
		{"non object record values", `{"records":{"k":123}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := newOAuthTestHome(t)
			writeOAuthTestFile(t, home, ".minimax/auth/prod/cn/mcode-public/auth.json", tc.body)
			b := newBrokerWithHome(home)
			prof := ProfileConfig{Ref: "mcode-oauth", Agent: AgentMcode, Model: "MiniMax-M4", ModelRef: "minimax-auth/MiniMax-M4", Provider: minimaxAuthProvider}
			items, err := b.Profiles(oauthProfilesConfig(prof))
			if err != nil {
				t.Fatalf("Profiles 不应返回系统错误：%v", err)
			}
			if items[0].Available || !strings.Contains(items[0].UnavailableReason, "credential_source_malformed") {
				t.Fatalf("损坏凭据应标记不可用且原因为 credential_source_malformed：%+v", items[0])
			}
			assertNoOAuthSecretLeak(t, "UnavailableReason", items[0].UnavailableReason, "secret-marker", "at-secret")

			err = b.Probe("mcode-oauth")
			if sourceKind(err) != "credential_source_malformed" {
				t.Fatalf("Probe 期望 credential_source_malformed，实际 %v", err)
			}
			assertNoOAuthSecretLeak(t, "Probe error", err.Error(), "secret-marker", "at-secret", "rt-secret")
			vals, err := b.Resolve(t.Context(), runmodel.RuntimeProfile{Ref: "mcode-oauth"})
			if sourceKind(err) != "credential_source_malformed" || vals != nil {
				t.Fatalf("Resolve 期望 credential_source_malformed，实际 err=%v", err)
			}
			assertNoOAuthSecretLeak(t, "Resolve error", err.Error(), "secret-marker", "at-secret", "rt-secret")
		})
	}
}

func TestMinimaxAuthOAuthModelRefAndVariantErrors(t *testing.T) {
	cases := []struct {
		name     string
		model    string
		modelRef string
		wantKind string
	}{
		{"unknown variant", "MiniMax-M4", "m:minimax-auth:MiniMax-M4:v:no-such-variant", "model_variant_unsupported"},
		{"empty variant on forced_on model", "MiniMax-M4", "m:minimax-auth:MiniMax-M4:v:", "model_variant_unsupported"},
		{"model mismatch slash", "MiniMax-M4", "minimax-auth/Other-Model", "default_model_unsupported"},
		{"model mismatch m ref", "MiniMax-M4", "m:minimax-auth:Other-Model:v:thinking", "default_model_unsupported"},
		{"custom provider ref rejected for oauth provider", "MiniMax-M4", "m:custom_provider%3Aminimax-cn:MiniMax-M4:v:thinking", "default_model_unsupported"},
		{"malformed m ref", "MiniMax-M4", "m:minimax-auth:", "default_model_unsupported"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := newOAuthTestHome(t)
			b := newBrokerWithHome(home)
			prof := ProfileConfig{Ref: "mcode-oauth", Agent: AgentMcode, Model: tc.model, ModelRef: tc.modelRef, Provider: minimaxAuthProvider}
			items, err := b.Profiles(oauthProfilesConfig(prof))
			if err != nil {
				t.Fatalf("Profiles 失败：%v", err)
			}
			if items[0].Available {
				t.Fatalf("非法 model_ref 不应标记可用：%+v", items[0])
			}
			assertNoOAuthSecretLeak(t, "UnavailableReason", items[0].UnavailableReason, oauthTestAccess, oauthTestRefresh)
			err = b.Probe("mcode-oauth")
			if sourceKind(err) != tc.wantKind {
				t.Fatalf("Probe 期望 %s，实际 %v", tc.wantKind, err)
			}
			assertNoOAuthSecretLeak(t, "Probe error", err.Error(), oauthTestAccess, oauthTestRefresh)
		})
	}
}

func TestMinimaxAuthOAuthTokenRotationKeepsStamp(t *testing.T) {
	home := newOAuthTestHome(t)
	b := newBrokerWithHome(home)
	prof := ProfileConfig{Ref: "mcode-oauth", Agent: AgentMcode, Model: "MiniMax-M4", ModelRef: "m:minimax-auth:MiniMax-M4:v:thinking", Provider: minimaxAuthProvider}
	items, err := b.Profiles(oauthProfilesConfig(prof))
	if err != nil || !items[0].Available {
		t.Fatalf("初次登记失败：err=%v", err)
	}
	stamp, _, err := b.describe(AgentMcode, minimaxAuthProvider, "MiniMax-M4")
	if err != nil {
		t.Fatal(err)
	}
	prof.CredentialStamp = stamp
	items, err = b.Profiles(oauthProfilesConfig(prof))
	if err != nil || !items[0].Available {
		t.Fatalf("带 stamp 登记后应可用：err=%v", err)
	}

	rotatedAccess := "rotated-access-TOKEN-Z9X8C7V6"
	rotatedRefresh := "rotated-refresh-TOKEN-B5N4M3L2"
	writeOAuthTestFile(t, home, ".minimax/auth/prod/cn/mcode-public/auth.json", oauthTestRecordPayload(rotatedAccess, rotatedRefresh, 8))

	if err := b.Probe("mcode-oauth"); err != nil {
		t.Fatalf("宿主令牌轮换不应使 stamp 失效：%v", err)
	}
	vals, err := b.Resolve(t.Context(), runmodel.RuntimeProfile{Ref: "mcode-oauth"})
	if err != nil {
		t.Fatalf("轮换后 Resolve 失败：%v", err)
	}
	if !strings.Contains(vals[mcodeAuthEnv], rotatedAccess) || strings.Contains(vals[mcodeAuthEnv], oauthTestAccess) {
		t.Fatal("Resolve 未读取轮换后的新 access token")
	}
	assertNoOAuthSecretLeak(t, "BootEnv", vals[BootEnv], rotatedAccess, rotatedRefresh, oauthTestAccess, oauthTestRefresh)
}

func TestMinimaxAuthCustomProviderZeroRegression(t *testing.T) {
	home := newOAuthTestHome(t)
	b := newBrokerWithHome(home)
	names, err := b.credentialNames(AgentMcode)
	if err != nil {
		t.Fatal(err)
	}
	assertEnvNamesContain(t, names, BootEnv, mcodeKeyEnv, mcodeAuthEnv, mcodeAuthStateEnv)

	cpProf := ProfileConfig{
		Ref: "mcode-cp", Agent: AgentMcode, Label: "cp", Model: "MiniMax-M4",
		ModelRef: formatMcodeACPModelRef("minimax-cn", "MiniMax-M4", mcodeACPVariant{hasVariant: true, variant: "thinking"}),
		Provider: "minimax-cn",
	}
	oauthProf := ProfileConfig{
		Ref: "mcode-oauth", Agent: AgentMcode, Label: "oauth", Model: "MiniMax-M4",
		ModelRef: "m:minimax-auth:MiniMax-M4", Provider: minimaxAuthProvider,
	}
	items, err := b.Profiles(oauthProfilesConfig(cpProf, oauthProf))
	if err != nil {
		t.Fatalf("Profiles 失败：%v", err)
	}
	if len(items) != 2 || !items[0].Available || !items[1].Available {
		t.Fatalf("custom_provider 与 OAuth 档位应同时可用：%+v", items)
	}
	if !slices.Equal(items[0].Runtime.CredentialEnvNames, []string{BootEnv, mcodeKeyEnv}) {
		t.Fatalf("custom_provider 的 CredentialEnvNames 被改变：%v", items[0].Runtime.CredentialEnvNames)
	}
	if items[0].Runtime.Model != cpProf.ModelRef {
		t.Fatalf("custom_provider 的 Runtime.Model 被改变：%q", items[0].Runtime.Model)
	}

	vals, err := b.Resolve(t.Context(), runmodel.RuntimeProfile{Ref: "mcode-cp"})
	if err != nil {
		t.Fatalf("custom_provider Resolve 失败：%v", err)
	}
	if len(vals) != 2 || vals[mcodeKeyEnv] != oauthTestCustomK {
		t.Fatalf("custom_provider Resolve 返回变量集合不符：%v", keysOf(vals))
	}
	boot := bootOf(t, vals)
	if len(boot.Files) != 2 || !slices.Equal(boot.Unset, []string{BootEnv}) {
		t.Fatalf("custom_provider bootSpec 结构被改变：%+v", boot)
	}
	if !strings.Contains(boot.Files[0].Content, "custom_provider:minimax-cn/MiniMax-M4") ||
		!strings.Contains(boot.Files[0].Content, "${"+mcodeKeyEnv+"}") {
		t.Fatalf("custom_provider 最小配置不符：%s", boot.Files[0].Content)
	}
	assertNoOAuthSecretLeak(t, "custom_provider config", boot.Files[0].Content)
	if strings.Contains(boot.Files[0].Content, oauthTestAccess) || strings.Contains(boot.Files[0].Content, oauthTestRefresh) {
		t.Fatal("custom_provider 配置混入了 OAuth 令牌")
	}
}
