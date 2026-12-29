package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"teda/internal/backendlaunch"
	"teda/internal/filelock"
	"teda/internal/privatepath"
)

const (
	sharedHolderPollInterval  = 50 * time.Millisecond
	sharedCleanupLockTimeout  = 5 * time.Second
	sharedRuntimeLockBaseName = "runtime.lock"
	sharedDiscoveryBaseName   = "connection.json"
)

var sharedHolderLockPattern = regexp.MustCompile(`^holders-(h-[0-9a-f]{16})\.lock$`)

// sharedDiscoveryRecord 是未登记工程共享临时后台写入私有目录的发现记录。
// 仅含当前用户私有目录内的回环连接元数据与工作区/持有者绑定信息；绝不写入工程目录。
type sharedDiscoveryRecord struct {
	URL                   string `json:"url"`
	Token                 string `json:"token"`
	BackendInstanceID     string `json:"backend_instance_id"`
	WorkspaceID           string `json:"workspace_id"`
	HolderID              string `json:"holder_id"`
	BoxLiteRegistrationID string `json:"boxlite_registration_id,omitempty"`
}

type sharedEphemeralOptions struct {
	HolderLock    string
	ServerLock    string
	RuntimeLock   string
	DiscoveryFile string
}

// sharedEphemeralLifecycle 管理未登记共享临时后台的内核文件锁存活证明、
// 活跃客户端零持有自动退出监控以及退出时的安全发现文件清理。
type sharedEphemeralLifecycle struct {
	dir           string
	holderID      string
	holderPath    string
	serverPath    string
	runtimePath   string
	discoveryPath string

	serverLockFile *os.File
	holderLockFile *os.File

	mu               sync.Mutex
	discoveryWritten bool
	instanceID       string
	cleaned          bool
}

func (o sharedEphemeralOptions) enabled() bool {
	return strings.TrimSpace(o.HolderLock) != "" ||
		strings.TrimSpace(o.ServerLock) != "" ||
		strings.TrimSpace(o.RuntimeLock) != "" ||
		strings.TrimSpace(o.DiscoveryFile) != ""
}

// openSharedEphemeralLifecycle 严格校验私有目录、0600 常规锁文件、属主与命名约定，
// 并立即排他持有 server-<holderID>.lock 作为当前后台存活的内核级证明。
func openSharedEphemeralLifecycle(opts sharedEphemeralOptions) (*sharedEphemeralLifecycle, error) {
	holderPath := strings.TrimSpace(opts.HolderLock)
	serverPath := strings.TrimSpace(opts.ServerLock)
	runtimePath := strings.TrimSpace(opts.RuntimeLock)
	discoveryPath := strings.TrimSpace(opts.DiscoveryFile)
	if holderPath == "" || serverPath == "" || runtimePath == "" || discoveryPath == "" {
		return nil, errors.New("--holder-lock、--server-lock、--runtime-lock 与 --discovery-file 必须同时指定")
	}
	for _, p := range []string{holderPath, serverPath, runtimePath, discoveryPath} {
		if !filepath.IsAbs(p) {
			return nil, errors.New("未登记共享后台锁与发现文件路径必须是绝对路径")
		}
	}
	dir := filepath.Clean(filepath.Dir(discoveryPath))
	if filepath.Clean(filepath.Dir(holderPath)) != dir ||
		filepath.Clean(filepath.Dir(serverPath)) != dir ||
		filepath.Clean(filepath.Dir(runtimePath)) != dir {
		return nil, errors.New("未登记共享后台锁与发现文件必须位于同一私有目录")
	}
	if err := checkSharedPrivateDir(dir); err != nil {
		return nil, err
	}
	matches := sharedHolderLockPattern.FindStringSubmatch(filepath.Base(holderPath))
	if len(matches) != 2 {
		return nil, errors.New("--holder-lock 文件名不符合合同")
	}
	holderID := matches[1]
	if filepath.Base(serverPath) != "server-"+holderID+".lock" {
		return nil, errors.New("--server-lock 文件名与 --holder-lock 不匹配")
	}
	if filepath.Base(runtimePath) != sharedRuntimeLockBaseName {
		return nil, errors.New("--runtime-lock 文件名必须为 runtime.lock")
	}
	if filepath.Base(discoveryPath) != sharedDiscoveryBaseName {
		return nil, errors.New("--discovery-file 文件名必须为 connection.json")
	}

	if err := checkSharedPrivateRegularFile(holderPath, "持有者锁文件"); err != nil {
		return nil, err
	}
	if err := checkSharedPrivateRegularFile(serverPath, "服务存活锁文件"); err != nil {
		return nil, err
	}
	if err := checkSharedPrivateRegularFile(runtimePath, "运行时互斥锁文件"); err != nil {
		return nil, err
	}
	if _, err := os.Lstat(discoveryPath); err == nil {
		if err := checkSharedPrivateRegularFile(discoveryPath, "发现文件"); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, errors.New("无法检查共享发现文件")
	}

	serverFile, err := os.OpenFile(serverPath, os.O_RDWR, 0o600)
	if err != nil {
		return nil, errors.New("无法打开服务存活锁文件")
	}
	if err := filelock.TryLockExclusive(serverFile); err != nil {
		_ = serverFile.Close()
		return nil, errors.New("服务存活锁文件已被占用，拒绝重复启动")
	}

	holderFile, err := os.OpenFile(holderPath, os.O_RDWR, 0o600)
	if err != nil {
		_ = filelock.Unlock(serverFile)
		_ = serverFile.Close()
		return nil, errors.New("无法打开持有者锁文件")
	}

	return &sharedEphemeralLifecycle{
		dir:            dir,
		holderID:       holderID,
		holderPath:     holderPath,
		serverPath:     serverPath,
		runtimePath:    runtimePath,
		discoveryPath:  discoveryPath,
		serverLockFile: serverFile,
		holderLockFile: holderFile,
	}, nil
}

// writeDiscovery 原子写入 0600 共享发现文件，供同用户同工程的后续客户端发现与核验。
func (l *sharedEphemeralLifecycle) writeDiscovery(addr, token, instanceID, workspaceID string) error {
	if l == nil {
		return nil
	}
	if err := checkSharedPrivateDir(l.dir); err != nil {
		return err
	}
	rec := sharedDiscoveryRecord{
		URL:                   "http://" + addr,
		Token:                 token,
		BackendInstanceID:     instanceID,
		WorkspaceID:           workspaceID,
		HolderID:              l.holderID,
		BoxLiteRegistrationID: backendlaunch.SharedBoxLiteRegistrationID(os.Getenv("TEDA_BOXLITE_REGISTRATION")),
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return errors.New("共享发现文件序列化失败")
	}
	tmp, err := os.CreateTemp(l.dir, ".connection-*.tmp")
	if err != nil {
		return errors.New("无法创建共享发现临时文件")
	}
	tmpPath := tmp.Name()
	keepTmp := false
	defer func() {
		if !keepTmp {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil || !privatepath.PrivateFile(tmp) {
		_ = tmp.Close()
		return errors.New("无法收紧共享发现临时文件权限")
	}
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return errors.New("无法写入共享发现临时文件")
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return errors.New("无法刷盘共享发现临时文件")
	}
	if err := tmp.Close(); err != nil {
		return errors.New("无法关闭共享发现临时文件")
	}
	if _, err := os.Lstat(l.discoveryPath); err == nil {
		if err := checkSharedPrivateRegularFile(l.discoveryPath, "发现文件"); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return errors.New("无法检查共享发现文件")
	}
	if err := os.Rename(tmpPath, l.discoveryPath); err != nil {
		return errors.New("无法原子更新共享发现文件")
	}
	keepTmp = true
	_ = filelock.SyncDir(l.dir)

	l.mu.Lock()
	l.discoveryWritten = true
	l.instanceID = instanceID
	l.mu.Unlock()
	return nil
}

// startWatchdog 监控持有者锁：一旦所有客户端释放或崩溃导致 LOCK_SH 归零，
// 立即持有 LOCK_EX（阻断后续竞态加入）并触发本后台优雅关闭。
func (l *sharedEphemeralLifecycle) startWatchdog(ctx context.Context, cancel context.CancelFunc) {
	if l == nil {
		return
	}
	go func() {
		ticker := time.NewTicker(sharedHolderPollInterval)
		defer ticker.Stop()
		for {
			if l.tryClaimDraining() {
				cancel()
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

func (l *sharedEphemeralLifecycle) tryClaimDraining() bool {
	l.mu.Lock()
	hf := l.holderLockFile
	cleaned := l.cleaned
	l.mu.Unlock()
	if cleaned || hf == nil {
		return false
	}
	return filelock.TryLockExclusive(hf) == nil
}

// cleanup 在 HTTP 与 svc.Close() 完全结束后，于 runtime.lock 保护下仅回收属于本实例的发现文件与锁文件，
// 绝不删除其他较新实例已接管的发现文件。可重复调用。
func (l *sharedEphemeralLifecycle) cleanup() {
	if l == nil {
		return
	}
	l.mu.Lock()
	if l.cleaned {
		l.mu.Unlock()
		return
	}
	l.cleaned = true
	written := l.discoveryWritten
	instID := l.instanceID
	hf := l.holderLockFile
	l.holderLockFile = nil
	sf := l.serverLockFile
	l.serverLockFile = nil
	l.mu.Unlock()

	var rtLock *filelock.Lock
	// 仅在已写出发现文件后才需在 runtime.lock 内回收共享发现记录；
	// 启动阶段早退时启动器仍持有 runtime.lock，不等待该锁以免启动失败路径卡顿。
	if written && instID != "" && checkSharedPrivateRegularFile(l.runtimePath, "运行时互斥锁文件") == nil {
		lockCtx, cancel := context.WithTimeout(context.Background(), sharedCleanupLockTimeout)
		lk, err := filelock.AcquireExclusive(lockCtx, l.runtimePath)
		cancel()
		if err == nil {
			rtLock = lk
		}
	}

	if written && instID != "" {
		l.removeOwnDiscoveryLocked(instID)
	}
	if hf != nil {
		_ = filelock.Unlock(hf)
		_ = hf.Close()
	}
	if written {
		_ = os.Remove(l.holderPath)
	}
	if sf != nil {
		_ = filelock.Unlock(sf)
		_ = sf.Close()
	}
	if written {
		_ = os.Remove(l.serverPath)
	}

	if rtLock != nil {
		_ = rtLock.Close()
	}
}

func (l *sharedEphemeralLifecycle) removeOwnDiscoveryLocked(instanceID string) {
	if err := checkSharedPrivateRegularFile(l.discoveryPath, "发现文件"); err != nil {
		return
	}
	raw, err := os.ReadFile(l.discoveryPath)
	if err != nil {
		return
	}
	var rec sharedDiscoveryRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return
	}
	if rec.BackendInstanceID == instanceID && rec.HolderID == l.holderID {
		_ = os.Remove(l.discoveryPath)
	}
}

func checkSharedPrivateDir(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return errors.New("未登记共享后台私有目录不存在或不可读")
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("未登记共享后台私有目录必须是真实目录，不能是符号链接")
	}
	if !privatepath.Owned(path, info) {
		return errors.New("未登记共享后台私有目录所有者不符或权限过宽，要求仅当前用户可访问")
	}
	return nil
}

func checkSharedPrivateRegularFile(path, role string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return errors.New("未登记共享后台" + role + "不存在或不可读")
	}
	if !info.Mode().IsRegular() {
		return errors.New("未登记共享后台" + role + "必须是普通文件，不能是符号链接")
	}
	if !privatepath.Owned(path, info) {
		return errors.New("未登记共享后台" + role + "所有者不符或权限过宽，要求仅当前用户可读写")
	}
	return nil
}
