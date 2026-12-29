//go:build !windows

package backendlaunch

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// requireLockedNodeImage 只使用本机已存在的锁定 node:24-bookworm-slim；缺失时跳过，不拉取镜像。
func requireLockedNodeImage(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker 未安装")
	}
	out, err := exec.Command("docker", "image", "inspect", "node:24-bookworm-slim", "--format", "{{.Id}}").CombinedOutput()
	if err != nil {
		t.Skipf("锁定镜像不可用: %v %s", err, out)
	}
	if !strings.HasPrefix(strings.TrimSpace(string(out)), "sha256:115c0283a426") {
		t.Skipf("本地 node 镜像不是锁定版本: %s", out)
	}
	return "node:24-bookworm-slim"
}

// runLockedCheckContainer 复现外层 verification 的独立容器参数：只读、无网络、非 root、cap-drop、
// 限资源，候选与测试树分别只读挂载到 /candidate 与 /checks，由 node /checks/check.js 执行。
// 候选代码只在容器内运行，宿主不加载它。
func runLockedCheckContainer(t *testing.T, ctx context.Context, candidate, checks string) (string, string, error) {
	t.Helper()
	name := fmt.Sprintf("teda-f077-check-%d-%d", os.Getpid(), time.Now().UnixNano())
	args := []string{"run", "--rm", "--name", name, "--entrypoint", "node",
		"--network", "none", "--read-only", "--user", fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()),
		"--cap-drop", "ALL", "--security-opt", "no-new-privileges", "--pids-limit", "64",
		"--memory", "256m", "--memory-swap", "256m", "--cpus", "1",
		"--tmpfs", fmt.Sprintf("/tmp:rw,noexec,nosuid,size=16m,uid=%d,gid=%d", os.Getuid(), os.Getgid()),
		"-v", candidate + ":/candidate:ro", "-v", checks + ":/checks:ro", "-w", "/candidate",
		"-e", "HOME=/tmp", "-e", "NODE_OPTIONS=", "node:24-bookworm-slim", "/checks/check.js"}
	out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
	if ctx.Err() != nil {
		_ = exec.Command("docker", "rm", "-f", name).Run()
	}
	return name, string(out), err
}

func dockerCheckReport(t *testing.T, out string) (bool, []string) {
	t.Helper()
	sc := bufio.NewScanner(strings.NewReader(out))
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var report struct {
			OK      bool `json:"ok"`
			Results []struct {
				Name string `json:"name"`
				OK   bool   `json:"ok"`
			} `json:"results"`
		}
		if err := json.Unmarshal([]byte(line), &report); err != nil {
			continue
		}
		var failed []string
		for _, r := range report.Results {
			if !r.OK {
				failed = append(failed, r.Name)
			}
		}
		return report.OK, failed
	}
	t.Fatalf("container output has no report: %s", out)
	return false, nil
}

// 7 秒异步导出必须在外层整体预算内成功，证明固定脚本不再附加每断言 5 秒限制。
func TestLockedContainerSevenSecondExportSucceedsWithinOuterBudget(t *testing.T) {
	requireLockedNodeImage(t)
	candidate := t.TempDir()
	body := "export async function label() {\n  await new Promise(function (resolve) { setTimeout(resolve, 7000); });\n  return 'done-7s';\n}\n"
	if err := os.WriteFile(filepath.Join(candidate, "product.mjs"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	checks := filepath.Join(t.TempDir(), "checks")
	assertions := []AcceptanceAssertion{{
		Kind: AssertJSExportEquals, Path: "product.mjs", Text: "label", Value: json.RawMessage(`{"args":[],"expected":"done-7s"}`),
	}}
	if err := writePrepareCheck(checks, assertions); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	start := time.Now()
	_, out, err := runLockedCheckContainer(t, ctx, candidate, checks)
	if err != nil {
		t.Fatalf("docker run: %v %s", err, out)
	}
	if elapsed := time.Since(start); elapsed < 7*time.Second {
		t.Fatalf("7 秒导出未真实等待: %s %s", elapsed, out)
	}
	ok, failed := dockerCheckReport(t, out)
	if !ok {
		t.Fatalf("7 秒导出被内层超时或误判失败: %v %s", failed, out)
	}
}

// 候选死循环由外层 verification 预算回收；测试使用自己的 context 超时并强制清理容器，
// 不在宿主遗留进程。
func TestLockedContainerDeadLoopIsReclaimedByOuterTimeout(t *testing.T) {
	requireLockedNodeImage(t)
	candidate := t.TempDir()
	if err := os.WriteFile(filepath.Join(candidate, "product.mjs"), []byte("export function label(){ for(;;){} }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	checks := filepath.Join(t.TempDir(), "checks")
	assertions := []AcceptanceAssertion{{
		Kind: AssertJSExportEquals, Path: "product.mjs", Text: "label", Value: json.RawMessage(`{"args":[],"expected":"x"}`),
	}}
	if err := writePrepareCheck(checks, assertions); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	name, out, err := runLockedCheckContainer(t, ctx, candidate, checks)
	if err == nil {
		t.Fatalf("死循环未被外层超时回收: %s", out)
	}
	if inspect := exec.Command("docker", "inspect", name); inspect.Run() == nil {
		t.Fatalf("超时后容器仍在运行: %s", name)
	}
}
