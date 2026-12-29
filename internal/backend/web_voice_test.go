package backend

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"teda/internal/uiprotocol"
	"teda/internal/voice"
)

func TestWebVoiceScopeAndLimits(t *testing.T) {
	var calls atomic.Int32
	var size atomic.Int32
	s := newWebTestServer(t, func(o *webRuntimeOptions) {
		o.transcribeVoice = func(ctx context.Context, pcm []byte) (string, error) {
			calls.Add(1)
			size.Store(int32(len(pcm)))
			deadline, ok := ctx.Deadline()
			if !ok || time.Until(deadline) > webVoiceTimeout || !bytes.Equal(pcm[:2], []byte{1, 2}) {
				return "", errors.New("unexpected PCM or deadline")
			}
			return " 确认语音草稿 \n ", nil
		}
	})
	s.open()
	cookie, session, _, _ := s.session(nil)
	workspace := s.svc.boardWorkspaceID()
	headers := http.Header{
		"Content-Type": {"application/json"}, "Origin": {s.origin}, "Sec-Fetch-Site": {"same-origin"},
		"Cookie": {cookie.String()}, http.CanonicalHeaderKey(WebCSRFHeader): {session.CSRF},
	}
	body := encodeTestWebVoice(t, session.InstanceID, workspace, "AQI=")
	check := func(path, payload, host string, edit func(http.Header), status int, code string) {
		t.Helper()
		h := headers.Clone()
		if edit != nil {
			edit(h)
		}
		resp, raw := s.do(http.MethodPost, path, payload, h, host)
		if resp.StatusCode != status || decodeProblemCode(t, raw).Error.Code != code {
			t.Fatalf("status=%d, want=%d code=%s: %s", resp.StatusCode, status, code, raw)
		}
	}

	for _, test := range []struct {
		name, host, path string
		edit             func(http.Header)
		status           int
		code             string
	}{
		{"other host", "external.invalid", uiprotocol.WebVoicePath, nil, 403, uiprotocol.CodeAccessDenied},
		{"cross origin", "", uiprotocol.WebVoicePath, func(h http.Header) { h.Set("Origin", "https://external.invalid") }, 403, uiprotocol.CodeAccessDenied},
		{"cross site", "", uiprotocol.WebVoicePath, func(h http.Header) { h.Set("Sec-Fetch-Site", "same-site") }, 403, uiprotocol.CodeAccessDenied},
		{"no cookie", "", uiprotocol.WebVoicePath, func(h http.Header) { h.Del("Cookie") }, 401, uiprotocol.CodeUnauthenticated},
		{"no csrf", "", uiprotocol.WebVoicePath, func(h http.Header) { h.Del(WebCSRFHeader) }, 403, uiprotocol.CodeAccessDenied},
		{"duplicate csrf", "", uiprotocol.WebVoicePath, func(h http.Header) { h.Add(WebCSRFHeader, session.CSRF) }, 403, uiprotocol.CodeAccessDenied},
		{"bad csrf", "", uiprotocol.WebVoicePath, func(h http.Header) { h.Set(WebCSRFHeader, "different") }, 403, uiprotocol.CodeAccessDenied},
		{"non JSON", "", uiprotocol.WebVoicePath, func(h http.Header) { h.Set("Content-Type", "application/octet-stream") }, 415, uiprotocol.CodeInvalidArgument},
		{"query", "", uiprotocol.WebVoicePath + "?workspace=other", nil, 400, uiprotocol.CodeInvalidArgument},
		{"empty query", "", uiprotocol.WebVoicePath + "?", nil, 400, uiprotocol.CodeInvalidArgument},
		{"escaped path", "", "/web/%76oice", nil, 400, uiprotocol.CodeInvalidArgument},
	} {
		t.Run(test.name, func(t *testing.T) { check(test.path, body, test.host, test.edit, test.status, test.code) })
	}
	check(uiprotocol.WebVoicePath, encodeTestWebVoice(t, session.InstanceID, "other", "AQI="), "", nil, 403, uiprotocol.CodeAccessDenied)
	check(uiprotocol.WebVoicePath, encodeTestWebVoice(t, "other", workspace, "AQI="), "", nil, 409, uiprotocol.CodeBackendChanged)
	for _, unexpected := range []string{`"model_path":"/private/model"`, `"func_name":"ui.board.apply"`, `"instance_id":"other"`, `"pcm_base64":"AQI="`} {
		check(uiprotocol.WebVoicePath, body[:len(body)-1]+","+unexpected+"}", "", nil, 400, uiprotocol.CodeInvalidArgument)
	}
	for _, pcm := range []string{"", "AQ==", "AQI", "ARJ=", "AQI=\n", "AQI-", strings.Repeat("AAAA", uiprotocol.WebVoiceMaxPCMBytes/3+1)} {
		check(uiprotocol.WebVoicePath, encodeTestWebVoice(t, session.InstanceID, workspace, pcm), "", nil, 400, uiprotocol.CodeInvalidArgument)
	}
	check(uiprotocol.WebVoicePath, strings.Repeat(" ", uiprotocol.WebVoiceMaxBodyBytes+1), "", nil, 413, uiprotocol.CodeBudgetExceeded)
	check("/web/api", strings.Repeat(" ", MaxBodyBytes+1), "", nil, 413, uiprotocol.CodeBudgetExceeded)
	if calls.Load() != 0 {
		t.Fatalf("model invoked by invalid requests %d times", calls.Load())
	}
	for _, n := range []int{2, uiprotocol.WebVoiceMaxPCMBytes} {
		pcm := make([]byte, n)
		copy(pcm, []byte{1, 2})
		resp, raw := s.do(http.MethodPost, uiprotocol.WebVoicePath,
			encodeTestWebVoice(t, session.InstanceID, workspace, base64.StdEncoding.EncodeToString(pcm)), headers, "")
		assertWebNoCacheHeaders(t, resp)
		var voice uiprotocol.WebVoiceResponse
		if resp.StatusCode != http.StatusOK || uiprotocol.DecodeStrict(raw, &voice) != nil || voice.InstanceID != session.InstanceID ||
			voice.WorkspaceID != workspace || voice.Text != "确认语音草稿" || int(size.Load()) != n {
			t.Fatalf("valid PCM (%d bytes): status=%d %s", n, resp.StatusCode, raw)
		}
	}
	if calls.Load() != 2 {
		t.Fatalf("model calls = %d", calls.Load())
	}
}

func TestWebVoiceModelErrors(t *testing.T) {
	for _, test := range []struct {
		name, result string
		err          error
		status       int
		code         string
	}{
		{"unavailable", "", voice.ErrUnavailable, 503, uiprotocol.CodeCapabilityUnavailable},
		{"busy", "", voice.ErrBusy, 429, uiprotocol.CodeRateLimited},
		{"no speech", "", voice.ErrNoSpeech, 422, uiprotocol.CodeInvalidArgument},
		{"blank", " \n", nil, 422, uiprotocol.CodeInvalidArgument},
		{"invalid PCM", "", voice.ErrInvalidAudio, 400, uiprotocol.CodeInvalidArgument},
		{"timeout", "", context.DeadlineExceeded, 504, uiprotocol.CodeTimeout},
		{"canceled", "", context.Canceled, 408, uiprotocol.CodeCanceled},
		{"invalid result", string([]byte{0xff}), nil, 500, uiprotocol.CodeInternal},
		{"private failure", "", errors.New("/private/test-path api-key-123"), 500, uiprotocol.CodeInternal},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := newWebTestServer(t, func(o *webRuntimeOptions) {
				o.transcribeVoice = func(context.Context, []byte) (string, error) { return test.result, test.err }
			})
			s.open()
			cookie, session, _, _ := s.session(nil)
			resp, raw := s.do(http.MethodPost, uiprotocol.WebVoicePath, encodeTestWebVoice(t, session.InstanceID, s.svc.boardWorkspaceID(), "AQI="), http.Header{
				"Content-Type": {"application/json"}, "Origin": {s.origin}, "Cookie": {cookie.String()}, WebCSRFHeader: {session.CSRF},
			}, "")
			if resp.StatusCode != test.status || decodeProblemCode(t, raw).Error.Code != test.code ||
				strings.Contains(string(raw), "AQI=") || strings.Contains(string(raw), "/private/test-path") || strings.Contains(string(raw), "api-key-123") {
				t.Fatalf("status=%d, want=%d code=%s: %s", resp.StatusCode, test.status, test.code, raw)
			}
		})
	}
}

func TestWebVoiceBusyAndRevokedDuringTranscription(t *testing.T) {
	started, finish := make(chan struct{}), make(chan struct{})
	s := newWebTestServer(t, func(o *webRuntimeOptions) {
		o.transcribeVoice = func(ctx context.Context, _ []byte) (string, error) {
			close(started)
			select {
			case <-finish:
				return "仅有效的工程会话才能收到", nil
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
	})
	s.open()
	cookie, session, _, _ := s.session(nil)
	headers := http.Header{
		"Content-Type": {"application/json"}, "Origin": {s.origin}, "Cookie": {cookie.String()}, WebCSRFHeader: {session.CSRF},
	}
	body := encodeTestWebVoice(t, session.InstanceID, s.svc.boardWorkspaceID(), "AQI=")
	type result struct {
		status int
		body   string
	}
	done := make(chan result, 1)
	go func() {
		resp, raw := s.do(http.MethodPost, uiprotocol.WebVoicePath, body, headers, "")
		done <- result{resp.StatusCode, string(raw)}
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("transcription did not start")
	}
	resp, raw := s.do(http.MethodPost, uiprotocol.WebVoicePath, body, headers, "")
	if resp.StatusCode != http.StatusTooManyRequests || decodeProblemCode(t, raw).Error.Code != uiprotocol.CodeRateLimited {
		t.Fatalf("busy: status=%d body=%s", resp.StatusCode, raw)
	}
	resp, raw = s.callWebAPI(cookie, session.CSRF, "ui.capabilities.get", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("voice blocks other APIs: status=%d body=%s", resp.StatusCode, raw)
	}
	resp, raw = s.do(http.MethodPost, "/web/logout", "{}", headers, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("logout: status=%d body=%s", resp.StatusCode, raw)
	}
	close(finish)
	out := <-done
	if out.status != http.StatusConflict || strings.Contains(out.body, "仅有效的工程会话才能收到") {
		t.Fatalf("revoked session received transcription: %+v", out)
	}
}

func encodeTestWebVoice(t *testing.T, instance, workspace, pcm string) string {
	t.Helper()
	raw, err := json.Marshal(uiprotocol.WebVoiceRequest{InstanceID: instance, WorkspaceID: workspace, PCMBase64: pcm})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}
