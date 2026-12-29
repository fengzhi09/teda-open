//go:build linux || darwin

package main

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"teda/internal/backend"
	"teda/internal/feedback"
	"teda/internal/l4route"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

func TestProjectRouteFeedbackFillsOnlyMatchingUnscoredAttempt(t *testing.T) {
	const provider = "valen"
	const model = "Valen-Team/Valen-Decision-1.5-0.8B@dc9d3924ae3f129264b89ee6ce18ec30c8defb73"
	const scorer = "valen-confusion-v1"

	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(base, 0700); err != nil {
		t.Fatal(err)
	}
	host, root := filepath.Join(base, "host"), filepath.Join(base, "creator")
	for _, dir := range []string{host, root} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(host, "config.json")
	config := fmt.Sprintf(`{"registrations":[{"id":"router","workspace_id":"workspace","project_id":"creator","project_root":%q,
		"read_roots":[],"permission_scope":"grant-v1","scorer_version":%q,"collect":true,"read":true,
		"labels":[{"bsp_id":"bsp","bsp_revision":"v1","industry":"retail","profession":"warehouse"}]}]}`, root, scorer)
	if err := os.WriteFile(path, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(feedback.HostConfigEnv, path)

	ctx := context.Background()
	creator := webProjectBinding{info: webProjectInfo{WorkspaceID: "workspace", ID: "creator"}, root: root}
	identity := feedback.HostIdentity{WorkspaceID: "workspace", ProjectID: "creator", ProjectRoot: root}
	attempt := uiprotocol.WebProjectRouteRequest{CommandID: "one", Objective: "开发一套库存管理软件"}
	scored := l4route.Result{Action: "new", Provider: provider, Model: model, Confusion: new(float64)}
	*scored.Confusion = 58.0
	recordProjectRouteScore(ctx, creator, attempt, l4route.Result{Action: "ask", Provider: provider})
	incompatible := scored
	incompatible.Model = "Valen-Team/Valen-Decision-1.5-0.8B@different-revision"

	if measurement := recordProjectRouteScore(ctx, creator, attempt, incompatible); measurement != nil {
		t.Fatal("score from another model scope was recorded")
	}
	conflicting := attempt
	conflicting.Objective = "查阅昨日报告"
	recordProjectRouteScore(ctx, creator, conflicting, scored)
	receipts, err := feedback.PageHost(ctx, identity, 0, 10)
	if err != nil || len(receipts) != 1 || receipts[0].Fact.Handling == nil {
		t.Fatalf("expected one unscored handling, got %v (%v)", receipts, err)
	}
	recordProjectRouteScore(ctx, creator, attempt, scored)
	recordProjectRouteScore(ctx, creator, attempt, scored)
	repeatedText := attempt
	repeatedText.CommandID = "two"
	recordProjectRouteScore(ctx, creator, repeatedText, scored)

	receipts, err = feedback.PageHost(ctx, identity, 0, 10)
	if err != nil || len(receipts) != 4 {
		t.Fatalf("expected two handlings and two first scores, got %v (%v)", receipts, err)
	}
	for i := 0; i < len(receipts); i += 2 {
		h, d := receipts[i].Fact.Handling, receipts[i+1].Fact.Decision
		if h == nil || d == nil || h.ID != d.HandlingID || d.Order != 1 || d.Score == nil || *d.Score != 58 {
			t.Fatalf("wrong score link at receipt %d: %+v, %+v", i, h, d)
		}
	}

	project := webProjectInfo{ID: "p-test", Label: "库存", WorkspaceID: "target", InstanceID: "target-instance", GoalID: "goal-test"}
	hub := &webProjectsHandler{creator: &creator, routeSessions: map[webRouteSessionKey]webRouteSession{
		{browser: sha256.Sum256([]byte("browser")), project: creator.info.ID}: {binding: makeWebRouteSessionBinding("creator-cookie", "creator-csrf", creator.info.InstanceID), expires: time.Now().Add(time.Hour)},
		{browser: sha256.Sum256([]byte("browser")), project: project.ID}:      {binding: makeWebRouteSessionBinding("target-cookie", "target-csrf", project.InstanceID), expires: time.Now().Add(time.Hour)},
	}, info: []webProjectInfo{project}, projects: map[string]webProjectBinding{project.ID: {info: project}}}
	snapshot := []l4route.Project{{ID: project.ID, Label: project.Label}}
	continuation := uiprotocol.WebProjectRouteRequest{CommandID: "continuation", Objective: "更新库存"}
	scored.Action, scored.ProjectID, scored.Threshold = "existing", project.ID, 75
	measurement := recordProjectRouteScore(ctx, creator, continuation, scored)
	ref := hub.rememberRouteConfirmation(continuation, scored, snapshot, "creator-cookie", "browser", time.Now().Add(time.Hour), measurement)
	if ref == "" {
		t.Fatal("missing confirmation reference")
	}
	call := []byte(`{"func_name":"ui.chat.send","func_args":{"api_version":"1","request_id":"call","expected_backend_instance_id":"target-instance","goal_id":"goal-test","agent_ref":"mcode","command_id":"continuation","conversation_ref":"","text":"更新库存"}}`)
	quote := []byte(`{"api_version":"1","request_id":"call","instance_id":"target-instance","budget":{"needs_confirmation":true},"last_command_id":"continuation","conversation_ref":"conversation","agent_ref":"mcode","stage":"starting"}`)
	receipt := []byte(`{"api_version":"1","request_id":"call","instance_id":"target-instance","last_command_id":"continuation","conversation_ref":"conversation","agent_ref":"mcode","stage":"starting"}`)
	other := project
	other.ID = "p-other"
	hub.confirmProjectChatRoute(ctx, ref, "browser", "target-cookie", "target-csrf", webProjectBinding{info: other}, call, receipt)
	hub.confirmProjectChatRoute(ctx, ref, "browser", "target-cookie", "target-csrf", webProjectBinding{info: project}, call, quote)
	untilNow, err := feedback.PageHost(ctx, identity, 0, 10)
	if err != nil || len(untilNow) != 6 {
		t.Fatalf("quote or wrong project recorded an outcome: %+v (%v)", untilNow, err)
	}
	hub.confirmProjectChatRoute(ctx, ref, "browser", "target-cookie", "target-csrf", webProjectBinding{info: project}, call, receipt)
	hub.confirmProjectChatRoute(ctx, ref, "browser", "target-cookie", "target-csrf", webProjectBinding{info: project}, call, receipt)
	final, err := feedback.PageHost(ctx, identity, 0, 10)
	if err != nil || len(final) != 7 || final[6].Fact.Disposition == nil || final[6].Fact.Disposition.Outcome != "direct" {
		t.Fatalf("accepted route must record one disposition: %+v (%v)", final, err)
	}

	t.Run("HTTP browsers and project sessions", func(t *testing.T) {
		testRouteBrowserHTTP(t, creator, identity, provider, model)
	})
}

func testRouteBrowserHTTP(t *testing.T, creator webProjectBinding, identity feedback.HostIdentity, provider, model string) {
	ctx := context.Background()
	const instance = "one-backend-instance"
	const managedInstance = "active-managed-instance"
	const syntheticCredential = "test-only-native-project-key"
	target := webProjectInfo{ID: "p-target", Label: "仓库", WorkspaceID: "target", InstanceID: instance, GoalID: "goal-target"}
	other := webProjectInfo{ID: "p-other", Label: "商城", WorkspaceID: "other", InstanceID: instance, GoalID: target.GoalID}
	creator.info.InstanceID = instance
	var sessions, accepted, goalRouteCalls atomic.Int64
	var webSessions sync.Map
	var holdRestore atomic.Bool
	restoreEntered, releaseRestore := make(chan struct{}), make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, cookie := range r.Cookies() {
			if strings.HasPrefix(cookie.Name, "teda_route_browser_") {
				t.Error("browser marker reached the project backend")
			}
		}
		if r.URL.Path == uiprotocol.ProjectWebBindingPath {
			nonce := r.Header.Get(uiprotocol.ProjectWebNonceHeader)
			for _, workspace := range []string{creator.info.WorkspaceID, target.WorkspaceID, other.WorkspaceID} {
				if r.Header.Get(uiprotocol.ProjectWebProofHeader) == uiprotocol.ProjectWebProof(syntheticCredential, "connect", nonce, instance, workspace) {
					w.Header().Set(uiprotocol.ProjectWebProofHeader, uiprotocol.ProjectWebProof(syntheticCredential, "accept", nonce, instance, workspace))
					w.WriteHeader(http.StatusNoContent)
					return
				}
			}
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		expires := time.Now().Add(time.Hour).UTC()
		name := "teda_web_" + instance
		if r.URL.Path == "/internal/web/session" {
			n := sessions.Add(1)
			token := fmt.Sprintf("session-%d", n)
			http.SetCookie(w, &http.Cookie{Name: name, Value: token, Path: "/web/", Expires: expires, HttpOnly: true, SameSite: http.SameSiteStrictMode})
			session := backend.WebSessionOut{InstanceID: instance, CSRF: "csrf-" + token, ExpiresAt: expires}
			webSessions.Store(token, session)
			writeProjectJSON(w, session)
			return
		}
		cookie, err := r.Cookie(name)
		if err != nil {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		value, ok := webSessions.Load(cookie.Value)
		if !ok {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		session := value.(backend.WebSessionOut)
		w.Header().Set(backend.WebSessionInstanceHeader, session.InstanceID)
		if r.URL.Path == "/web/session" {
			if holdRestore.CompareAndSwap(true, false) {
				close(restoreEntered)
				<-releaseRestore
			}
			writeProjectJSON(w, session)
			return
		}
		if r.Header.Get(backend.WebCSRFHeader) != session.CSRF {
			writeProjectProblem(w, instance, http.StatusForbidden, uiprotocol.CodeAccessDenied, "stale CSRF")
			return
		}
		var envelope uiprotocol.Request
		var args uiprotocol.ChatSendArgs
		raw, _ := io.ReadAll(r.Body)
		if r.URL.Path == "/web/handoff" {
			var handoff struct {
				Action string `json:"action"`
			}
			if uiprotocol.DecodeStrict(raw, &handoff) != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			previous := session.InstanceID
			paused := handoff.Action == "revoke"
			session.InstanceID = managedInstance
			session.Handoff = &backend.WebHandoffHint{State: backend.WebManagedStateActive, WorkspaceID: target.WorkspaceID, TargetInstance: managedInstance, ConfigRevision: "revision-1"}
			if paused {
				session.InstanceID = instance
				session.Handoff = &backend.WebHandoffHint{State: backend.WebManagedStatePaused, WorkspaceID: target.WorkspaceID}
			}
			session.CSRF = fmt.Sprintf("rotated-%d", sessions.Add(1))
			webSessions.Store(cookie.Value, session)
			writeProjectJSON(w, backend.WebHandoffOut{InstanceID: session.InstanceID, PreviousInstanceID: previous, CSRF: session.CSRF,
				Switched: true, Revoked: paused, ExpiresAt: session.ExpiresAt, Handoff: session.Handoff})
			return
		}
		if uiprotocol.DecodeStrict(raw, &envelope) == nil && envelope.FuncName == uiprotocol.FuncGoalsRoute {
			var route uiprotocol.GoalsRouteArgs
			if r.Header.Get(webRouteRefHeader) == "" || uiprotocol.DecodeStrict(envelope.FuncArgs, &route) != nil ||
				route.ExpectedBackendInstanceID != session.InstanceID || route.ExpectedWorkspaceID != target.WorkspaceID {
				t.Error("missing project binding for goal routing")
				writeProjectProblem(w, instance, http.StatusForbidden, uiprotocol.CodeAccessDenied, "fixture route")
				return
			}
			goalRouteCalls.Add(1)
			reply := uiprotocol.GoalsRouteOut{
				Base:        uiprotocol.Base{APIVersion: uiprotocol.APIVersion, RequestID: route.RequestID, InstanceID: session.InstanceID},
				WorkspaceID: target.WorkspaceID, CommandID: route.CommandID,
			}
			if route.QuestionID == "" {
				reply.Action, reply.QuestionID, reply.Prompt = uiprotocol.GoalRouteAskUser, "fixture-question", "需要明确目标"
				reply.Options = []uiprotocol.GoalRouteOption{{ID: "new", Label: "新目标"}}
			} else {
				reply.Action, reply.GoalID, reply.GoalRevision, reply.GoalRouteRef = uiprotocol.GoalRouteNew, "goal-independent", 1, "fixture-goal-receipt"
			}
			writeProjectJSON(w, reply)
			return
		}
		if uiprotocol.DecodeStrict(raw, &envelope) != nil || uiprotocol.DecodeStrict(envelope.FuncArgs, &args) != nil ||
			args.ExpectedBackendInstanceID != session.InstanceID {
			writeProjectProblem(w, instance, http.StatusConflict, uiprotocol.CodeBackendChanged, "stale active instance")
			return
		}
		if args.GoalRouteRef == "" && r.Header.Get(webRouteRefHeader) != "" {
			t.Error("legacy chat received the route reference upstream")
		}
		if args.GoalRouteRef != "" && r.Header.Get(webRouteRefHeader) == "" {
			writeProjectProblem(w, instance, http.StatusForbidden, uiprotocol.CodeAccessDenied, "fixture route")
			return
		}
		if args.GoalRouteRef != "" && args.BudgetApproval == "" {
			writeProjectJSON(w, uiprotocol.ChatOut{
				Base:   uiprotocol.Base{APIVersion: uiprotocol.APIVersion, RequestID: args.RequestID, InstanceID: session.InstanceID},
				Budget: &uiprotocol.BudgetQuote{ApprovalID: "fixture-approval", NeedsConfirmation: true},
			})
			return
		}
		accepted.Add(1)
		writeProjectJSON(w, uiprotocol.ChatOut{
			GoalRouteRef:  args.GoalRouteRef,
			Base:          uiprotocol.Base{APIVersion: uiprotocol.APIVersion, RequestID: args.RequestID, InstanceID: session.InstanceID},
			LastCommandID: args.CommandID, AgentRef: args.AgentRef, ConversationRef: "goal-conversation", Stage: "starting",
		})
	}))
	defer upstream.Close()
	bind := func(info webProjectInfo) webProjectBinding {
		client, err := uiclient.New(uiclient.Config{URL: upstream.URL, InstanceID: instance, Token: syntheticCredential})
		if err != nil {
			t.Fatal(err)
		}
		bound, err := client.BindProjectWeb(info.WorkspaceID)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(bound.CloseIdleProjectWebConnections)
		return webProjectBinding{info: info, client: bound, origin: upstream.URL}
	}
	creator.client, creator.origin = bind(creator.info).client, upstream.URL
	block, _ := aes.NewCipher(make([]byte, 32))
	seal, _ := cipher.NewGCMWithRandomNonce(block)
	hub := &webProjectsHandler{creator: &creator, seal: seal, info: []webProjectInfo{target, other},
		projects: map[string]webProjectBinding{target.ID: bind(target), other.ID: bind(other)}}
	server := httptest.NewUnstartedServer(hub)
	hub.host = server.Listener.Addr().String()
	hub.origin = "http://" + hub.host
	server.Start()
	defer server.Close()
	request := func(client *http.Client, method, path, csrf, ref, body string, status int) []byte {
		t.Helper()
		req, err := http.NewRequest(method, server.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Origin", server.URL)
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		req.Header.Set("Content-Type", "application/json")
		if csrf != "" {
			req.Header.Set(backend.WebCSRFHeader, csrf)
		}
		if ref != "" {
			req.Header.Set(webRouteRefHeader, ref)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Error(err)
			return nil
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != status {
			t.Errorf("%s got HTTP %d, want %d: %s", path, resp.StatusCode, status, raw)
		}
		return raw
	}
	newBrowser := func() *http.Client {
		jar, err := cookiejar.New(nil)
		if err != nil {
			t.Fatal(err)
		}
		client := &http.Client{Jar: jar, Timeout: 5 * time.Second}
		request(client, http.MethodGet, webProjectsPath+"list", "", "", "", 200)
		return client
	}
	session := func(client *http.Client, info webProjectInfo) string {
		raw := request(client, http.MethodPost, webProjectsPath+info.ID+"/web/session", "", "", "{}", 200)
		var result backend.WebSessionOut
		if err := json.Unmarshal(raw, &result); err != nil || result.CSRF == "" {
			t.Errorf("session unavailable: %s", raw)
		}
		return result.CSRF
	}
	a, b := newBrowser(), newBrowser()
	var creatorCSRF, targetCSRF, otherCSRF string
	var wg sync.WaitGroup
	for _, p := range []struct {
		info webProjectInfo
		out  *string
	}{{creator.info, &creatorCSRF}, {target, &targetCSRF}, {other, &otherCSRF}} {
		wg.Go(func() { *p.out = session(a, p.info) })
	}
	wg.Wait()
	foreignCSRF := session(b, target)
	request(a, http.MethodGet, webProjectsPath+"list", "", "", "", 200)
	if session(a, creator.info) != creatorCSRF || session(a, target) != targetCSRF {
		t.Fatal("refresh changed the project's authenticated session")
	}

	proposal := l4route.Result{Action: "existing", ProjectID: target.ID, Threshold: 75, Provider: provider, Model: model, Confusion: new(float64)}
	routeInput := uiprotocol.WebProjectRouteRequest{CommandID: "route-http", Objective: "继续仓库的盘点目标"}
	record := func(in uiprotocol.WebProjectRouteRequest, collect bool, expiry time.Time) string {
		t.Helper()
		var measurement *webRouteMeasurement
		if collect {
			measurement = recordProjectRouteScore(ctx, creator, in, proposal)
			if measurement == nil {
				t.Fatal("route fixture failed to record its decision")
			}
		}
		req, _ := http.NewRequest(http.MethodPost, server.URL+creator.path()+"web/route", nil)
		for _, cookie := range a.Jar.Cookies(req.URL) {
			req.AddCookie(cookie)
		}
		token, err := hub.projectCookie(req, creator)
		if err != nil {
			t.Fatal(err)
		}
		ref := hub.rememberRouteConfirmation(in, proposal, []l4route.Project{{ID: target.ID, Label: target.Label}, {ID: other.ID, Label: other.Label}}, token, hub.routeBrowser(req), expiry, measurement)
		if ref == "" {
			t.Fatal("route fixture did not issue an execution reference")
		}
		return ref
	}
	chatOn := func(client *http.Client, project webProjectInfo, active, csrf, ref string, in uiprotocol.WebProjectRouteRequest, status int) {
		t.Helper()
		body := fmt.Sprintf(`{"func_name":"ui.chat.send","func_args":{"api_version":"1","request_id":"call","expected_backend_instance_id":%q,"goal_id":%q,"agent_ref":"mcode","command_id":%q,"conversation_ref":"","text":%q}}`,
			active, project.GoalID, in.CommandID, in.Objective)
		request(client, http.MethodPost, webProjectsPath+project.ID+"/web/api", csrf, ref, body, status)
	}
	chat := func(client *http.Client, project webProjectInfo, csrf, ref string, in uiprotocol.WebProjectRouteRequest, status int) {
		t.Helper()
		chatOn(client, project, project.InstanceID, csrf, ref, in, status)
	}
	dispositions := func() int {
		t.Helper()
		receipts, err := feedback.PageHost(ctx, identity, 0, 100)
		if err != nil {
			t.Fatal(err)
		}
		count := 0
		for _, receipt := range receipts {
			if receipt.Fact.Disposition != nil {
				count++
			}
		}
		return count
	}
	ref := record(routeInput, true, time.Now().Add(time.Hour))
	initial := dispositions()
	chat(b, target, foreignCSRF, ref, routeInput, 200)
	chat(a, other, otherCSRF, ref, routeInput, 409)
	mismatch := routeInput
	mismatch.Objective = "同号另一段正文"
	chat(a, target, targetCSRF, ref, mismatch, 409)
	if dispositions() != initial || accepted.Load() != 1 {
		t.Fatal("unrelated browser or stale input affected disposition or execution")
	}
	chat(a, target, targetCSRF, ref, routeInput, 200)
	chat(a, target, targetCSRF, ref, routeInput, 200)
	if dispositions() != initial+1 {
		t.Fatal("original browser must record one disposition after receipt")
	}

	routeInput.CommandID = "target-session-rotated"
	rotated := record(routeInput, true, time.Now().Add(time.Hour))
	projectRequest, _ := http.NewRequest(http.MethodPost, server.URL+webProjectsPath+target.ID+"/web/session", nil)
	a.Jar.SetCookies(projectRequest.URL, []*http.Cookie{{Name: webProjectCookiePrefix(projectRequest.URL.Host) + target.ID, Path: webProjectsPath + target.ID + "/", MaxAge: -1}})
	replacementCSRF := session(a, target)
	if replacementCSRF == targetCSRF {
		t.Fatal("expected a replacement target session")
	}
	targetCSRF = replacementCSRF
	chat(a, target, targetCSRF, rotated, routeInput, 409)
	if dispositions() != initial+1 {
		t.Fatal("replacement session confirmed an earlier route")
	}

	routeInput.CommandID = "no-collection"
	uncollected := record(routeInput, false, time.Now().Add(time.Hour))
	chat(a, target, targetCSRF, uncollected, routeInput, 200)
	routeInput.CommandID = "expired"
	expired := record(routeInput, false, time.Now().Add(-time.Second))
	chat(a, target, targetCSRF, expired, routeInput, 409)
	routeInput.CommandID = "switch-to-managed"
	beforeHandoff := record(routeInput, false, time.Now().Add(time.Hour))
	holdRestore.Store(true)
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseRestore) }) }
	defer release()
	oldReadDone := make(chan struct{})
	go func() {
		defer close(oldReadDone)
		session(a, target)
	}()
	select {
	case <-restoreEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("waiting for the delayed session response")
	}
	transition := func(action, csrf, expected string) backend.WebHandoffOut {
		t.Helper()
		var out backend.WebHandoffOut
		raw := request(a, http.MethodPost, webProjectsPath+target.ID+"/web/handoff", csrf, "", fmt.Sprintf(`{"action":%q}`, action), 200)
		if uiprotocol.DecodeStrict(raw, &out) != nil || out.InstanceID != expected || out.CSRF == csrf {
			t.Fatalf("wrong %s response: %s", action, raw)
		}
		return out
	}
	managed := transition("switch", targetCSRF, managedInstance)
	release()
	<-oldReadDone
	chatOn(a, target, managedInstance, managed.CSRF, beforeHandoff, routeInput, 409)
	chat(b, target, foreignCSRF, beforeHandoff, routeInput, 409)
	managedRef := record(routeInput, true, time.Now().Add(time.Hour))
	if managedRef == beforeHandoff {
		t.Fatal("managed session reused the physical instance reference")
	}
	chat(a, target, managed.CSRF, managedRef, routeInput, 409)
	chatOn(a, other, managedInstance, otherCSRF, managedRef, routeInput, 409)
	if session(a, target) != managed.CSRF {
		t.Fatal("refresh changed the active managed generation")
	}
	chatOn(a, target, managedInstance, managed.CSRF, managedRef, routeInput, 200)
	if dispositions() != initial+2 {
		t.Fatal("managed receipt did not record the correctly scoped disposition")
	}
	revoked := transition("revoke", managed.CSRF, instance)
	targetCSRF = revoked.CSRF
	chat(a, target, targetCSRF, managedRef, routeInput, 409)
	chat(a, target, targetCSRF, beforeHandoff, routeInput, 409)
	manualRef := record(routeInput, false, time.Now().Add(time.Hour))
	chat(a, target, targetCSRF, manualRef, routeInput, 200)

	t.Run("bind project and goal receipts", func(t *testing.T) {
		in := routeInput
		in.CommandID, in.Objective = "goal-route-http", "另外设计独立的退货单审核"
		ref := record(in, true, time.Now().Add(time.Hour))
		path := webProjectsPath + target.ID + "/web/api"
		goalRoute := func(question string) string {
			return fmt.Sprintf(`{"func_name":"ui.goals.route","func_args":{"api_version":"1","request_id":"route","expected_backend_instance_id":%q,
				"expected_workspace_id":%q,"route_window_id":"synthetic-window","command_id":%q,"text":%q,"agent_ref":"mcode"%s}}`,
				instance, target.WorkspaceID, in.CommandID, in.Objective, question)
		}
		routedChat := func(goalID, goalRef, approval string) string {
			return fmt.Sprintf(`{"func_name":"ui.chat.send","func_args":{"api_version":"1","request_id":"chat","expected_backend_instance_id":%q,
				"route_window_id":"synthetic-window","command_id":%q,"text":%q,"agent_ref":"mcode","goal_id":%q,"goal_route_ref":%q,"budget_approval":%q}}`,
				instance, in.CommandID, in.Objective, goalID, goalRef, approval)
		}
		before, sent := dispositions(), accepted.Load()
		request(a, http.MethodPost, path, targetCSRF, ref, routedChat("goal-independent", "fixture-goal-receipt", ""), 409)
		request(b, http.MethodPost, path, foreignCSRF, ref, goalRoute(""), 409)
		request(a, http.MethodPost, path, targetCSRF, ref, goalRoute(""), 200)
		chat(a, target, targetCSRF, ref, in, 409)
		request(a, http.MethodPost, path, targetCSRF, ref, goalRoute(`,"question_id":"fixture-question","option_id":"new"`), 200)
		request(a, http.MethodPost, path, targetCSRF, ref, routedChat(target.GoalID, "fixture-goal-receipt", ""), 409)
		request(a, http.MethodPost, path, targetCSRF, ref, routedChat("goal-independent", "wrong-receipt", ""), 409)
		request(a, http.MethodPost, path, targetCSRF, "", routedChat("goal-independent", "fixture-goal-receipt", ""), 403)
		request(a, http.MethodPost, path, targetCSRF, ref, routedChat("goal-independent", "fixture-goal-receipt", ""), 200)
		if accepted.Load() != sent || dispositions() != before || goalRouteCalls.Load() != 2 {
			t.Fatal("a question, target receipt or budget quote was treated as an accepted send")
		}
		request(a, http.MethodPost, path, targetCSRF, ref, routedChat("goal-independent", "fixture-goal-receipt", "fixture-approval"), 200)
		if accepted.Load() != sent+1 || dispositions() != before+1 {
			t.Fatal("the independent goal did not confirm the project disposition")
		}
	})
	routeInput.CommandID = "candidate-changed"
	changed := record(routeInput, false, time.Now().Add(time.Hour))
	hub.mu.Lock()
	hub.info[1].Label = "改变候选标签"
	hub.mu.Unlock()
	beforeManual := accepted.Load()
	chat(a, target, targetCSRF, changed, routeInput, 409)
	chat(a, target, targetCSRF, "", routeInput, 200)
	if accepted.Load() != beforeManual+1 || dispositions() != initial+3 {
		t.Fatal("manual selection or collection opt-out was coupled to measurement")
	}
}
