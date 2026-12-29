package uiclient

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"teda/internal/uiprotocol"
)

// switchingBackend 模拟后台重启：instance 原子切换，之后所有响应都带新实例。
type switchingBackend struct {
	instance  atomic.Value
	sawPinned atomic.Int32
}

func (b *switchingBackend) set(instance string) { b.instance.Store(instance) }

func (b *switchingBackend) success(w http.ResponseWriter, r *http.Request) {
	var req uiprotocol.Request
	_ = uiprotocol.DecodeStrict(readBody(r), &req)
	var common struct {
		RequestID        string `json:"request_id"`
		ExpectedInstance string `json:"expected_backend_instance_id"`
	}
	_ = json.Unmarshal(req.FuncArgs, &common)
	if common.ExpectedInstance == "old-instance" {
		b.sawPinned.Add(1)
	}
	writeJSON(w, http.StatusOK, uiprotocol.CapabilitiesOut{Base: uiprotocol.Base{
		APIVersion: "1", RequestID: common.RequestID, InstanceID: b.instance.Load().(string)}, WorkspaceLabel: "ws"})
}

func (b *switchingBackend) problem(w http.ResponseWriter, r *http.Request) {
	var req uiprotocol.Request
	_ = uiprotocol.DecodeStrict(readBody(r), &req)
	var common struct {
		RequestID        string `json:"request_id"`
		ExpectedInstance string `json:"expected_backend_instance_id"`
	}
	_ = json.Unmarshal(req.FuncArgs, &common)
	if common.ExpectedInstance == oldInstance {
		b.sawPinned.Add(1)
	}
	writeJSON(w, http.StatusConflict, uiprotocol.ErrorResponse{APIVersion: "1", RequestID: common.RequestID, InstanceID: b.instance.Load().(string),
		Error: uiprotocol.Problem{Code: uiprotocol.CodeRevisionMismatch, Message: "外部正文 " + token + " " + newInstance, Retryable: true}})
}

const (
	oldInstance = "old-instance"
	newInstance = "restarted-instance-7f3a"
)

func pinnedClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	return newClient(t, handler, func(c *Config) { c.InstanceID = oldInstance })
}

func assertBackendChanged(t *testing.T, err error, client *Client, status int, leaked ...string) {
	t.Helper()
	assertCode(t, err, uiprotocol.CodeBackendChanged, status)
	uerr := err.(*Error)
	if uerr.Status != status || uerr.Retryable || uerr.Message != backendChangedMessage {
		t.Fatalf("BackendChanged 的状态、可重试标记或说明不符：%+v", uerr)
	}
	text := err.Error() + uerr.Message
	for _, secret := range append([]string{newInstance, token, "127.0.0.1", "http://", "外部正文"}, leaked...) {
		if strings.Contains(text, secret) {
			t.Fatalf("错误文本带出了外部内容 %q：%v", secret, err)
		}
	}
	if client.InstanceID() != oldInstance {
		t.Fatalf("客户端固定实例被改写：%q", client.InstanceID())
	}
}

func TestFixedInstanceRejectsRestartedBackendOnSuccessPath(t *testing.T) {
	backend := &switchingBackend{}
	backend.set(oldInstance)
	client := pinnedClient(t, backend.success)
	ctx := context.Background()

	var before uiprotocol.CapabilitiesOut
	if err := client.Call(ctx, uiprotocol.FuncCapabilitiesGet, nil, &before); err != nil || before.InstanceID != oldInstance {
		t.Fatalf("同实例请求应成功：%+v %v", before.Base, err)
	}

	backend.set(newInstance)
	var out uiprotocol.CapabilitiesOut
	assertBackendChanged(t, client.Call(ctx, uiprotocol.FuncCapabilitiesGet, nil, &out), client, http.StatusOK)
	if out.InstanceID != "" || out.WorkspaceLabel != "" {
		t.Fatalf("新实例的成功数据被采纳：%+v", out.Base)
	}

	out, err := assertRequestStillPinnedAndRecovers(t, backend, client, http.StatusOK)
	if err != nil || out.InstanceID != oldInstance {
		t.Fatalf("原实例恢复后应成功：%+v %v", out.Base, err)
	}
}

func TestFixedInstanceRejectsRestartedBackendOnProblemPath(t *testing.T) {
	backend := &switchingBackend{}
	backend.set(oldInstance)
	client := pinnedClient(t, backend.problem)
	ctx := context.Background()

	assertCode(t, client.Call(ctx, uiprotocol.FuncCapabilitiesGet, nil, &uiprotocol.CapabilitiesOut{}), uiprotocol.CodeRevisionMismatch, http.StatusConflict)

	backend.set(newInstance)
	var out uiprotocol.CapabilitiesOut
	// 新实例给出的 RevisionMismatch、Retryable 与外部 message 都不采纳，只报告实例已变化。
	assertBackendChanged(t, client.Call(ctx, uiprotocol.FuncCapabilitiesGet, nil, &out), client, http.StatusConflict, uiprotocol.CodeRevisionMismatch)

	_, err := assertRequestStillPinnedAndRecovers(t, backend, client, http.StatusConflict)
	assertCode(t, err, uiprotocol.CodeRevisionMismatch, http.StatusConflict)
}

func assertRequestStillPinnedAndRecovers(t *testing.T, backend *switchingBackend, client *Client, status int) (uiprotocol.CapabilitiesOut, error) {
	t.Helper()
	ctx := context.Background()
	args := uiprotocol.TasksSubmitArgs{ExpectedBackendInstanceID: oldInstance}
	backend.sawPinned.Store(0)
	// 客户端仍按旧实例工作：拒绝新实例，且入参里的固定值不被改写。
	var out uiprotocol.CapabilitiesOut
	assertBackendChanged(t, client.Call(ctx, uiprotocol.FuncCapabilitiesGet, &args, &out), client, status)
	if args.ExpectedBackendInstanceID != oldInstance || backend.sawPinned.Load() != 1 {
		t.Fatalf("固定值被改写：%q %d", args.ExpectedBackendInstanceID, backend.sawPinned.Load())
	}

	// 后台换回原实例后，同一客户端无需改动即可正常校验。
	backend.set(oldInstance)
	err := client.Call(ctx, uiprotocol.FuncCapabilitiesGet, &args, &out)
	return out, err
}

func TestBackendChangedIsDistinctTypeCheckedError(t *testing.T) {
	backend := &switchingBackend{}
	backend.set(newInstance)
	client := pinnedClient(t, backend.success)
	err := client.Call(context.Background(), uiprotocol.FuncCapabilitiesGet, nil, &uiprotocol.CapabilitiesOut{})
	var uerr *Error
	if !errors.As(err, &uerr) || uerr.Code == CodeProtocol {
		t.Fatalf("实例不符没有形成独立稳定分类：%v", err)
	}
}
