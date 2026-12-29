//go:build !windows

package backendlaunch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"teda/internal/uiprotocol"
)

func buildSharedEphemeralTestBackend(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "teda-backend")
	cmd := exec.Command("go", "build", "-o", bin, "teda/cmd/teda-backend")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build teda-backend 失败：%v\n%s", err, string(out))
	}
	return bin
}

func isolateSharedEphemeralHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, "share"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	t.Setenv("TEDA_BACKEND_URL", "")
	t.Setenv("TEDA_BACKEND_TOKEN", "")
	return home
}

func assertNoManagedConfig(t *testing.T, root string) {
	t.Helper()
	mp, err := LocateManaged(root)
	if err != nil {
		t.Fatalf("LocateManaged: %v", err)
	}
	if _, err := os.Stat(mp.ConfigPath); !os.IsNotExist(err) {
		t.Fatalf("未登记共享临时后台绝不应生成受管配置：%s (err=%v)", mp.ConfigPath, err)
	}
}

func TestSharedEphemeralLifecycleSymlinkAndIsolation(t *testing.T) {
	bin := buildSharedEphemeralTestBackend(t)
	isolateSharedEphemeralHome(t)

	parentA := t.TempDir()
	projA := filepath.Join(parentA, "same-name")
	if err := os.MkdirAll(projA, 0o700); err != nil {
		t.Fatal(err)
	}
	linkA := filepath.Join(t.TempDir(), "projA-link")
	if err := os.Symlink(projA, linkA); err != nil {
		t.Fatal(err)
	}
	parentB := t.TempDir()
	projB := filepath.Join(parentB, "same-name")
	if err := os.MkdirAll(projB, 0o700); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	// 1. 首次启动（通过真实路径）
	h1, err := ConnectSharedEphemeral(ctx, SharedEphemeralConnectOptions{Root: projA, Binary: bin})
	if err != nil {
		t.Fatalf("首次 ConnectSharedEphemeral 失败：%v", err)
	}
	defer func() { _ = h1.Release() }()
	if !h1.Started || h1.InstanceID == "" || h1.HolderID == "" {
		t.Fatalf("首次句柄字段异常：%+v", h1)
	}
	if h1.Caps.Tasks.ExecutionAvailable {
		t.Fatal("未登记共享临时后台不得开启 L2 编程执行")
	}
	assertNoManagedConfig(t, projA)

	// 校验 Format / GoString 不泄露 token
	discRaw, err := os.ReadFile(h1.Paths.DiscoveryPath)
	if err != nil {
		t.Fatalf("读取发现文件失败：%v", err)
	}
	var disc sharedDiscoveryRecord
	if err := json.Unmarshal(discRaw, &disc); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(fmt.Sprintf("%v %#v", h1, h1), disc.Token) {
		t.Fatal("SharedEphemeralHandle 格式化输出不得泄露 token")
	}

	// 2. 通过符号链接路径加入：必须解析为同一规范工程并共享唯一后台
	h2, err := ConnectSharedEphemeral(ctx, SharedEphemeralConnectOptions{Root: linkA, Binary: bin})
	if err != nil {
		t.Fatalf("符号链接路径加入共享后台失败：%v", err)
	}
	defer func() { _ = h2.Release() }()
	if h2.Started {
		t.Fatal("第二端加入时应复用已有共享后台，而非重复启动")
	}
	if h2.InstanceID != h1.InstanceID || h2.HolderID != h1.HolderID || h2.Paths.WorkspaceID != h1.Paths.WorkspaceID {
		t.Fatalf("符号链接路径应复用同一实例：h1=%v h2=%v", h1, h2)
	}

	// 3. 同名不同目录的工程 B 必须完全隔离
	hB, err := ConnectSharedEphemeral(ctx, SharedEphemeralConnectOptions{Root: projB, Binary: bin})
	if err != nil {
		t.Fatalf("工程 B 启动失败：%v", err)
	}
	defer func() { _ = hB.Release() }()
	if hB.InstanceID == h1.InstanceID || hB.Paths.WorkspaceID == h1.Paths.WorkspaceID {
		t.Fatalf("不同工程绝不得共享后台：A=%v B=%v", h1, hB)
	}

	// 4. 释放首端 h1，因 h2 仍在持有，后台必须保持存活且 h2 可继续读写
	if err := h1.Release(); err != nil {
		t.Fatalf("释放 h1 失败：%v", err)
	}
	if err := h1.Release(); err != nil {
		t.Fatalf("重复释放 h1 必须幂等：%v", err)
	}
	time.Sleep(150 * time.Millisecond)
	var caps uiprotocol.CapabilitiesOut
	if err := h2.Client.Call(ctx, uiprotocol.FuncCapabilitiesGet, nil, &caps); err != nil {
		t.Fatalf("首端退出后第二端仍应可访问同一后台：%v", err)
	}
	if caps.InstanceID != h1.InstanceID {
		t.Fatalf("实例标识变化：got=%q want=%q", caps.InstanceID, h1.InstanceID)
	}

	// 5. 第三端 h3 后来加入，应仍命中同一实例
	h3, err := DiscoverSharedEphemeral(ctx, SharedEphemeralConnectOptions{Root: projA})
	if err != nil {
		t.Fatalf("DiscoverSharedEphemeral 失败：%v", err)
	}
	defer func() { _ = h3.Release() }()
	if h3.InstanceID != h1.InstanceID {
		t.Fatalf("第三端发现实例不符：got=%q want=%q", h3.InstanceID, h1.InstanceID)
	}

	// 6. 释放 h2 与最后持有者 h3 -> 后台必须优雅退出并清理发现与锁文件
	if err := h2.Release(); err != nil {
		t.Fatalf("释放 h2 失败：%v", err)
	}
	if err := h3.Release(); err != nil {
		t.Fatalf("释放最后持有者 h3 失败：%v", err)
	}

	for _, p := range []string{h1.Paths.DiscoveryPath, h1.holderPath, h1.serverPath} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("最后持有者释放后应清理 %s，实际 err=%v", p, err)
		}
	}
	if _, err := DiscoverSharedEphemeral(ctx, SharedEphemeralConnectOptions{Root: projA}); !errors.Is(err, ErrSharedEphemeralNotRunning) {
		t.Fatalf("退出后 DiscoverSharedEphemeral 应返回 ErrSharedEphemeralNotRunning，实际：%v", err)
	}

	// 清理工程 B
	if err := hB.Release(); err != nil {
		t.Fatalf("释放 hB 失败：%v", err)
	}
}
