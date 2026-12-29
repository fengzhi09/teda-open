//go:build unix

package backend

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"teda/internal/goalbook"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

type syntheticSecretReceiver struct {
	t               *testing.T
	conn            *net.UnixConn
	br              *bufio.Reader
	writeMu         sync.Mutex
	sinkID          string
	receiverService string

	mu            sync.Mutex
	hello         TrustedSecretHello
	deliveries    []TrustedSecretDeliverMessage
	onDeliver     func(msg TrustedSecretDeliverMessage) (sendAck bool, ack TrustedSecretDeliverAck, closeBeforeAck bool)
	askRespCh     chan TrustedSecretAskResponse
	statRespCh    chan TrustedSecretStatusResponse
	confirmRespCh chan TrustedSecretConfirmResponse
	doneCh        chan struct{}
	closed        bool
}

func newSyntheticSecretReceiver(t *testing.T, conn *net.UnixConn, sinkID, receiverService string) *syntheticSecretReceiver {
	t.Helper()
	r := &syntheticSecretReceiver{
		t:               t,
		conn:            conn,
		br:              bufio.NewReaderSize(conn, maxTrustedSecretFrameBytes+1),
		sinkID:          sinkID,
		receiverService: receiverService,
		askRespCh:       make(chan TrustedSecretAskResponse, 8),
		statRespCh:      make(chan TrustedSecretStatusResponse, 8),
		confirmRespCh:   make(chan TrustedSecretConfirmResponse, 8),
		doneCh:          make(chan struct{}),
	}
	r.onDeliver = func(msg TrustedSecretDeliverMessage) (bool, TrustedSecretDeliverAck, bool) {
		return true, TrustedSecretDeliverAck{
			Type:       "deliver_secret_ack",
			DeliveryID: msg.DeliveryID,
			OK:         true,
			RefID:      "vault-ref-" + msg.QuestionID,
		}, false
	}
	return r
}

func (r *syntheticSecretReceiver) start() {
	go func() {
		defer close(r.doneCh)
		line, err := readBoundedLine(r.br)
		if err != nil {
			return
		}
		var hello TrustedSecretHello
		if err := decodeStrictTrustedJSON(line, &hello); err != nil {
			return
		}
		r.mu.Lock()
		r.hello = hello
		r.mu.Unlock()

		ack := TrustedSecretHelloAck{
			Type:            "hello_ack",
			Version:         TrustedSecretProtocolVersion,
			OK:              true,
			SinkID:          r.sinkID,
			ReceiverService: r.receiverService,
		}
		if err := r.send(ack); err != nil {
			return
		}

		for {
			line, err := readBoundedLine(r.br)
			if err != nil {
				return
			}
			if len(line) == 0 {
				continue
			}
			var hdr trustedSecretFrameHeader
			if err := json.Unmarshal(line, &hdr); err != nil {
				return
			}
			switch hdr.Type {
			case "ask_secret_result":
				var resp TrustedSecretAskResponse
				if err := decodeStrictTrustedJSON(line, &resp); err == nil {
					r.askRespCh <- resp
				}
			case "status_result":
				var resp TrustedSecretStatusResponse
				if err := decodeStrictTrustedJSON(line, &resp); err == nil {
					r.statRespCh <- resp
				}
			case "confirm_delivery_result":
				var resp TrustedSecretConfirmResponse
				if err := decodeStrictTrustedJSON(line, &resp); err == nil {
					r.confirmRespCh <- resp
				}
			case "deliver_secret":
				var msg TrustedSecretDeliverMessage
				if err := decodeStrictTrustedJSON(line, &msg); err != nil {
					return
				}
				r.mu.Lock()
				r.deliveries = append(r.deliveries, msg)
				cb := r.onDeliver
				r.mu.Unlock()
				if cb != nil {
					sendAck, ackMsg, closeConn := cb(msg)
					if closeConn {
						_ = r.conn.Close()
						return
					}
					if sendAck {
						_ = r.send(ackMsg)
					}
				}
			}
		}
	}()
}

func (r *syntheticSecretReceiver) send(v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	_, err = r.conn.Write(raw)
	return err
}

func (r *syntheticSecretReceiver) askSecret(req TrustedSecretAskRequest) TrustedSecretAskResponse {
	r.t.Helper()
	req.Type = "ask_secret"
	if err := r.send(req); err != nil {
		r.t.Fatalf("receiver send ask_secret: %v", err)
	}
	select {
	case resp := <-r.askRespCh:
		return resp
	case <-time.After(5 * time.Second):
		r.t.Fatal("timed out waiting for ask_secret_result")
		return TrustedSecretAskResponse{}
	}
}

func (r *syntheticSecretReceiver) getStatus(req TrustedSecretStatusRequest) TrustedSecretStatusResponse {
	r.t.Helper()
	req.Type = "get_status"
	if err := r.send(req); err != nil {
		r.t.Fatalf("receiver send get_status: %v", err)
	}
	select {
	case resp := <-r.statRespCh:
		return resp
	case <-time.After(5 * time.Second):
		r.t.Fatal("timed out waiting for status_result")
		return TrustedSecretStatusResponse{}
	}
}

func (r *syntheticSecretReceiver) confirmDelivery(req TrustedSecretConfirmRequest) TrustedSecretConfirmResponse {
	r.t.Helper()
	req.Type = "confirm_delivery"
	if err := r.send(req); err != nil {
		r.t.Fatalf("receiver send confirm_delivery: %v", err)
	}
	select {
	case resp := <-r.confirmRespCh:
		return resp
	case <-time.After(5 * time.Second):
		r.t.Fatal("timed out waiting for confirm_delivery_result")
		return TrustedSecretConfirmResponse{}
	}
}

func (r *syntheticSecretReceiver) receivedDeliveries() []TrustedSecretDeliverMessage {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]TrustedSecretDeliverMessage(nil), r.deliveries...)
}

func (r *syntheticSecretReceiver) close() {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.closed = true
	r.mu.Unlock()
	_ = r.conn.Close()
	<-r.doneCh
}

func makeUnixSocketPair(t *testing.T) (backendFD int, receiverConn *net.UnixConn) {
	t.Helper()
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		t.Fatalf("Socketpair: %v", err)
	}
	unix.CloseOnExec(fds[1])
	rf := os.NewFile(uintptr(fds[1]), "receiver-pair")
	rc, err := net.FileConn(rf)
	_ = rf.Close()
	if err != nil {
		_ = unix.Close(fds[0])
		t.Fatalf("FileConn receiver: %v", err)
	}
	return fds[0], rc.(*net.UnixConn)
}

func newPrivateUnixListener(t *testing.T) (string, *net.UnixListener) {
	t.Helper()
	// 保持路径短于 104 字节的 sun_path 限制。
	dir, err := os.MkdirTemp("", "teda-ts-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		_ = os.RemoveAll(dir)
		t.Fatalf("Chmod dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	sockPath := filepath.Join(dir, "r.sock")
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: sockPath, Net: "unix"})
	if err != nil {
		t.Fatalf("ListenUnix: %v", err)
	}
	if err := os.Chmod(sockPath, 0o600); err != nil {
		_ = ln.Close()
		t.Fatalf("Chmod sock: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	return sockPath, ln
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func startTrustedSecretTestBackend(
	t *testing.T,
	wsDir, stateDir string,
	tsCfg *TrustedSecretHostConfig,
	logBuf *lockedBuffer,
	boardOpts ...goalbook.Option,
) (*Service, *httptest.Server, *uiclient.Client) {
	t.Helper()
	const token = "trusted-secret-tok-1"
	var logger *slog.Logger
	if logBuf != nil {
		logger = slog.New(slog.NewTextHandler(logBuf, nil))
	} else {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	svc, err := New(Config{
		Workspace:     wsDir,
		Token:         token,
		StateDir:      stateDir,
		Logger:        logger,
		BoardOptions:  boardOpts,
		TrustedSecret: tsCfg,
	})
	if err != nil {
		t.Fatalf("backend.New with TrustedSecret: %v", err)
	}
	srv := httptest.NewServer(svc.Handler(HandlerOptions{}))
	cli, err := uiclient.New(uiclient.Config{
		URL:        srv.URL,
		Token:      token,
		InstanceID: svc.InstanceID(),
	})
	if err != nil {
		srv.Close()
		svc.Close()
		t.Fatalf("uiclient.New: %v", err)
	}
	t.Cleanup(func() {
		srv.Close()
		svc.Close()
	})
	return svc, srv, cli
}

func TestTrustedHostSecretPipePasswdAndAuthKeyEndToEnd(t *testing.T) {
	wsDir := t.TempDir()
	stateDir := t.TempDir()
	var logBuf lockedBuffer
	ctx := context.Background()

	// 1) 通过 socketpair FD 方式建立预连接本机私有管道。
	backendFD, receiverConn := makeUnixSocketPair(t)
	receiver := newSyntheticSecretReceiver(t, receiverConn, "local-vault-sink", "local-vault")
	receiver.start()
	t.Cleanup(receiver.close)

	_, _, cli := startTrustedSecretTestBackend(t, wsDir, stateDir, &TrustedSecretHostConfig{
		SinkID:          "local-vault-sink",
		ReceiverService: "local-vault",
		Transport:       TrustedSecretTransportFD,
		FD:              backendFD,
		AllowedKinds:    []goalbook.SecretKind{goalbook.SecretPasswd, goalbook.SecretAuthKey},
		MaxTTLSeconds:   300,
		DeliveryTimeout: 3 * time.Second,
	}, &logBuf)

	// Capabilities 应暴露脱敏状态且绝不暴露 sink_id。
	var caps uiprotocol.CapabilitiesOut
	if err := cli.Call(ctx, uiprotocol.FuncCapabilitiesGet, uiprotocol.CapabilitiesArgs{}, &caps); err != nil {
		t.Fatalf("capabilities: %v", err)
	}
	if caps.Board.TrustedSecretHost == nil || !caps.Board.TrustedSecretHost.Enabled || !caps.Board.TrustedSecretHost.Connected ||
		caps.Board.TrustedSecretHost.ReceiverService != "local-vault" {
		t.Fatalf("unexpected TrustedSecretHost capabilities: %+v", caps.Board.TrustedSecretHost)
	}
	rawCaps, _ := json.Marshal(caps)
	if strings.Contains(string(rawCaps), "local-vault-sink") {
		t.Fatalf("capabilities must not expose internal sink_id: %s", rawCaps)
	}

	// 创建已有议题与目标。
	topOut, err := cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		CommandID: "ts-top-1",
		Action:    uiprotocol.BoardActionCreateTopic,
		Title:     "受信凭据联调议题",
	})
	if err != nil {
		t.Fatalf("create topic: %v", err)
	}
	goalOut, err := cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		CommandID: "ts-goal-1",
		Action:    uiprotocol.BoardActionCreateGoal,
		TopicID:   topOut.Topics[0].ID,
		Title:     "受信凭据联调目标",
	})
	if err != nil {
		t.Fatalf("create goal: %v", err)
	}
	goalID := goalOut.Receipt.TargetID

	const (
		synthPasswd  = "SYNTH-PASSWD-PIPE-883311"
		synthAuthKey = "SYNTH-AUTHKEY-PIPE-994422"
	)

	// 2) 接收进程通过私有管道申请一次性 passwd -> 原生客户端填答 -> 接收进程实际收到并返回回执。
	ask1 := receiver.askSecret(TrustedSecretAskRequest{
		ID:         "req-ask-1",
		CommandID:  "cmd-ask-passwd",
		GoalID:     goalID,
		Kind:       string(goalbook.SecretPasswd),
		Prompt:     "请输入一次性本地合成密码",
		Purpose:    "本机受信通道密码交付验证",
		TTLSeconds: 180,
	})
	if !ask1.OK || ask1.QuestionID == "" {
		t.Fatalf("ask_secret passwd failed: %+v", ask1)
	}
	view1, err := cli.BoardGet(ctx, uiprotocol.BoardGetArgs{GoalID: goalID})
	if err != nil || len(view1.Goals) != 1 || view1.Goals[0].PendingQuestion == nil || view1.Goals[0].PendingQuestion.Secret == nil {
		t.Fatalf("board get pending passwd: %+v err=%v", view1, err)
	}
	pq1 := view1.Goals[0].PendingQuestion
	if pq1.Kind != "secret" || pq1.Secret.Kind != "passwd" || pq1.Secret.ReceiverService != "local-vault" {
		t.Fatalf("unexpected pending secret meta: %+v", pq1)
	}
	ans1, err := cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		CommandID:        "cmd-ans-passwd",
		Action:           uiprotocol.BoardActionAnswerQuestion,
		GoalID:           goalID,
		ExpectedRevision: view1.Goals[0].Revision,
		QuestionID:       pq1.ID,
		QuestionRevision: pq1.QuestionRevision,
		SecretValue:      synthPasswd,
	})
	if err != nil {
		t.Fatalf("answer passwd: %v", err)
	}
	st1 := receiver.getStatus(TrustedSecretStatusRequest{ID: "req-st-1", GoalID: goalID, QuestionID: pq1.ID})
	if !st1.OK || st1.Status != "answered" || st1.SecretOutcome != "provided" || st1.DeliveryID == "" || st1.SecretRef != "receipt:"+st1.DeliveryID {
		t.Fatalf("unexpected status after passwd delivery: %+v", st1)
	}

	// 3) 接收进程再通过同一管道申请一次性 auth-key -> 实际交付并读取回执。
	ask2 := receiver.askSecret(TrustedSecretAskRequest{
		ID:         "req-ask-2",
		CommandID:  "cmd-ask-authkey",
		GoalID:     goalID,
		Kind:       string(goalbook.SecretAuthKey),
		Prompt:     "请输入一次性本地合成 auth-key",
		Purpose:    "本机受信通道 auth-key 交付验证",
		TTLSeconds: 180,
	})
	if !ask2.OK || ask2.QuestionID == "" {
		t.Fatalf("ask_secret auth-key failed: %+v", ask2)
	}
	ans2, err := cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		CommandID:        "cmd-ans-authkey",
		Action:           uiprotocol.BoardActionAnswerQuestion,
		GoalID:           goalID,
		ExpectedRevision: ask2.GoalRevision,
		QuestionID:       ask2.QuestionID,
		QuestionRevision: ask2.QuestionRevision,
		SecretValue:      synthAuthKey,
	})
	if err != nil {
		t.Fatalf("answer auth-key: %v", err)
	}

	deliveries := receiver.receivedDeliveries()
	if len(deliveries) != 2 || deliveries[0].SecretValue != synthPasswd || deliveries[1].SecretValue != synthAuthKey {
		t.Fatalf("receiver deliveries mismatch: count=%d", len(deliveries))
	}
	if deliveries[0].Kind != "passwd" || deliveries[1].Kind != "auth-key" || deliveries[0].ReceiverService != "local-vault" {
		t.Fatalf("receiver delivery metadata mismatch: %+v %+v", deliveries[0].Kind, deliveries[1].Kind)
	}

	// 零明文泄漏检查：HTTP 响应、日志、状态目录全量检查。
	rawAns1, _ := json.Marshal(ans1)
	rawAns2, _ := json.Marshal(ans2)
	for _, secret := range []string{synthPasswd, synthAuthKey} {
		if strings.Contains(string(rawAns1), secret) || strings.Contains(string(rawAns2), secret) {
			t.Fatalf("HTTP response leaked synthetic secret")
		}
		if strings.Contains(logBuf.String(), secret) {
			t.Fatalf("backend logs leaked synthetic secret")
		}
	}
	assertDirContainsNoMarker(t, stateDir, synthPasswd, synthAuthKey)
}

func TestTrustedHostSecretSocketTransportWithConfigFile(t *testing.T) {
	wsDir := t.TempDir()
	stateDir := t.TempDir()
	ctx := context.Background()

	sockPath, ln := newPrivateUnixListener(t)
	receiverReady := make(chan *syntheticSecretReceiver, 1)
	go func() {
		conn, err := ln.AcceptUnix()
		if err != nil {
			return
		}
		r := newSyntheticSecretReceiver(t, conn, "sock-vault-sink", "sock-vault")
		r.start()
		receiverReady <- r
	}()

	cfgDir := t.TempDir()
	cfgPath := filepath.Join(cfgDir, "trusted-secret.json")
	cfgPayload := map[string]any{
		"version":             1,
		"sink_id":             "sock-vault-sink",
		"receiver_service":    "sock-vault",
		"transport":           "socket",
		"socket_path":         sockPath,
		"peer_pid":            os.Getpid(),
		"allowed_kinds":       []string{"auth-key"},
		"max_ttl_seconds":     120,
		"delivery_timeout_ms": 2000,
	}
	rawCfg, _ := json.Marshal(cfgPayload)
	if err := os.WriteFile(cfgPath, rawCfg, 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	tsCfg, err := LoadTrustedSecretHostConfig(cfgPath, 0)
	if err != nil {
		t.Fatalf("LoadTrustedSecretHostConfig: %v", err)
	}
	var logBuf lockedBuffer
	_, _, cli := startTrustedSecretTestBackend(t, wsDir, stateDir, tsCfg, &logBuf)

	var receiver *syntheticSecretReceiver
	select {
	case receiver = <-receiverReady:
		t.Cleanup(receiver.close)
	case <-time.After(5 * time.Second):
		t.Fatal("receiver did not accept connection")
	}

	topOut, err := cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		CommandID: "sock-top",
		Action:    uiprotocol.BoardActionCreateTopic,
		Title:     "本地套接字议题",
	})
	if err != nil {
		t.Fatalf("create topic: %v", err)
	}
	goalOut, err := cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		CommandID: "sock-goal",
		Action:    uiprotocol.BoardActionCreateGoal,
		TopicID:   topOut.Topics[0].ID,
		Title:     "本地套接字目标",
	})
	if err != nil {
		t.Fatalf("create goal: %v", err)
	}
	goalID := goalOut.Receipt.TargetID

	// passwd 不在 allowed_kinds 中应被拒绝。
	denied := receiver.askSecret(TrustedSecretAskRequest{
		ID:         "req-denied-kind",
		GoalID:     goalID,
		Kind:       string(goalbook.SecretPasswd),
		Prompt:     "不应允许 passwd",
		Purpose:    "越界测试",
		TTLSeconds: 60,
	})
	if denied.OK || denied.ErrorCode != uiprotocol.CodeAccessDenied {
		t.Fatalf("disallowed kind must be denied, got %+v", denied)
	}

	// auth-key 允许并实际交付。
	const synthKey = "SYNTH-SOCK-AUTHKEY-775533"
	ask := receiver.askSecret(TrustedSecretAskRequest{
		ID:         "req-sock-ok",
		CommandID:  "cmd-sock-ask",
		GoalID:     goalID,
		Kind:       string(goalbook.SecretAuthKey),
		Prompt:     "请输入套接字接收方 auth-key",
		Purpose:    "验证本地 0600 套接字交付",
		TTLSeconds: 60,
	})
	if !ask.OK {
		t.Fatalf("ask_secret auth-key failed: %+v", ask)
	}
	if _, err := cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		CommandID:        "cmd-sock-ans",
		Action:           uiprotocol.BoardActionAnswerQuestion,
		GoalID:           goalID,
		ExpectedRevision: ask.GoalRevision,
		QuestionID:       ask.QuestionID,
		QuestionRevision: ask.QuestionRevision,
		SecretValue:      synthKey,
	}); err != nil {
		t.Fatalf("answer auth-key: %v", err)
	}

	got := receiver.receivedDeliveries()
	if len(got) != 1 || got[0].SecretValue != synthKey {
		t.Fatalf("expected 1 delivery with synthetic key, got %d", len(got))
	}
	assertDirContainsNoMarker(t, stateDir, synthKey)
	if strings.Contains(logBuf.String(), synthKey) {
		t.Fatalf("logs leaked synthetic secret")
	}
}

func TestTrustedHostSecretDropAckRestartNoDuplicateAndReconcile(t *testing.T) {
	wsDir := t.TempDir()
	stateDir := t.TempDir()
	ctx := context.Background()
	var logBuf lockedBuffer

	const (
		synthLost   = "SYNTH-LOST-ACK-KEY-112233"
		synthResend = "SYNTH-RESEND-FORBIDDEN-445566"
		synthNext   = "SYNTH-NEXT-DELIVERY-778899"
	)

	// 1. 首次启动：接收方收值但故意丢回执（不发 deliver_secret_ack）。
	fd1, rc1 := makeUnixSocketPair(t)
	r1 := newSyntheticSecretReceiver(t, rc1, "qa-vault-sink", "qa-vault")
	r1.onDeliver = func(msg TrustedSecretDeliverMessage) (bool, TrustedSecretDeliverAck, bool) {
		return false, TrustedSecretDeliverAck{}, false
	}
	r1.start()

	svc1, srv1, cli1 := startTrustedSecretTestBackend(t, wsDir, stateDir, &TrustedSecretHostConfig{
		SinkID:          "qa-vault-sink",
		ReceiverService: "qa-vault",
		Transport:       TrustedSecretTransportFD,
		FD:              fd1,
		DeliveryTimeout: 250 * time.Millisecond,
	}, &logBuf)

	topOut, err := cli1.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		CommandID: "drop-top", Action: uiprotocol.BoardActionCreateTopic, Title: "丢回执重启验证",
	})
	if err != nil {
		t.Fatalf("create topic: %v", err)
	}
	goalOut, err := cli1.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		CommandID: "drop-goal", Action: uiprotocol.BoardActionCreateGoal, TopicID: topOut.Topics[0].ID, Title: "跨重启防重发",
	})
	if err != nil {
		t.Fatalf("create goal: %v", err)
	}
	goalID := goalOut.Receipt.TargetID

	ask1 := r1.askSecret(TrustedSecretAskRequest{
		ID: "req-drop-1", CommandID: "cmd-drop-ask-1", GoalID: goalID,
		Kind: string(goalbook.SecretAuthKey), Prompt: "请输入测试 auth-key", Purpose: "验证丢回执", TTLSeconds: 120,
	})
	if !ask1.OK {
		t.Fatalf("ask1 failed: %+v", ask1)
	}

	_, err = cli1.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		CommandID:        "cmd-drop-ans-1",
		Action:           uiprotocol.BoardActionAnswerQuestion,
		GoalID:           goalID,
		ExpectedRevision: ask1.GoalRevision,
		QuestionID:       ask1.QuestionID,
		QuestionRevision: ask1.QuestionRevision,
		SecretValue:      synthLost,
	})
	if err == nil {
		t.Fatal("dropped ack must return error")
	}
	var uerr *uiclient.Error
	if !errors.As(err, &uerr) || uerr.Code != uiprotocol.CodeSecretDeliveryUncertain {
		t.Fatalf("dropped ack must map to CodeSecretDeliveryUncertain (not Timeout), got %v", err)
	}
	if !strings.Contains(uerr.Message, "凭据交付回执未确认") || strings.Contains(uerr.Message, synthLost) {
		t.Fatalf("unexpected client message: %q", uerr.Message)
	}

	// 管道在丢回执超时后必须断开且只收到过 1 次交付。
	select {
	case <-r1.doneCh:
	case <-time.After(3 * time.Second):
		t.Fatal("private pipe must be closed after dropped ack timeout")
	}
	dlvs1 := r1.receivedDeliveries()
	if len(dlvs1) != 1 || dlvs1[0].SecretValue != synthLost {
		t.Fatalf("expected exactly 1 delivery before restart, got %d", len(dlvs1))
	}
	lostDeliveryID := dlvs1[0].DeliveryID

	// board.get 必须明确投影 delivery_state=uncertain 与 delivery_id。
	view1, err := cli1.BoardGet(ctx, uiprotocol.BoardGetArgs{GoalID: goalID})
	if err != nil || len(view1.Goals) != 1 || view1.Goals[0].PendingQuestion == nil || view1.Goals[0].PendingQuestion.Secret == nil {
		t.Fatalf("board.get after drop ack: %+v err=%v", view1, err)
	}
	secMeta := view1.Goals[0].PendingQuestion.Secret
	if secMeta.DeliveryState != uiprotocol.SecretDeliveryStateUncertain || secMeta.DeliveryID != lostDeliveryID {
		t.Fatalf("board.get must project uncertain delivery state & delivery_id, got %+v", secMeta)
	}

	// 关闭原服务与原接收方，模拟重启后台并重建同名私有接收管道（无新提问）。
	srv1.Close()
	svc1.Close()
	r1.close()

	fd2, rc2 := makeUnixSocketPair(t)
	r2 := newSyntheticSecretReceiver(t, rc2, "qa-vault-sink", "qa-vault")
	r2.start()
	t.Cleanup(r2.close)

	_, _, cli2 := startTrustedSecretTestBackend(t, wsDir, stateDir, &TrustedSecretHostConfig{
		SinkID:          "qa-vault-sink",
		ReceiverService: "qa-vault",
		Transport:       TrustedSecretTransportFD,
		FD:              fd2,
		DeliveryTimeout: 2 * time.Second,
	}, &logBuf)

	// 重启后 board.get 与 get_status 都必须持久保留 uncertain 态及原 delivery_id。
	view2, err := cli2.BoardGet(ctx, uiprotocol.BoardGetArgs{GoalID: goalID})
	if err != nil || view2.Goals[0].PendingQuestion == nil || view2.Goals[0].PendingQuestion.Secret == nil ||
		view2.Goals[0].PendingQuestion.Secret.DeliveryState != uiprotocol.SecretDeliveryStateUncertain ||
		view2.Goals[0].PendingQuestion.Secret.DeliveryID != lostDeliveryID {
		t.Fatalf("restarted board.get lost uncertain state: %+v err=%v", view2, err)
	}
	stAfterRestart := r2.getStatus(TrustedSecretStatusRequest{ID: "st-after-restart", GoalID: goalID, QuestionID: ask1.QuestionID})
	if !stAfterRestart.OK || stAfterRestart.Status != "pending" ||
		stAfterRestart.DeliveryState != uiprotocol.SecretDeliveryStateUncertain || stAfterRestart.DeliveryID != lostDeliveryID {
		t.Fatalf("restarted get_status mismatch: %+v", stAfterRestart)
	}

	// 即使重启并重连管道，对同一题二次提交凭据必须被持久去重拒绝，绝不再向接收方发帧。
	_, err = cli2.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		CommandID:        "cmd-drop-ans-after-restart",
		Action:           uiprotocol.BoardActionAnswerQuestion,
		GoalID:           goalID,
		ExpectedRevision: view2.Goals[0].Revision,
		QuestionID:       ask1.QuestionID,
		QuestionRevision: view2.Goals[0].PendingQuestion.QuestionRevision,
		SecretValue:      synthResend,
	})
	if !errors.As(err, &uerr) || uerr.Code != uiprotocol.CodeSecretDeliveryUncertain {
		t.Fatalf("re-submitting same uncertain question after restart must fail with CodeSecretDeliveryUncertain, got %v", err)
	}
	if len(r2.receivedDeliveries()) != 0 {
		t.Fatalf("restarted receiver must NOT receive duplicate delivery, got %d", len(r2.receivedDeliveries()))
	}

	// 错 delivery_id 的 confirm_delivery 必须被拒绝。
	badConfirm := r2.confirmDelivery(TrustedSecretConfirmRequest{
		ID: "cfm-bad", GoalID: goalID, QuestionID: ask1.QuestionID, DeliveryID: "dlv_wrong_id", Received: true, RefID: "ref-bad",
	})
	if badConfirm.OK || badConfirm.ErrorCode != uiprotocol.CodeConflict {
		t.Fatalf("wrong delivery_id confirm must fail with Conflict, got %+v", badConfirm)
	}

	// 受信接收方核实真实已接收后通过 confirm_delivery 安全结束本题。
	goodConfirm := r2.confirmDelivery(TrustedSecretConfirmRequest{
		ID: "cfm-ok", CommandID: "cmd-cfm-ok", GoalID: goalID, QuestionID: ask1.QuestionID,
		DeliveryID: lostDeliveryID, Received: true, RefID: "reconciled-vault-ref-1",
	})
	if !goodConfirm.OK || goodConfirm.Status != "answered" || goodConfirm.SecretOutcome != "provided" ||
		goodConfirm.DeliveryState != "delivered" || goodConfirm.SecretRef != "receipt:"+lostDeliveryID {
		t.Fatalf("confirm_delivery failed: %+v", goodConfirm)
	}

	// 结束后目标解除阻塞，允许另行发起新凭据提问并正常交付。
	viewResolved, err := cli2.BoardGet(ctx, uiprotocol.BoardGetArgs{GoalID: goalID})
	if err != nil || viewResolved.Goals[0].PendingQuestion != nil {
		t.Fatalf("resolved goal must clear pending question: %+v err=%v", viewResolved, err)
	}
	ask2 := r2.askSecret(TrustedSecretAskRequest{
		ID: "req-next-2", CommandID: "cmd-next-ask-2", GoalID: goalID,
		Kind: string(goalbook.SecretPasswd), Prompt: "请输入新密码", Purpose: "安全结束后另行发起", TTLSeconds: 120,
	})
	if !ask2.OK {
		t.Fatalf("new ask_secret after safe resolution must succeed: %+v", ask2)
	}
	if _, err := cli2.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		CommandID:        "cmd-next-ans-2",
		Action:           uiprotocol.BoardActionAnswerQuestion,
		GoalID:           goalID,
		ExpectedRevision: ask2.GoalRevision,
		QuestionID:       ask2.QuestionID,
		QuestionRevision: ask2.QuestionRevision,
		SecretValue:      synthNext,
	}); err != nil {
		t.Fatalf("answer new question after resolution: %v", err)
	}
	dlvs2 := r2.receivedDeliveries()
	if len(dlvs2) != 1 || dlvs2[0].SecretValue != synthNext {
		t.Fatalf("expected exactly 1 delivery on new question, got %d", len(dlvs2))
	}

	assertDirContainsNoMarker(t, stateDir, synthLost, synthResend, synthNext)
	for _, m := range []string{synthLost, synthResend, synthNext} {
		if strings.Contains(logBuf.String(), m) {
			t.Fatalf("backend logs leaked secret marker")
		}
	}
}
