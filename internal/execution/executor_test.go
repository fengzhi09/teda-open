package execution

import (
	"errors"
	"github.com/caelis-labs/acp-go-sdk"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"teda/internal/runmodel"
)

func TestCheckEnvelopeRejectsMalformedFrames(t *testing.T) {
	for _, frame := range []string{
		`[1,2,3]`, `"x"`, `{"jsonrpc":"1.0","id":1,"result":{}}`, `{"id":1,"result":{}}`,
		`{"jsonrpc":"2.0","id":null,"result":{}}`, `{"jsonrpc":"2.0","id":1.5,"result":{}}`,
		`{"jsonrpc":"2.0","id":1}`, `{"jsonrpc":"2.0","id":1,"method":"x","result":{}}`, `{`,
		`{"jsonrpc":"2.0","id":true,"result":{}}`, `{"jsonrpc":"2.0","method":42}`,
		`{"jsonrpc":"2.0","id":1,"error":{"code":1,"message":"m"},"method":"x"}`,
	} {
		if err := checkEnvelope([]byte(frame)); !errors.Is(err, ErrProtocol) {
			t.Errorf("checkEnvelope(%s) = %v, want ErrProtocol", frame, err)
		}
	}
	for _, frame := range []string{
		`{"jsonrpc":"2.0","id":1,"result":{}}`, `{"jsonrpc":"2.0","id":"a","error":{"code":1,"message":"m"}}`,
		`{"jsonrpc":"2.0","id":2,"method":"session/request_permission","params":{}}`,
		`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s"}}`,
	} {
		if err := checkEnvelope([]byte(frame)); err != nil {
			t.Errorf("checkEnvelope(%s) = %v, want ok", frame, err)
		}
	}
}

// 入站 guard 在 SDK 之前终止坏帧：单帧上限、EOF 截断、累计预算与批量都返回 ErrProtocol。
func TestStrictReaderFailsClosedOnLimitsAndBadFrames(t *testing.T) {
	read := func(src string, frameLimit int, totalLimit int64) (string, error) {
		out, err := io.ReadAll(newStrictReader(io.NopCloser(strings.NewReader(src)), frameLimit, totalLimit))
		return string(out), err
	}
	valid := `{"jsonrpc":"2.0","id":1,"result":{}}` + "\n"
	if _, err := read(valid+"{\"a\":\""+strings.Repeat("x", 64)+"\"}\n", 32, 1<<20); !errors.Is(err, ErrProtocol) {
		t.Fatalf("oversized frame err = %v", err)
	}
	if _, err := read(`{"jsonrpc":"2.0","id":1,"result":{}}`, 1024, 1<<20); !errors.Is(err, ErrProtocol) {
		t.Fatalf("truncated frame err = %v", err)
	}
	if _, err := read(valid, 1024, int64(len(valid)-1)); !errors.Is(err, ErrProtocol) {
		t.Fatalf("total budget err = %v", err)
	}
	if _, err := read("[1,2,3]\n"+valid, 1024, 1<<20); !errors.Is(err, ErrProtocol) {
		t.Fatalf("batch frame err = %v", err)
	}
	if out, err := read("\n"+strings.TrimSuffix(valid, "\n")+"\r\n", 1024, 1<<20); err != nil || out != strings.TrimSuffix(valid, "\n")+"\r\n" {
		t.Fatalf("valid stream = %q, %v", out, err)
	}
}

// SDK 日志只保留级别、固定消息与方法名，err 与其他属性里的正文不进入记录。
func TestSDKLogKeepsMetadataOnly(t *testing.T) {
	lg := newSDKLog()
	slog.New(lg).Warn("notification handler failed", "method", "session/update",
		"err", errors.New("cannot decode SESSION-BODY-42 into field"), "params", "SESSION-BODY-42")
	joined := strings.Join(lg.snapshot(), "\n")
	if strings.Contains(joined, "SESSION-BODY-42") {
		t.Fatalf("sdk log carried notification body: %q", joined)
	}
	if !strings.Contains(joined, "WARN notification handler failed method=session/update") {
		t.Fatalf("sdk log lost metadata: %q", joined)
	}
}

func TestContainerNameAndImageValidation(t *testing.T) {
	for _, bad := range []string{"", "-x", "a/b", "a b", "x..y", strings.Repeat("a", 65)} {
		if _, err := containerName(runmodel.RunID(bad)); !errors.Is(err, runmodel.ErrInvalid) {
			t.Errorf("containerName(%q) err = %v", bad, err)
		}
	}
	if name, _ := containerName("Run_1-x"); name != "teda-l2-Run_1-x" {
		t.Fatalf("containerName = %q", name)
	}
	for _, bad := range []string{"node:24", "node", "node@sha256:abc", "sha256:abc", ""} {
		if err := validateImage(bad); !errors.Is(err, runmodel.ErrInvalid) {
			t.Errorf("validateImage(%q) err = %v", bad, err)
		}
	}
	for _, ok := range []string{"node@sha256:" + strings.Repeat("a", 64), "sha256:" + strings.Repeat("b", 64), "registry.example.com:5000/a/b@sha256:" + strings.Repeat("c", 64)} {
		if err := validateImage(ok); err != nil {
			t.Errorf("validateImage(%q) err = %v", ok, err)
		}
	}
}

func TestMountArgsRejectOverlapSymlinkAndFiles(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "ws")
	ref := filepath.Join(base, "ref")
	nested := filepath.Join(base, "ws", "sub")
	file := filepath.Join(base, "file")
	link := filepath.Join(base, "link")
	for _, d := range []string{root, ref, nested, filepath.Join(base, "l")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(base, "l"), link); err != nil {
		t.Fatal(err)
	}
	if args, err := mountArgs(root, []string{ref}); err != nil || len(args) != 4 || !strings.HasSuffix(args[3], ",dst=/input/0,ro") || !strings.HasSuffix(args[1], ",dst=/workspace") {
		t.Fatalf("valid mounts = %v, %v", args, err)
	}
	for _, tc := range []struct {
		name, root string
		ro         []string
	}{
		{"root nested in input", nested, []string{root}},
		{"input nested in root", root, []string{nested}},
		{"duplicate", root, []string{ref, ref}},
		{"file root", file, nil},
		{"symlink root", link, nil},
		{"symlink input", root, []string{link}},
		{"relative", "ws", nil},
		{"comma", root, []string{base + ",x"}},
	} {
		if _, err := mountArgs(tc.root, tc.ro); !errors.Is(err, runmodel.ErrInvalid) {
			t.Errorf("%s: err = %v, want ErrInvalid", tc.name, err)
		}
	}
}

func TestChoosePermissionMapsDecisions(t *testing.T) {
	req := runmodel.PermissionRequest{Run: "r1", GrantEpoch: 3, Command: "c1"}
	options := []acp.PermissionOption{{OptionId: "no", Kind: acp.PermissionOptionKindRejectOnce}, {OptionId: "yes", Kind: acp.PermissionOptionKindAllowOnce}, {OptionId: "always", Kind: acp.PermissionOptionKindAllowAlways}}
	stale := runmodel.PermissionDecision{Run: "r1", GrantEpoch: 2, Command: "c1", Allow: true}
	if id, allow := choosePermission(options, stale, req, nil); allow || id != "no" {
		t.Fatalf("stale epoch decision = %q allow=%v", id, allow)
	}
	if id, allow := choosePermission(options, runmodel.PermissionDecision{Run: "r1", GrantEpoch: 3, Command: "c1", Allow: true}, req, nil); !allow || id != "yes" {
		t.Fatalf("allow decision = %q allow=%v", id, allow)
	}
	if id, allow := choosePermission([]acp.PermissionOption{{OptionId: "always", Kind: acp.PermissionOptionKindAllowAlways}, {OptionId: "no", Kind: acp.PermissionOptionKindRejectOnce}}, runmodel.PermissionDecision{Run: "r1", GrantEpoch: 3, Command: "c1", Allow: true}, req, nil); allow || id != "no" {
		t.Fatalf("allow without allow_once must reject, got %q allow=%v", id, allow)
	}
	if id, _ := choosePermission(options, runmodel.PermissionDecision{Run: "r1", GrantEpoch: 3, Command: "c1", Allow: true}, req, errors.New("timeout")); id != "no" {
		t.Fatalf("timeout decision = %q", id)
	}
	if id, _ := choosePermission([]acp.PermissionOption{{OptionId: "yes", Kind: acp.PermissionOptionKindAllowOnce}}, runmodel.PermissionDecision{Run: "r1", GrantEpoch: 3, Command: "c1", Allow: false}, req, nil); id != "" {
		t.Fatalf("deny without reject option = %q, want empty", id)
	}
}

func TestSelectModelUsesAdvertisedValuesOnly(t *testing.T) {
	conn := &acpConn{}
	ungrouped := acp.SessionConfigSelectOptionsUngrouped{{Value: "glm-test"}, {Value: "m%3Acpu%3Agpu%3Au"}}
	grouped := acp.SessionConfigSelectOptionsGrouped{{Name: "G", Options: []acp.SessionConfigSelectOption{{Value: "glm-test"}}}}
	for _, options := range []acp.SessionConfigSelectOptions{{Ungrouped: &ungrouped}, {Grouped: &grouped}} {
		sess := sessionInfo{ID: "s", ConfigOptions: []acp.SessionConfigOption{{Select: &acp.SessionConfigOptionSelect{Id: "model", Options: options}}}}
		if label, err := selectModel(t.Context(), conn, sess, ""); err != nil || label != "profile-default" {
			t.Fatalf("empty model = %q, %v", label, err)
		}
		if _, err := selectModel(t.Context(), conn, sess, "other-model"); !errors.Is(err, ErrCapabilityUnavailable) {
			t.Fatalf("unadvertised model err = %v", err)
		}
	}
	if _, err := selectModel(t.Context(), conn, sessionInfo{ID: "s"}, "glm-test"); !errors.Is(err, ErrCapabilityUnavailable) {
		t.Fatalf("no config option err = %v", err)
	}
	if _, err := selectModel(t.Context(), conn, sessionInfo{ID: "s", ConfigOptions: []acp.SessionConfigOption{{Boolean: &acp.SessionConfigOptionBoolean{Id: "model"}}}}, "glm-test"); !errors.Is(err, ErrCapabilityUnavailable) {
		t.Fatalf("non-select model option err = %v", err)
	}
}

func root0(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "ws")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestOverlapsUsesPathSemantics(t *testing.T) {
	for _, pair := range [][2]string{{"/a/b", "/a/b/c"}, {"/a/b/c", "/a/b"}, {"/a/b", "/a/b"}, {"/a/b", "/a/../a/b/c"}} {
		if !overlaps(filepath.Clean(pair[0]), filepath.Clean(pair[1])) {
			t.Errorf("overlaps(%q, %q) = false", pair[0], pair[1])
		}
	}
	for _, pair := range [][2]string{{"/a/b", "/a/bc"}, {"/a/b", "/c"}, {"/ab", "/a"}} {
		if overlaps(pair[0], pair[1]) {
			t.Errorf("overlaps(%q, %q) = true", pair[0], pair[1])
		}
	}
}

func TestMountArgsResolvesParentSymlinkAndRejectsSymlinkRoot(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "real")
	if err := os.MkdirAll(filepath.Join(real, "ws"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	args, err := mountArgs(filepath.Join(link, "ws"), nil)
	if err != nil {
		t.Fatalf("parent symlink must be resolved, got %v", err)
	}
	if want := "type=bind,bind-recursive=disabled,src=" + filepath.Join(real, "ws") + ",dst=/workspace"; args[1] != want {
		t.Fatalf("mount = %q, want %q", args[1], want)
	}
	direct := filepath.Join(base, "direct")
	if err := os.Symlink(filepath.Join(real, "ws"), direct); err != nil {
		t.Fatal(err)
	}
	if _, err := mountArgs(direct, nil); !errors.Is(err, runmodel.ErrInvalid) {
		t.Fatalf("symlink root err = %v, want ErrInvalid", err)
	}
	if _, err := mountArgs("ws", nil); !errors.Is(err, runmodel.ErrInvalid) {
		t.Fatalf("relative root err = %v, want ErrInvalid", err)
	}
}

func TestRedactorMasksSensitiveJsonLeaves(t *testing.T) {
	r := newRedactor(map[string]string{"CRED": `{"type":"service_account","project_id":"teda-demo","private_key":"-----BEGIN PRIVATE KEY-----abc","token":{"access":"ya29.leaf-token-value"}}`})
	for _, leak := range []string{"-----BEGIN PRIVATE KEY-----abc", "ya29.leaf-token-value"} {
		if got := r.redact("agent echoed " + leak); strings.Contains(got, leak) {
			t.Errorf("redact leaked %q: %q", leak, got)
		}
	}
	for _, keep := range []string{"project teda-demo finished", "type service_account"} {
		if got := r.redact(keep); strings.Contains(got, "redacted") {
			t.Errorf("non-sensitive leaf must stay readable: %q", got)
		}
	}
	if got := r.redact(strings.Repeat("x", 30)); strings.Contains(got, "redacted") {
		t.Errorf("unrelated text must not be masked: %q", got)
	}
}

func TestRedactorStripsCredentialValues(t *testing.T) {
	r := newRedactor(map[string]string{"A": "sk-secret-123456", "B": "sk-secret-123456-extra-long"})
	if got := r.redact("token sk-secret-123456-extra-long and sk-secret-123456"); strings.Contains(got, "sk-secret") {
		t.Fatalf("redact leaked: %q", got)
	}
}

// 若规划、非 mcode 或旧授权复用实现阶段的挂载，原本不可执行的临时目录就会取得执行权限。
func TestDockerMcodeShimScope(t *testing.T) {
	profile := runmodel.RuntimeProfile{Ref: "dev", Digest: "current", Image: "stock", Argv: []string{"node", "-e", "trusted"}}
	cfg := Config{TmpfsBytes: 256 << 20, UID: 1234, GID: 2345,
		Env:                 map[string]string{"MINIMAX_DATA_DIR": "/tmp/mdata"},
		DockerMcodeProfiles: map[string]runmodel.RuntimeProfile{"dev": profile}}
	mounts, err := dockerTmpfs(cfg, profile, false)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"/tmp:rw,nosuid,nodev,size=234618880,mode=1777,noexec",
		"/home/teda:rw,nosuid,nodev,size=268435456,mode=1777,noexec",
		"/tmp/mdata:rw,nosuid,nodev,noexec,size=33554432,mode=0700,uid=1234,gid=2345",
		"/tmp/mdata/shims:rw,nosuid,nodev,exec,size=262144,mode=0700,uid=1234,gid=2345",
	}
	if len(mounts) != 2*len(want) {
		t.Fatal(mounts)
	}
	for i, m := range want {
		if mounts[2*i] != "--tmpfs" || mounts[2*i+1] != m {
			t.Fatalf("mount %d: %v", i, mounts)
		}
	}
	other := profile
	other.Ref = "codex"
	for _, p := range []runmodel.RuntimeProfile{other, profile} {
		args, err := dockerTmpfs(cfg, p, p.Ref == profile.Ref)
		if err != nil || len(args) != 4 || strings.Contains(strings.Join(args, " "), "/tmp/mdata") {
			t.Fatalf("unrelated mount: %v %v", args, err)
		}
	}
	for _, change := range []func(*Config, *runmodel.RuntimeProfile){
		func(_ *Config, p *runmodel.RuntimeProfile) { p.Digest = "prior" },
		func(_ *Config, p *runmodel.RuntimeProfile) { p.Image = "other" },
		func(_ *Config, p *runmodel.RuntimeProfile) { p.Argv = []string{"node", "unregistered"} },
		func(c *Config, _ *runmodel.RuntimeProfile) { c.UID = 0 },
		func(c *Config, _ *runmodel.RuntimeProfile) { c.GID = 0 },
		func(c *Config, _ *runmodel.RuntimeProfile) { c.TmpfsBytes = 32 << 20 },
		func(c *Config, _ *runmodel.RuntimeProfile) {
			c.Env = map[string]string{"MINIMAX_DATA_DIR": "/workspace"}
		},
	} {
		c, p := cfg, profile
		change(&c, &p)
		if _, err := dockerTmpfs(c, p, false); !errors.Is(err, runmodel.ErrInvalid) {
			t.Fatalf("accepted %#v (%v)", p, err)
		}
	}
}
