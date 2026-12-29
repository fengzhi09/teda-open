//go:build !linux

package desktop

import (
	"context"
	"fmt"
	"runtime"

	"teda/internal/interaction"
)

// CurrentPlatformInfo 如实报告非 Linux 平台不支持本机原生桌面操作，绝不宣称已支持 macOS/Windows。
func CurrentPlatformInfo() PlatformInfo {
	reason := fmt.Sprintf("当前平台 %s/%s 不受支持，仅实现 Linux X11/AT-SPI（首验 %s）", runtime.GOOS, runtime.GOARCH, ValidatedPlatform)
	return PlatformInfo{
		GOOS:              runtime.GOOS,
		GOARCH:            runtime.GOARCH,
		ValidatedPlatform: ValidatedPlatform,
		Supported:         false,
		BackendKind:       "unsupported",
		Limitations: []string{
			"未实现 macOS 或 Windows 原生桌面驱动",
			"当前平台仅支持跨编译与合成后端单元测试",
		},
		Reason: reason,
	}
}

func newPlatformBackend(_ Config) (Backend, error) {
	return &unsupportedPlatformBackend{info: CurrentPlatformInfo()}, nil
}

type unsupportedPlatformBackend struct {
	info PlatformInfo
}

func (u *unsupportedPlatformBackend) err() error {
	return fmt.Errorf("%w: %s", interaction.ErrDriverUnavailable, u.info.Reason)
}

func (u *unsupportedPlatformBackend) Probe(_ context.Context) (SessionInfo, error) {
	return SessionInfo{
		Available:   false,
		SessionType: "unsupported",
		Reason:      u.info.Reason,
	}, u.err()
}

func (u *unsupportedPlatformBackend) InspectWindow(_ context.Context, _ InspectWindowRequest) (WindowSnapshot, error) {
	return WindowSnapshot{}, u.err()
}

func (u *unsupportedPlatformBackend) CaptureWindow(_ context.Context, _ CaptureWindowRequest) (CapturedImage, error) {
	return CapturedImage{}, u.err()
}

func (u *unsupportedPlatformBackend) FocusWindow(_ context.Context, _ FocusWindowRequest) (WindowSnapshot, error) {
	return WindowSnapshot{}, u.err()
}

func (u *unsupportedPlatformBackend) ClickControl(_ context.Context, _ ClickControlRequest) (BackendActionResult, error) {
	return BackendActionResult{NotApplied: true}, u.err()
}

func (u *unsupportedPlatformBackend) InputText(_ context.Context, _ InputTextRequest) (BackendActionResult, error) {
	return BackendActionResult{NotApplied: true}, u.err()
}

func (u *unsupportedPlatformBackend) AbortInFlight() error { return nil }
func (u *unsupportedPlatformBackend) Close() error         { return nil }
