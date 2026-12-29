package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"teda/internal/backend"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

const projectGoalTestToken = "fixture-native-project-token>"

type projectGoalTestBrowser struct {
	*http.Client
	origin string
}

func (b projectGoalTestBrowser) post(ctx context.Context, project webProjectInfo, action, csrf, accept string, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.origin+webProjectsPath+project.ID+action, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Origin", b.origin)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(backend.WebCSRFHeader, csrf)
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	return b.Do(req)
}

func bindProjectGoalTestBackend(t *testing.T, project webProjectInfo, api http.HandlerFunc) webProjectBinding {
	t.Helper()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case uiprotocol.ProjectWebBindingPath:
			nonce := r.Header.Get(uiprotocol.ProjectWebNonceHeader)
			if r.Header.Get(uiprotocol.ProjectWebProofHeader) != uiprotocol.ProjectWebProof(projectGoalTestToken, "connect", nonce, project.InstanceID, project.WorkspaceID) {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			w.Header().Set(uiprotocol.ProjectWebProofHeader, uiprotocol.ProjectWebProof(projectGoalTestToken, "accept", nonce, project.InstanceID, project.WorkspaceID))
			w.WriteHeader(http.StatusNoContent)
		case "/internal/web/session":
			http.SetCookie(w, &http.Cookie{
				Name: "teda_web_" + project.InstanceID, Value: "fixture-session-" + project.ID, Path: "/web/",
				Expires: time.Now().Add(time.Hour), HttpOnly: true, SameSite: http.SameSiteStrictMode,
			})
			writeProjectJSON(w, backend.WebSessionOut{
				InstanceID: project.InstanceID, CSRF: "csrf-" + project.ID, ExpiresAt: time.Now().Add(time.Hour),
			})
		default:
			name := "teda_web_" + project.InstanceID
			cookie, err := r.Cookie(name)
			if err != nil || cookie.Value != "fixture-session-"+project.ID || r.Header.Get(backend.WebCSRFHeader) != "csrf-"+project.ID {
				writeProjectProblem(w, project.InstanceID, http.StatusForbidden, uiprotocol.CodeAccessDenied, "fixture session mismatch")
				return
			}
			w.Header().Set(backend.WebSessionInstanceHeader, project.InstanceID)
			if r.URL.Path == "/web/logout" {
				http.SetCookie(w, &http.Cookie{Name: name, MaxAge: -1})
				writeProjectJSON(w, uiprotocol.Base{InstanceID: project.InstanceID})
				return
			}
			api(w, r)
		}
	}))
	t.Cleanup(upstream.Close)
	client, err := uiclient.New(uiclient.Config{URL: upstream.URL, InstanceID: project.InstanceID, Token: projectGoalTestToken})
	if err != nil {
		t.Fatal(err)
	}
	bound, err := client.BindProjectWeb(project.WorkspaceID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(bound.CloseIdleProjectWebConnections)
	return webProjectBinding{info: project, client: bound, origin: upstream.URL, gate: &sync.RWMutex{}}
}

func newProjectGoalTestBrowser(t *testing.T, bindings ...webProjectBinding) projectGoalTestBrowser {
	t.Helper()
	return newProjectGoalTestBrowserWithCreator(t, nil, bindings...)
}

func newProjectGoalTestBrowserWithCreator(t *testing.T, creator *webProjectBinding, bindings ...webProjectBinding) projectGoalTestBrowser {
	t.Helper()
	block, _ := aes.NewCipher(make([]byte, 32))
	seal, _ := cipher.NewGCMWithRandomNonce(block)
	hub := &webProjectsHandler{seal: seal, creator: creator, projects: make(map[string]webProjectBinding)}
	for _, project := range bindings {
		hub.projects[project.info.ID] = project
		hub.info = append(hub.info, project.info)
	}
	server := httptest.NewUnstartedServer(hub)
	hub.host = server.Listener.Addr().String()
	hub.origin = "http://" + hub.host
	server.Start()
	t.Cleanup(server.Close)
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	b := projectGoalTestBrowser{Client: &http.Client{Jar: jar, Timeout: 3 * time.Second}, origin: server.URL}
	t.Cleanup(b.CloseIdleConnections)
	resp, err := b.Get(server.URL + webProjectsPath + "list")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("project directory returned %d", resp.StatusCode)
	}
	return b
}

func (b projectGoalTestBrowser) session(t *testing.T, project webProjectInfo) string {
	t.Helper()
	resp, err := b.post(t.Context(), project, "/web/session", "", "", []byte("{}"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var session backend.WebSessionOut
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&session) != nil || session.InstanceID != project.InstanceID || session.CSRF == "" {
		t.Fatalf("project session unavailable for %s", project.ID)
	}
	return session.CSRF
}

func projectGoalTestRequest(t *testing.T, project webProjectInfo, goal string) []byte {
	t.Helper()
	args := uiprotocol.GoalsStartArgs{
		CommandID: "command-1", Confirmed: true, ExpectedBackendInstanceID: project.InstanceID, ExpectedWorkspaceID: project.WorkspaceID,
		Draft:   uiprotocol.GoalStartDraft{Title: "客服草稿", Objective: "帮我看一条通勤裙"},
		SuiteID: uiprotocol.SuiteCustomerServiceID, SuiteRevision: "suite-1", TopicTitle: "顾客咨询",
	}
	args.RequestID = "request-1"
	if goal != "" {
		args.GoalID, args.ExpectedGoalRevision, args.TopicTitle = goal, 4, ""
	}
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(projectWebCall{FuncName: uiprotocol.FuncGoalsStart, FuncArgs: raw})
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func projectGoalTestOpening(project webProjectInfo, goal string) uiprotocol.GoalsStartOpeningEvent {
	return uiprotocol.GoalsStartOpeningEvent{
		Type: "opening",
		GoalsStartOpening: uiprotocol.GoalsStartOpening{
			InstanceID: project.InstanceID, WorkspaceID: project.WorkspaceID, CommandID: "command-1",
			GoalID: goal, GoalSpecRevision: 1, Draft: "您更喜欢直筒还是 A 字裙？",
		},
	}
}

func projectGoalTestResult(project webProjectInfo, goal string) uiprotocol.GoalsStartOut {
	return uiprotocol.GoalsStartOut{
		Base:      uiprotocol.Base{APIVersion: uiprotocol.APIVersion, RequestID: "request-1", InstanceID: project.InstanceID},
		CommandID: "command-1", GoalID: goal, GoalRevision: 5, GoalSpecRevision: 1,
		Workspace: &uiprotocol.WorkspaceIdentityOut{WorkspaceID: project.WorkspaceID},
		SuiteID:   uiprotocol.SuiteCustomerServiceID, SuiteRevision: "suite-1",
		Presales: &uiprotocol.GoalsStartPresalesOut{Status: uiprotocol.GoalsStartPresalesStatusAskUser},
	}
}

func TestProjectGoalsStartFlushesBeforeResult(t *testing.T) {
	alpha := webProjectInfo{ID: "p-alpha", InstanceID: "instance-a", WorkspaceID: "workspace-a"}
	beta := webProjectInfo{ID: "p-beta", InstanceID: "instance-b", WorkspaceID: "workspace-b"}
	start := projectGoalTestRequest(t, alpha, "goal-1")
	opening := projectGoalTestOpening(alpha, "goal-1")
	result := projectGoalTestResult(alpha, "goal-1")
	betaResult := projectGoalTestResult(beta, "goal-1")
	releaseResult := make(chan struct{})
	var release sync.Once
	defer release.Do(func() { close(releaseResult) })
	var posts atomic.Int64
	var completed atomic.Bool
	a := bindProjectGoalTestBackend(t, alpha, func(w http.ResponseWriter, r *http.Request) {
		posts.Add(1)
		raw, err := io.ReadAll(r.Body)
		if err != nil || !bytes.Equal(raw, start) {
			t.Error("the confirmed request body changed in transit")
		}
		if got := r.Header.Get("Accept"); got != "application/x-ndjson" {
			t.Errorf("upstream received Accept %q", got)
		}
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.Header().Set("X-Fixture-Private", projectGoalTestToken)
		_ = json.NewEncoder(w).Encode(opening)
		_ = http.NewResponseController(w).Flush()
		select {
		case <-releaseResult:
			completed.Store(true)
			raw, _ := json.Marshal(result)
			_ = json.NewEncoder(w).Encode(uiprotocol.GoalsStartResultEvent{Type: "result", Result: raw})
		case <-r.Context().Done():
		}
	})
	b := bindProjectGoalTestBackend(t, beta, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept") != "" {
			t.Error("legacy caller sent an upstream Accept")
		}
		writeProjectJSON(w, betaResult)
	})
	browser := newProjectGoalTestBrowser(t, a, b)
	alphaCSRF, betaCSRF := browser.session(t, alpha), browser.session(t, beta)
	resp, err := browser.post(t.Context(), alpha, "/web/api", alphaCSRF, "application/x-ndjson", start)
	if err != nil {
		t.Fatalf("browser received no opening while the upstream result was withheld: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "application/x-ndjson") ||
		resp.Header.Get(backend.WebSessionInstanceHeader) != "" || resp.Header.Get("X-Fixture-Private") != "" {
		t.Fatalf("unexpected stream response HTTP %d, type %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	lines := bufio.NewReader(resp.Body)
	raw, err := lines.ReadBytes('\n')
	var gotOpening uiprotocol.GoalsStartOpeningEvent
	if err != nil || uiprotocol.DecodeStrict(raw, &gotOpening) != nil || gotOpening != opening || completed.Load() {
		t.Fatalf("browser did not receive the opening before upstream completion, read error %v", err)
	}

	other, err := browser.post(t.Context(), beta, "/web/api", betaCSRF, "", projectGoalTestRequest(t, beta, "goal-1"))
	if err != nil {
		t.Fatal(err)
	}
	var gotBeta uiprotocol.GoalsStartOut
	err = json.NewDecoder(other.Body).Decode(&gotBeta)
	other.Body.Close()
	if other.StatusCode != http.StatusOK || !isProjectJSON(other.Header.Get("Content-Type")) || err != nil ||
		gotBeta.Workspace == nil || gotBeta.Workspace.WorkspaceID != beta.WorkspaceID || completed.Load() {
		t.Fatalf("legacy response crossed project/session scope or waited for a different project, read error %v", err)
	}

	release.Do(func() { close(releaseResult) })
	raw, err = lines.ReadBytes('\n')
	var event uiprotocol.GoalsStartResultEvent
	var got uiprotocol.GoalsStartOut
	if err != nil || uiprotocol.DecodeStrict(raw, &event) != nil || event.Type != "result" || uiprotocol.DecodeStrict(event.Result, &got) != nil {
		t.Fatalf("terminal result did not arrive, read error %v", err)
	}
	if got.GoalID != opening.GoalID || got.GoalRevision != 5 || got.GoalSpecRevision != opening.GoalSpecRevision ||
		got.Workspace == nil || got.Workspace.WorkspaceID != alpha.WorkspaceID || got.Presales == nil ||
		got.Presales.Status != uiprotocol.GoalsStartPresalesStatusAskUser || posts.Load() != 1 {
		t.Fatalf("terminal result changed goal, workspace, revision or presales state, POST count %d", posts.Load())
	}
}

func TestProjectGoalsStartNegotiation(t *testing.T) {
	project := webProjectInfo{ID: "p-alpha", InstanceID: "instance-a", WorkspaceID: "workspace-a"}
	for _, tc := range []struct {
		name, accept, forwarded string
		edit                    func([]byte) []byte
		status                  int
	}{
		{name: "old client", status: http.StatusOK},
		{name: "old backend", accept: "application/x-ndjson", forwarded: "application/x-ndjson", status: http.StatusOK},
		{name: "old backend error", accept: "application/x-ndjson", forwarded: "application/x-ndjson", status: http.StatusForbidden},
		{name: "wildcard", accept: "*/*", status: http.StatusOK},
		{name: "excluded", accept: "application/x-ndjson;q=0", status: http.StatusOK},
		{
			name: "different function", accept: "application/x-ndjson", status: http.StatusOK,
			edit: func(b []byte) []byte {
				return bytes.ReplaceAll(b, []byte("ui.goals.start"), []byte("ui.capabilities.get"))
			},
		},
		{
			name: "different suite", accept: "application/x-ndjson", status: http.StatusOK,
			edit: func(b []byte) []byte {
				return bytes.ReplaceAll(b, []byte("teda/customer-service"), []byte("teda/coding"))
			},
		},
		{
			name: "wrong workspace", accept: "application/x-ndjson", status: http.StatusForbidden,
			edit: func(b []byte) []byte { return bytes.ReplaceAll(b, []byte("workspace-a"), []byte("workspace-b")) },
		},
		{
			name: "unconfirmed", accept: "application/x-ndjson", status: http.StatusForbidden,
			edit: func(b []byte) []byte {
				return bytes.ReplaceAll(b, []byte(`"confirmed":true`), []byte(`"confirmed":false`))
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var posts atomic.Int64
			binding := bindProjectGoalTestBackend(t, project, func(w http.ResponseWriter, r *http.Request) {
				posts.Add(1)
				if got := r.Header.Get("Accept"); got != tc.forwarded {
					t.Errorf("upstream received Accept %q, want %q", got, tc.forwarded)
				}
				if tc.status == http.StatusForbidden {
					writeProjectProblem(w, project.InstanceID, tc.status, uiprotocol.CodeAccessDenied, "fixture access denied")
					return
				}
				writeProjectJSON(w, projectGoalTestResult(project, "goal-existing"))
			})
			browser := newProjectGoalTestBrowser(t, binding)
			csrf := browser.session(t, project)
			start := projectGoalTestRequest(t, project, "goal-existing")
			if tc.edit != nil {
				start = tc.edit(start)
			}
			resp, err := browser.post(t.Context(), project, "/web/api", csrf, tc.accept, start)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != tc.status || !isProjectJSON(resp.Header.Get("Content-Type")) || posts.Load() != 1 {
				t.Fatalf("response HTTP %d, type %q, POST count %d", resp.StatusCode, resp.Header.Get("Content-Type"), posts.Load())
			}
			if tc.status == http.StatusForbidden {
				var problem uiprotocol.ErrorResponse
				if json.NewDecoder(resp.Body).Decode(&problem) != nil || problem.Error.Code != uiprotocol.CodeAccessDenied {
					t.Fatal("legacy backend error code was lost")
				}
			}
		})
	}
}

func TestProjectGoalsStartValidatesStream(t *testing.T) {
	alpha := webProjectInfo{ID: "p-alpha", InstanceID: "instance-a", WorkspaceID: "workspace-a"}
	opening := projectGoalTestOpening(alpha, "goal-a")
	result := projectGoalTestResult(alpha, "goal-a")
	failure := uiprotocol.GoalsStartErrorEvent{
		Type: "error",
		Error: uiprotocol.ErrorResponse{
			APIVersion: uiprotocol.APIVersion, InstanceID: alpha.InstanceID,
			Error: uiprotocol.Problem{Code: uiprotocol.CodeInvalidState, Message: "fixture final failure"},
		},
	}
	for _, tc := range []struct {
		name           string
		editOpening    func(*uiprotocol.GoalsStartOpeningEvent)
		editResult     func(*uiprotocol.GoalsStartOut)
		editError      func(*uiprotocol.GoalsStartErrorEvent)
		editHeader     func(http.Header)
		editFirstLine  func([]byte) []byte
		firstLineOnly  bool
		terminal       string
		wantHTTP       int
		wantEvent      string
		unnegotiated   bool
		requestNewGoal bool
	}{
		{name: "new goal allocation", wantHTTP: http.StatusOK, wantEvent: "result", requestNewGoal: true},
		{name: "terminal error", terminal: "error", wantHTTP: http.StatusOK, wantEvent: "error"},
		{
			name: "terminal error from another instance", terminal: "error", wantHTTP: http.StatusOK,
			editError: func(e *uiprotocol.GoalsStartErrorEvent) { e.Error.InstanceID = "instance-b" },
		},
		{
			name: "terminal error from another request", terminal: "error", wantHTTP: http.StatusOK,
			editError: func(e *uiprotocol.GoalsStartErrorEvent) { e.Error.RequestID = "request-b" },
		},
		{
			name: "terminal error containing private token", terminal: "error", wantHTTP: http.StatusOK,
			editError: func(e *uiprotocol.GoalsStartErrorEvent) { e.Error.Error.Message = projectGoalTestToken },
		},
		{name: "other instance", editOpening: func(o *uiprotocol.GoalsStartOpeningEvent) { o.InstanceID = "instance-b" }, wantHTTP: http.StatusConflict},
		{name: "other workspace", editOpening: func(o *uiprotocol.GoalsStartOpeningEvent) { o.WorkspaceID = "workspace-b" }, wantHTTP: http.StatusConflict},
		{name: "other command", editOpening: func(o *uiprotocol.GoalsStartOpeningEvent) { o.CommandID = "command-b" }, wantHTTP: http.StatusConflict},
		{name: "other goal", editOpening: func(o *uiprotocol.GoalsStartOpeningEvent) { o.GoalID = "goal-b" }, wantHTTP: http.StatusConflict},
		{name: "missing revision", editOpening: func(o *uiprotocol.GoalsStartOpeningEvent) { o.GoalSpecRevision = 0 }, wantHTTP: http.StatusConflict},
		{name: "empty draft", editOpening: func(o *uiprotocol.GoalsStartOpeningEvent) { o.Draft = " " }, wantHTTP: http.StatusConflict},
		{name: "unattested instance", editHeader: func(h http.Header) { h.Del(backend.WebSessionInstanceHeader) }, wantHTTP: http.StatusConflict},
		{name: "unexpected cookie", editHeader: func(h http.Header) { h.Set("Set-Cookie", "fixture=private") }, wantHTTP: http.StatusConflict},
		{
			name:        "escaped native credential in new goal",
			editOpening: func(o *uiprotocol.GoalsStartOpeningEvent) { o.GoalID = projectGoalTestToken },
			editFirstLine: func(b []byte) []byte {
				return bytes.ReplaceAll(b, []byte("fixture-native-project-token"), []byte(`\u0066ixture-native-project-token`))
			},
			wantHTTP: http.StatusConflict, requestNewGoal: true,
		},
		{
			name: "internal session credential", editOpening: func(o *uiprotocol.GoalsStartOpeningEvent) { o.Draft = "fixture-session-p-alpha" },
			wantHTTP: http.StatusConflict,
		},
		{
			name: "oversized opening", editOpening: func(o *uiprotocol.GoalsStartOpeningEvent) { o.Draft = strings.Repeat("x", uiclient.MaxResponseBytes) },
			wantHTTP: http.StatusConflict,
		},
		{
			name: "partial opening", editFirstLine: func(b []byte) []byte { return b[:len(b)-1] },
			firstLineOnly: true, wantHTTP: http.StatusConflict,
		},
		{name: "unsolicited stream", unnegotiated: true, wantHTTP: http.StatusConflict},
		{name: "duplicate opening", terminal: "opening", wantHTTP: http.StatusOK},
		{name: "disconnect", firstLineOnly: true, wantHTTP: http.StatusOK},
		{name: "partial terminal line", terminal: "partial", wantHTTP: http.StatusOK},
		{name: "third line", terminal: "extra", wantHTTP: http.StatusOK},
		{name: "terminal wrong goal", editResult: func(o *uiprotocol.GoalsStartOut) { o.GoalID = "goal-b" }, wantHTTP: http.StatusOK},
		{name: "terminal changed goal spec", editResult: func(o *uiprotocol.GoalsStartOut) { o.GoalSpecRevision++ }, wantHTTP: http.StatusOK},
		{name: "terminal other workspace", editResult: func(o *uiprotocol.GoalsStartOut) { o.Workspace.WorkspaceID = "workspace-b" }, wantHTTP: http.StatusOK},
		{name: "terminal private token", editResult: func(o *uiprotocol.GoalsStartOut) { o.Presales.Summary = projectGoalTestToken }, wantHTTP: http.StatusOK},
		{
			name: "oversized combined response", editResult: func(o *uiprotocol.GoalsStartOut) {
				o.Presales.Summary = strings.Repeat("x", uiclient.MaxResponseBytes-550)
			},
			wantHTTP: http.StatusOK,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			binding := bindProjectGoalTestBackend(t, alpha, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/x-ndjson")
				if tc.editHeader != nil {
					tc.editHeader(w.Header())
				}
				first := opening
				if tc.editOpening != nil {
					tc.editOpening(&first)
				}
				line, _ := json.Marshal(first)
				line = append(line, '\n')
				if tc.editFirstLine != nil {
					line = tc.editFirstLine(line)
				}
				_, _ = w.Write(line)
				if tc.firstLineOnly {
					return
				}
				_ = http.NewResponseController(w).Flush()
				switch tc.terminal {
				case "error":
					out := failure
					if tc.editError != nil {
						tc.editError(&out)
					}
					_ = json.NewEncoder(w).Encode(out)
				case "opening":
					_ = json.NewEncoder(w).Encode(first)
				case "partial":
					_, _ = io.WriteString(w, `{"type":"result"}`)
				default:
					out := result
					ws, presales := *out.Workspace, *out.Presales
					out.Workspace, out.Presales = &ws, &presales
					if tc.editResult != nil {
						tc.editResult(&out)
					}
					raw, _ := json.Marshal(out)
					_ = json.NewEncoder(w).Encode(uiprotocol.GoalsStartResultEvent{Type: "result", Result: raw})
					if tc.terminal == "extra" {
						_ = json.NewEncoder(w).Encode(first)
					}
				}
			})
			browser := newProjectGoalTestBrowser(t, binding)
			csrf := browser.session(t, alpha)
			accept, requestGoal := "application/x-ndjson", "goal-a"
			if tc.unnegotiated {
				accept = ""
			}
			if tc.requestNewGoal {
				requestGoal = ""
			}
			resp, err := browser.post(t.Context(), alpha, "/web/api", csrf, accept, projectGoalTestRequest(t, alpha, requestGoal))
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			defer browser.CloseIdleConnections()
			raw, err := io.ReadAll(resp.Body)
			if err != nil || resp.StatusCode != tc.wantHTTP {
				t.Fatalf("response HTTP %d, want %d, read error %v", resp.StatusCode, tc.wantHTTP, err)
			}
			if strings.Contains(string(raw), projectGoalTestToken) || strings.Contains(string(raw), "fixture-session-p-alpha") {
				t.Fatal("response exposed a fixture credential")
			}
			if tc.wantHTTP != http.StatusOK {
				var problem uiprotocol.ErrorResponse
				if !isProjectJSON(resp.Header.Get("Content-Type")) || uiprotocol.DecodeStrict(raw, &problem) != nil ||
					problem.Error.Code != uiprotocol.CodeBackendChanged || len(resp.Header.Values("Set-Cookie")) != 0 {
					t.Fatal("invalid upstream opening did not produce the normal JSON error")
				}
				return
			}
			decoder := json.NewDecoder(bytes.NewReader(raw))
			var first uiprotocol.GoalsStartOpeningEvent
			if !isProjectGoalsStartStream(resp.Header.Get("Content-Type")) || decoder.Decode(&first) != nil || first != opening {
				t.Fatal("valid opening was lost")
			}
			if tc.wantEvent == "" {
				if err := decoder.Decode(new(json.RawMessage)); err != io.EOF {
					t.Fatal("invalid terminal line remained visible")
				}
				return
			}
			var last struct {
				Type  string
				Error *uiprotocol.ErrorResponse
			}
			if decoder.Decode(&last) != nil || last.Type != tc.wantEvent || (last.Type == "error" && (last.Error == nil || *last.Error != failure.Error)) {
				t.Fatal("valid terminal event was changed")
			}
		})
	}
}

func TestProjectGoalsStartStopsOnCancellationOrLogout(t *testing.T) {
	project := webProjectInfo{ID: "p-alpha", InstanceID: "instance-a", WorkspaceID: "workspace-a"}
	for _, tc := range []struct {
		name  string
		first bool
	}{
		{name: "cancel before opening"},
		{name: "cancel after opening", first: true},
		{name: "logout after opening", first: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entered, canceled, finish := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var posts atomic.Int64
			binding := bindProjectGoalTestBackend(t, project, func(w http.ResponseWriter, r *http.Request) {
				posts.Add(1)
				_, _ = io.Copy(io.Discard, r.Body)
				close(entered)
				if tc.first {
					w.Header().Set("Content-Type", "application/x-ndjson")
					_ = json.NewEncoder(w).Encode(projectGoalTestOpening(project, "goal-a"))
					_ = http.NewResponseController(w).Flush()
				}
				select {
				case <-r.Context().Done():
					close(canceled)
				case <-finish:
					raw, _ := json.Marshal(projectGoalTestResult(project, "goal-a"))
					_ = json.NewEncoder(w).Encode(uiprotocol.GoalsStartResultEvent{Type: "result", Result: raw})
				case <-t.Context().Done():
				}
			})
			browser := newProjectGoalTestBrowser(t, binding)
			csrf := browser.session(t, project)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			type response struct {
				resp *http.Response
				err  error
			}
			got := make(chan response, 1)
			start := projectGoalTestRequest(t, project, "goal-a")
			go func() {
				resp, err := browser.post(ctx, project, "/web/api", csrf, "application/x-ndjson", start)
				got <- response{resp, err}
			}()
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				t.Fatal("request did not reach upstream")
			}
			if !tc.first {
				cancel()
				reply := <-got
				if reply.resp != nil {
					reply.resp.Body.Close()
				}
				if reply.err == nil {
					t.Fatal("canceled request returned a response")
				}
			} else {
				reply := <-got
				if reply.err != nil {
					t.Fatal(reply.err)
				}
				defer reply.resp.Body.Close()
				lines := bufio.NewReader(reply.resp.Body)
				var first uiprotocol.GoalsStartOpeningEvent
				line, err := lines.ReadBytes('\n')
				if err != nil || uiprotocol.DecodeStrict(line, &first) != nil || first.Type != "opening" {
					t.Fatal("opening was unavailable before the session changed")
				}
				if tc.name == "logout after opening" {
					logout, err := browser.post(t.Context(), project, "/web/logout", csrf, "", []byte("{}"))
					if err != nil {
						t.Fatal(err)
					}
					logout.Body.Close()
					if logout.StatusCode != http.StatusOK {
						t.Fatalf("logout returned %d", logout.StatusCode)
					}
					close(finish)
					if _, err := lines.ReadByte(); err != io.EOF || posts.Load() != 1 {
						t.Fatalf("stale terminal result was published, read error %v, POST count %d", err, posts.Load())
					}
					return
				}
				cancel()
			}
			select {
			case <-canceled:
			case <-time.After(3 * time.Second):
				t.Fatal("upstream did not observe browser cancellation")
			}
			if posts.Load() != 1 {
				t.Fatalf("cancellation triggered %d upstream POSTs", posts.Load())
			}
		})
	}
}

func TestProjectGoalsStartDeliversErrorWithoutWaitingForUpstreamClose(t *testing.T) {
	project := webProjectInfo{ID: "p-alpha", InstanceID: "instance-a", WorkspaceID: "workspace-a"}
	failure := uiprotocol.GoalsStartErrorEvent{
		Type: "error",
		Error: uiprotocol.ErrorResponse{
			APIVersion: uiprotocol.APIVersion, InstanceID: project.InstanceID, RequestID: "request-1",
			Error: uiprotocol.Problem{Code: uiprotocol.CodeInvalidState, Message: "fixture final failure"},
		},
	}
	canceled := make(chan struct{})
	binding := bindProjectGoalTestBackend(t, project, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/x-ndjson")
		_ = json.NewEncoder(w).Encode(projectGoalTestOpening(project, "goal-a"))
		_ = json.NewEncoder(w).Encode(failure)
		_ = http.NewResponseController(w).Flush()
		select {
		case <-r.Context().Done():
			close(canceled)
		case <-t.Context().Done():
		}
	})
	browser := newProjectGoalTestBrowser(t, binding)
	csrf := browser.session(t, project)
	resp, err := browser.post(t.Context(), project, "/web/api", csrf, "application/x-ndjson", projectGoalTestRequest(t, project, "goal-a"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	decoder := json.NewDecoder(resp.Body)
	var opening uiprotocol.GoalsStartOpeningEvent
	if err := decoder.Decode(&opening); err != nil || opening.Type != "opening" {
		t.Fatalf("opening unavailable: %v", err)
	}
	var terminal uiprotocol.GoalsStartErrorEvent
	if err := decoder.Decode(&terminal); err != nil || terminal != failure {
		t.Fatalf("upstream error lost while its connection remained open: %v", err)
	}
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("upstream connection remained active after its terminal failure")
	}
}

func TestProjectGoalsStartRevocationCancelsUpstream(t *testing.T) {
	project := webProjectInfo{ID: "p-alpha", InstanceID: "instance-a", WorkspaceID: "workspace-a"}
	for _, path := range []string{"/web/logout", "/web/handoff"} {
		t.Run(path, func(t *testing.T) {
			canceled := make(chan struct{})
			var posts atomic.Int64
			binding := bindProjectGoalTestBackend(t, project, func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				if r.URL.Path == "/web/handoff" {
					writeProjectJSON(w, backend.WebHandoffOut{
						InstanceID: "managed", PreviousInstanceID: project.InstanceID,
						CSRF: "rotated-fixture-csrf", ExpiresAt: time.Now().Add(time.Hour), Switched: true,
						Handoff: &backend.WebHandoffHint{
							State: backend.WebManagedStateActive, WorkspaceID: project.WorkspaceID,
							TargetInstance: "managed", ConfigRevision: "managed-revision",
						},
					})
					return
				}
				posts.Add(1)
				w.Header().Set("Content-Type", "application/x-ndjson")
				_ = json.NewEncoder(w).Encode(projectGoalTestOpening(project, "goal-a"))
				_ = http.NewResponseController(w).Flush()
				select {
				case <-r.Context().Done():
					close(canceled)
				case <-t.Context().Done():
				}
			})
			browser := newProjectGoalTestBrowser(t, binding)
			csrf := browser.session(t, project)
			resp, err := browser.post(t.Context(), project, "/web/api", csrf, "application/x-ndjson", projectGoalTestRequest(t, project, "goal-a"))
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			decoder := json.NewDecoder(resp.Body)
			var first uiprotocol.GoalsStartOpeningEvent
			if err := decoder.Decode(&first); err != nil || first.Type != "opening" {
				t.Fatalf("opening unavailable before session change: %v", err)
			}

			update, err := browser.post(t.Context(), project, path, csrf, "", []byte("{}"))
			if err != nil {
				t.Fatal(err)
			}
			_, _ = io.Copy(io.Discard, update.Body)
			update.Body.Close()
			if update.StatusCode != http.StatusOK {
				t.Fatalf("session update returned HTTP %d", update.StatusCode)
			}
			select {
			case <-canceled:
			case <-time.After(time.Second):
				t.Fatal("upstream remained active after a confirmed session change")
			}
			if err := decoder.Decode(new(json.RawMessage)); err != io.EOF || posts.Load() != 1 {
				t.Fatalf("session change left a terminal event or repeated the POST, read error %v, POSTs %d", err, posts.Load())
			}
		})
	}
}

func TestProjectGoalsStartDefaultAndMountedSessions(t *testing.T) {
	project := webProjectInfo{ID: "p-alpha", InstanceID: "instance-a", WorkspaceID: "workspace-a"}
	for _, mode := range []string{"default", "mounted"} {
		t.Run(mode, func(t *testing.T) {
			var creator *webProjectBinding
			if mode == "default" {
				creator = &webProjectBinding{info: webProjectInfo{ID: "creator"}}
			}
			binding := bindProjectGoalTestBackend(t, project, func(w http.ResponseWriter, r *http.Request) {
				result := projectGoalTestResult(project, "goal-a")
				if r.Header.Get("Accept") == "" {
					writeProjectJSON(w, result)
					return
				}
				w.Header().Set("Content-Type", "application/x-ndjson")
				_ = json.NewEncoder(w).Encode(projectGoalTestOpening(project, "goal-a"))
				raw, _ := json.Marshal(result)
				_ = json.NewEncoder(w).Encode(uiprotocol.GoalsStartResultEvent{Type: "result", Result: raw})
			})
			browser := newProjectGoalTestBrowserWithCreator(t, creator, binding)
			request, err := http.NewRequest(http.MethodGet, browser.origin+webProjectsPath+project.ID+"/", nil)
			if err != nil {
				t.Fatal(err)
			}
			if (len(browser.Jar.Cookies(request.URL)) != 0) != (mode == "default") {
				t.Fatal("project directory changed its cookie scope")
			}
			csrf := browser.session(t, project)
			for _, accept := range []string{"", "application/x-ndjson"} {
				resp, err := browser.post(t.Context(), project, "/web/api", csrf, accept, projectGoalTestRequest(t, project, "goal-a"))
				if err != nil {
					t.Fatal(err)
				}
				decoder := json.NewDecoder(resp.Body)
				var full uiprotocol.GoalsStartOut
				if accept == "" {
					err = decoder.Decode(&full)
					if !isProjectJSON(resp.Header.Get("Content-Type")) {
						t.Error("legacy client did not get JSON")
					}
				} else {
					var first uiprotocol.GoalsStartOpeningEvent
					var last uiprotocol.GoalsStartResultEvent
					if !isProjectGoalsStartStream(resp.Header.Get("Content-Type")) || decoder.Decode(&first) != nil || first.Type != "opening" ||
						decoder.Decode(&last) != nil || last.Type != "result" {
						t.Error("negotiated client did not get an opening and terminal result")
					}
					err = uiprotocol.DecodeStrict(last.Result, &full)
				}
				resp.Body.Close()
				if resp.StatusCode != http.StatusOK || err != nil || full.GoalID != "goal-a" ||
					full.Workspace == nil || full.Workspace.WorkspaceID != project.WorkspaceID {
					t.Fatalf("unexpected state, HTTP %d, decode error %v", resp.StatusCode, err)
				}
			}
		})
	}
}

func TestProjectGoalsStartLateSessionResponseCannotRestoreOldBinding(t *testing.T) {
	p := webProjectBinding{info: webProjectInfo{ID: "p-alpha", InstanceID: "instance-a", WorkspaceID: "workspace-a", Revision: 1}}
	h := &webProjectsHandler{projects: map[string]webProjectBinding{p.info.ID: p}}
	const token = "fixture-session"
	first := backend.WebSessionOut{InstanceID: p.info.InstanceID, CSRF: "initial-csrf", ExpiresAt: time.Now().Add(time.Hour)}
	h.rememberProjectGoalsStartSession(p, token, first, nil)
	old := h.projectGoalsStartSession(p, token)
	if old == nil {
		t.Fatal("verified session was not recorded")
	}
	next := first
	next.InstanceID, next.CSRF = "managed", "rotated-csrf"
	h.rememberProjectGoalsStartSession(p, token, next, old)
	changed := h.projectGoalsStartSession(p, token)
	if changed == nil || changed == old || old.live.Err() == nil {
		t.Fatal("handoff kept the old stream lease active")
	}

	h.rememberProjectGoalsStartSession(p, token, first, old)
	if h.projectGoalsStartSession(p, token) != changed || changed.live.Err() != nil {
		t.Fatal("late refresh superseded the confirmed handoff")
	}
	h.forgetProjectGoalsStartSession(p, token)
	h.rememberProjectGoalsStartSession(p, token, next, changed)
	if h.projectGoalsStartSession(p, token) != nil || changed.live.Err() == nil {
		t.Fatal("late refresh revived a logged-out session")
	}
}

func TestProjectGoalsStartStopsWhenItsMaterialIsRevoked(t *testing.T) {
	project := webProjectInfo{ID: "p-alpha", InstanceID: "instance-a", WorkspaceID: "workspace-a"}
	canceled := make(chan struct{})
	binding := bindProjectGoalTestBackend(t, project, func(w http.ResponseWriter, r *http.Request) {
		var call projectWebCall
		if err := json.NewDecoder(r.Body).Decode(&call); err != nil {
			t.Error("cannot decode fixture request")
			return
		}
		if call.FuncName == uiprotocol.FuncPresalesRevoke {
			var args uiprotocol.PresalesRevokeArgs
			if err := uiprotocol.DecodeStrict(call.FuncArgs, &args); err != nil {
				t.Error("cannot decode fixture revocation")
				return
			}
			writeProjectJSON(w, uiprotocol.PresalesRevokeOut{
				Base:      uiprotocol.Base{APIVersion: uiprotocol.APIVersion, InstanceID: project.InstanceID, RequestID: args.RequestID},
				Workspace: uiprotocol.WorkspaceIdentityOut{WorkspaceID: project.WorkspaceID},
				CommandID: args.CommandID, Subject: args.ExpectedSubject, SourceDigest: args.ExpectedSourceDigest,
				RevokedRevision: args.ExpectedRevision, Store: args.Store, Team: args.Team,
				Revoked: true, ActiveAffected: true,
			})
			return
		}
		w.Header().Set("Content-Type", "application/x-ndjson")
		_ = json.NewEncoder(w).Encode(projectGoalTestOpening(project, "goal-a"))
		_ = http.NewResponseController(w).Flush()
		select {
		case <-r.Context().Done():
			close(canceled)
		case <-t.Context().Done():
		}
	})
	browser := newProjectGoalTestBrowser(t, binding)
	csrf := browser.session(t, project)
	request := projectGoalTestRequest(t, project, "goal-a")
	request = bytes.Replace(request, []byte(`"confirmed":true`), []byte(`"confirmed":true,"presales":{"interpret_objective":true,"expected_source_revision":"4","expected_source_digest":"fixture-source"}`), 1)
	resp, err := browser.post(t.Context(), project, "/web/api", csrf, "application/x-ndjson", request)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	decoder := json.NewDecoder(resp.Body)
	var first uiprotocol.GoalsStartOpeningEvent
	if err := decoder.Decode(&first); err != nil || first.Type != "opening" {
		t.Fatalf("opening unavailable before material revocation: %v", err)
	}

	revoke := func(digest string) {
		t.Helper()
		args := uiprotocol.PresalesRevokeArgs{
			CommandID: "revoke-" + digest, ExpectedWorkspaceID: project.WorkspaceID,
			ExpectedBackendInstanceID: project.InstanceID, ExpectedSubject: "fixture-subject",
			ExpectedSourceDigest: digest, ExpectedRevision: 4, Store: "P~A", Team: "T1", Confirmed: true,
		}
		args.RequestID = "revoke-request"
		raw, _ := json.Marshal(args)
		body, _ := json.Marshal(projectWebCall{FuncName: uiprotocol.FuncPresalesRevoke, FuncArgs: raw})
		update, err := browser.post(t.Context(), project, "/web/api", csrf, "", body)
		if err != nil {
			t.Fatal(err)
		}
		defer update.Body.Close()
		var receipt uiprotocol.PresalesRevokeOut
		if update.StatusCode != http.StatusOK || !isProjectJSON(update.Header.Get("Content-Type")) ||
			json.NewDecoder(update.Body).Decode(&receipt) != nil || !receipt.Revoked || receipt.SourceDigest != digest {
			t.Fatal("the original revocation receipt was lost")
		}
	}
	revoke("other-source")
	select {
	case <-canceled:
		t.Fatal("revoking an unrelated material canceled this request")
	default:
	}
	revoke("fixture-source")
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("revoked material left the upstream request active")
	}
	if err := decoder.Decode(new(json.RawMessage)); err != io.EOF {
		t.Fatalf("revoked material left a visible terminal event: %v", err)
	}
}
