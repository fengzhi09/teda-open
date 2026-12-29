//go:build webui && !windows

package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"testing"
	"time"

	"teda/internal/backend"
	"teda/internal/uiprotocol"
)

func TestExplicitWebProjectsTrashIsProcessLocal(t *testing.T) {
	bin := buildWebUIBackendBinary(t)
	isolateWebCmdEnv(t)
	t.Setenv("TEDA_CODING_ISOLATION", "docker")
	first, second := t.TempDir(), t.TempDir()
	kept := filepath.Join(first, "fixture.txt")
	if err := os.WriteFile(kept, []byte("synthetic project file"), 0o600); err != nil {
		t.Fatal(err)
	}

	start := func() (string, func()) {
		return startWebProjectCreation(t, bin, []string{"-c", writeWebTestConfig(t, map[string]any{
			"addr": "127.0.0.1:" + strconv.Itoa(unusedWebTestPort(t)), "projects": []string{"甲=" + first, "乙=" + second},
		})})
	}
	origin, stop := start()
	newClient := func() *http.Client {
		t.Helper()
		jar, err := cookiejar.New(nil)
		if err != nil {
			t.Fatal(err)
		}
		return &http.Client{Jar: jar, Timeout: 12 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}}
	}
	client := newClient()
	request := func(path, csrf string, body any, status int) ([]byte, http.Header) {
		t.Helper()
		method := http.MethodGet
		var data []byte
		if body != nil {
			method = http.MethodPost
			var err error
			data, err = json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
		}
		req, err := http.NewRequest(method, origin+path, bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		if body != nil {
			req.Header.Set("Origin", origin)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set(uiprotocol.UIRevisionHeader, uiprotocol.UIRevisionCurrent)
		}
		if csrf != "" {
			req.Header.Set(backend.WebCSRFHeader, csrf)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != status {
			t.Fatalf("%s %s: got %d, want %d, read error %v, body %s", method, path, resp.StatusCode, status, err, raw)
		}
		return raw, resp.Header
	}
	directory := func(count int) webProjectListResponse {
		t.Helper()
		raw, _ := request(webProjectsPath+"list", "", nil, http.StatusOK)
		var out webProjectListResponse
		if err := uiprotocol.DecodeStrict(raw, &out); err != nil || out.Creator != nil || out.TrashController == nil ||
			len(out.Projects) != count || !out.HasRealProjects || len(out.RemovedExampleIDs) != 0 {
			t.Fatalf("unexpected mounted directory: %s, err=%v", raw, err)
		}
		return out
	}
	route := func(p webProjectInfo) string { return webProjectsPath + p.ID + "/web/" }
	session := func(p webProjectInfo) string {
		t.Helper()
		raw, _ := request(route(p)+"session", "", struct{}{}, http.StatusOK)
		var out backend.WebSessionOut
		if err := uiprotocol.DecodeStrict(raw, &out); err != nil || out.InstanceID != p.InstanceID || out.CSRF == "" {
			t.Fatalf("unexpected session: %s, err=%v", raw, err)
		}
		return out.CSRF
	}
	board := func(p webProjectInfo, csrf, fn string, args any, status int) uiprotocol.BoardOut {
		t.Helper()
		raw, _ := request(route(p)+"api", csrf, map[string]any{"func_name": fn, "func_args": args}, status)
		var out uiprotocol.BoardOut
		if status == http.StatusOK {
			if err := uiprotocol.DecodeStrict(raw, &out); err != nil || out.InstanceID != p.InstanceID {
				t.Fatalf("unexpected board: %s, err=%v", raw, err)
			}
		}
		return out
	}

	initial := directory(2)
	a, b := initial.Projects[0], initial.Projects[1]
	controller := *initial.TrashController
	if a.Revision != 1 || b.Revision != 1 || a.ID == b.ID || controller.ID == a.ID || controller.InstanceID != a.InstanceID {
		t.Fatalf("unexpected initial project bindings: %+v / %+v", initial.Projects, controller)
	}
	aCSRF := session(a)
	ctrlCSRF := session(controller)
	scope := webTrashScope{InstanceID: controller.InstanceID, WorkspaceID: controller.WorkspaceID}
	apply := route(controller) + "trash/apply"
	in := webTrashRequest{webTrashScope: scope, CommandID: "mount-remove-a", TargetID: a.ID,
		Action: "delete_project", ExpectedRevision: a.Revision, Confirmed: true}
	request(apply, aCSRF, in, http.StatusForbidden)
	request(route(a)+"trash/apply", aCSRF, in, http.StatusNotFound)
	request(route(controller)+"api", ctrlCSRF, struct{}{}, http.StatusNotFound)
	request(route(controller)+"resource", ctrlCSRF, struct{}{}, http.StatusNotFound)
	request(route(controller)+"create", ctrlCSRF, struct{}{}, http.StatusNotFound)
	request(route(controller)+"handoff", ctrlCSRF, struct{}{}, http.StatusNotFound)
	example := in
	example.Action, example.TargetID = "delete_example", "example-coding"
	request(apply, ctrlCSRF, example, http.StatusBadRequest)
	foreign := in
	foreign.TargetID = "p-foreign"
	request(apply, ctrlCSRF, foreign, http.StatusNotFound)
	otherScope := in
	otherScope.WorkspaceID = b.WorkspaceID
	request(apply, ctrlCSRF, otherScope, http.StatusForbidden)

	base := uiprotocol.Base{APIVersion: uiprotocol.APIVersion, RequestID: "mount-test"}
	command := func(action, id string) uiprotocol.BoardApplyArgs {
		return uiprotocol.BoardApplyArgs{Base: base, ExpectedBackendInstanceID: a.InstanceID, Action: action, CommandID: id}
	}
	topic := command(uiprotocol.BoardActionCreateTopic, "synthetic-topic")
	topic.Title = "合成议题"
	topicOut := board(a, aCSRF, uiprotocol.FuncBoardApply, topic, http.StatusOK)
	g := command(uiprotocol.BoardActionCreateGoal, "synthetic-goal")
	g.Title, g.TopicID = "合成目标", topicOut.Receipt.TargetID
	goal := board(a, aCSRF, uiprotocol.FuncBoardApply, g, http.StatusOK)
	q := command(uiprotocol.BoardActionAskQuestion, "synthetic-question")
	q.GoalID, q.QuestionKind, q.Prompt = goal.Receipt.TargetID, "text", "请核对合成条件"
	asked := board(a, aCSRF, uiprotocol.FuncBoardApply, q, http.StatusOK)
	if len(asked.Goals) != 1 || asked.Goals[0].PendingQuestion == nil {
		t.Fatalf("expected unfinished question: %+v", asked.Goals)
	}
	request(apply, ctrlCSRF, in, http.StatusConflict)
	directory(2)
	answer := command(uiprotocol.BoardActionCancelQuestion, "synthetic-cancel-question")
	answer.GoalID, answer.QuestionID = q.GoalID, asked.Goals[0].PendingQuestion.ID
	board(a, aCSRF, uiprotocol.FuncBoardApply, answer, http.StatusOK)

	request(apply, ctrlCSRF, in, http.StatusOK)
	if remaining := directory(1).Projects[0]; remaining.ID != b.ID {
		t.Fatalf("wrong project removed: %+v", remaining)
	}
	_, navigation := request(webProjectsPath+a.ID+"/", "", nil, http.StatusSeeOther)
	if navigation.Get("Location") != webProjectsPath {
		t.Fatalf("old project navigation: %v", navigation)
	}
	board(a, aCSRF, uiprotocol.FuncBoardGet, uiprotocol.BoardGetArgs{Base: base}, http.StatusNotFound)
	request(route(a)+"session", "", struct{}{}, http.StatusNotFound)
	replay, _ := request(apply, ctrlCSRF, in, http.StatusOK)
	if !bytes.Contains(replay, []byte(`"replayed":true`)) {
		t.Fatalf("expected replay: %s", replay)
	}
	in.TargetID, in.CommandID, in.ExpectedRevision = b.ID, "mount-remove-b", b.Revision
	request(apply, ctrlCSRF, in, http.StatusOK)
	directory(0)
	html, headers := request(webProjectsPath, "", nil, http.StatusOK)
	assets := regexp.MustCompile(`/web/assets/[A-Za-z0-9._-]+\.(?:js|css)`).FindAllString(string(html), -1)
	if len(assets) < 2 || headers.Get("Content-Security-Policy") == "" {
		t.Fatalf("missing protected dashboard or embedded assets: %s", html)
	}
	for _, asset := range assets {
		if raw, _ := request(asset, "", nil, http.StatusOK); len(raw) == 0 {
			t.Fatalf("empty asset: %s", asset)
		}
	}

	beforeReload := client
	client = newClient()
	ctrlCSRF = session(controller)
	trashRaw, _ := request(route(controller)+"trash", ctrlCSRF, scope, http.StatusOK)
	var trash webTrashResponse
	if err := uiprotocol.DecodeStrict(trashRaw, &trash); err != nil || len(trash.Projects) != 2 || trash.Projects[0].ID != a.ID ||
		trash.Projects[1].ID != b.ID || len(trash.Examples) != 0 || len(trash.ExampleRevisions) != 0 {
		t.Fatalf("unexpected mounted trash: %s, err=%v", trashRaw, err)
	}
	restore := in
	restore.Action, restore.CommandID, restore.TargetID = "restore_project", "restore-mount-a", a.ID
	request(apply, ctrlCSRF, restore, http.StatusConflict)
	restore.ExpectedRevision = trash.Projects[0].Revision

	originalName := first + "-moved"
	if err := os.Rename(first, originalName); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Rename(originalName, first) })
	if err := os.Mkdir(first, 0o700); err != nil {
		t.Fatal(err)
	}
	request(apply, ctrlCSRF, restore, http.StatusServiceUnavailable)
	directory(0)
	if err := os.Remove(first); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(originalName, first); err != nil {
		t.Fatal(err)
	}
	request(apply, ctrlCSRF, restore, http.StatusOK)
	restored := directory(1).Projects[0]
	if restored.ID != a.ID || restored.InstanceID != a.InstanceID || restored.Revision != 3 {
		t.Fatalf("restore did not reuse the original binding: %+v", restored)
	}
	client = beforeReload
	board(restored, aCSRF, uiprotocol.FuncBoardGet, uiprotocol.BoardGetArgs{Base: base}, http.StatusForbidden)
	freshCSRF := session(restored)
	out := board(restored, freshCSRF, uiprotocol.FuncBoardGet, uiprotocol.BoardGetArgs{Base: base}, http.StatusOK)
	if len(out.Goals) != 1 || out.Goals[0].ID != q.GoalID {
		t.Fatalf("mounted project's goal changed: %+v", out.Goals)
	}
	if data, err := os.ReadFile(kept); err != nil || string(data) != "synthetic project file" {
		t.Fatalf("mounted project's file changed: %q, %v", data, err)
	}

	stop()
	origin, stop = start()
	defer stop()
	restarted := directory(2)
	if restarted.Projects[0].Label != a.Label || restarted.Projects[1].Label != b.Label ||
		restarted.Projects[0].Revision != 1 || restarted.Projects[1].Revision != 1 ||
		restarted.TrashController.ID == controller.ID {
		t.Fatalf("old process state carried into restart: %+v", restarted)
	}
	freshController := *restarted.TrashController
	trashRaw, _ = request(route(freshController)+"trash", session(freshController), webTrashScope{
		InstanceID: freshController.InstanceID, WorkspaceID: freshController.WorkspaceID,
	}, http.StatusOK)
	if err := uiprotocol.DecodeStrict(trashRaw, &trash); err != nil || len(trash.Projects) != 0 {
		t.Fatalf("new process should have an empty trash: %s, err=%v", trashRaw, err)
	}
}
