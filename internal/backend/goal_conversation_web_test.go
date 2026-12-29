package backend

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"teda/internal/conversation"
	"teda/internal/goalbook"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

type goalWebFixture struct {
	instance  string
	workspace string
	origin    string
	client    *uiclient.ProjectWebClient
	cookie    *http.Cookie
	csrf      string
	goal      goalbook.Goal
}

func newGoalWebFixture(t *testing.T, workspace string, adviser *conversation.AdviserSandboxConfig) goalWebFixture {
	t.Helper()
	state := t.TempDir()
	svc, err := New(Config{
		Workspace: t.TempDir(), WorkspaceID: workspace, StateDir: state, Token: goalConversationFixtureToken,
		ChatGoalAdviser: true, AdviserSandbox: adviser, BudgetSettingsPath: filepath.Join(state, "budget.json"),
	})
	if err != nil {
		t.Fatal(err)
	}
	st, prob := svc.openBoardStore()
	if prob != nil {
		t.Fatal(prob)
	}
	topic, _, err := st.CreateTopic(goalbook.CreateTopicInput{Title: "项目试验"})
	if err != nil {
		t.Fatal(err)
	}
	goal, _, err := st.CreateGoal(goalbook.CreateGoalInput{ID: goalConversationFixtureID, TopicID: topic.ID, Title: "项目目标"})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(nil)
	server.Config.Handler = svc.Handler(HandlerOptions{Address: server.Listener.Addr().String()})
	server.Start()
	client, err := uiclient.New(uiclient.Config{URL: server.URL, InstanceID: svc.InstanceID(), Token: goalConversationFixtureToken})
	if err != nil {
		t.Fatal(err)
	}
	bound, err := client.BindProjectWeb(workspace)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		bound.CloseIdleProjectWebConnections()
		server.Close()
		svc.Close()
	})
	session, cookie, err := bound.CreateProjectWebSession(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return goalWebFixture{
		instance: svc.InstanceID(), workspace: workspace, origin: server.URL, client: bound, goal: goal,
		cookie: cookie, csrf: session.CSRF,
	}
}

func (f goalWebFixture) call(t *testing.T, name string, args json.RawMessage, cookie *http.Cookie, csrf, revision string) (int, []byte) {
	t.Helper()
	body, err := json.Marshal(webAPIRequest{FuncName: name, FuncArgs: args})
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, f.origin+"/web/api", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", f.origin)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	if csrf != "" {
		req.Header.Set(WebCSRFHeader, csrf)
	}
	if revision != "" {
		req.Header.Set(uiprotocol.UIRevisionHeader, revision)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	resp, err := f.client.ProjectWebRequest(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, raw
}
