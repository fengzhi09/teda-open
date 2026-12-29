//go:build !windows

package main

import (
	"os"
	"path/filepath"
	"testing"
)

func prepareSharedTestDir(t *testing.T, holderID string) (dir, holderPath, serverPath, runtimePath, discoveryPath string) {
	t.Helper()
	dir = filepath.Join(t.TempDir(), "ephemeral")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	holderPath = filepath.Join(dir, "holders-"+holderID+".lock")
	serverPath = filepath.Join(dir, "server-"+holderID+".lock")
	runtimePath = filepath.Join(dir, "runtime.lock")
	discoveryPath = filepath.Join(dir, "connection.json")
	for _, p := range []string{holderPath, serverPath, runtimePath} {
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir, holderPath, serverPath, runtimePath, discoveryPath
}

func TestSharedEphemeralCleanupDoesNotDeleteNewerDiscovery(t *testing.T) {
	const hid = "h-1111222233334444"
	_, holderPath, serverPath, runtimePath, discoveryPath := prepareSharedTestDir(t, hid)
	life, err := openSharedEphemeralLifecycle(sharedEphemeralOptions{
		HolderLock:    holderPath,
		ServerLock:    serverPath,
		RuntimeLock:   runtimePath,
		DiscoveryFile: discoveryPath,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := life.writeDiscovery("127.0.0.1:18080", "tok-old-123456", "b-oldinst", "ws-1111111111111111"); err != nil {
		t.Fatal(err)
	}
	// 模拟已被更新实例接管的新发现文件
	newer := `{"url":"http://127.0.0.1:19090","token":"tok-new-123456","backend_instance_id":"b-newinst","workspace_id":"ws-1111111111111111","holder_id":"h-9999888877776666"}`
	if err := os.WriteFile(discoveryPath, []byte(newer), 0o600); err != nil {
		t.Fatal(err)
	}
	life.cleanup()

	got, err := os.ReadFile(discoveryPath)
	if err != nil {
		t.Fatalf("旧实例清理不得误删较新实例的发现文件：%v", err)
	}
	if string(got) != newer {
		t.Fatalf("发现文件内容被改动：got=%q", string(got))
	}
}
