//go:build webui && !windows

package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"teda/internal/backend"
	"teda/internal/uiprotocol"
)

func TestWebDefaultTrashAcrossRestart(t *testing.T) {
	testWebTrashAcrossRestart(t, false)
}

func TestWebProjectsRootTrashAcrossRestart(t *testing.T) {
	testWebTrashAcrossRestart(t, true)
}

func testWebTrashAcrossRestart(t *testing.T, explicitRoot bool) {
	t.Helper()
	bin := buildWebUIBackendBinary(t)
	isolateWebCmdEnv(t)
	t.Setenv("TEDA_CODING_ISOLATION", "docker")
	t.Chdir(t.TempDir())
	parent := filepath.Join(os.Getenv("HOME"), "trash-fixtures")
	var rootArgs []string
	if explicitRoot {
		parent = t.TempDir()
		rootArgs = []string{"-c", writeWebTestConfig(t, map[string]any{"projects_root": parent})}
	}
	start := func() (string, func()) {
		args := []string{"-a", "127.0.0.1:" + strconv.Itoa(unusedWebTestPort(t))}
		return startWebProjectCreation(t, bin, append(args, rootArgs...))
	}
	origin, stop := start()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Jar: jar, Timeout: 12 * time.Second}
	request := func(path, csrf string, body any, want int) []byte {
		t.Helper()
		var req *http.Request
		var err error
		if body == nil {
			req, err = http.NewRequest(http.MethodGet, origin+path, nil)
		} else {
			raw, marshalErr := json.Marshal(body)
			if marshalErr != nil {
				t.Fatal(marshalErr)
			}
			req, err = http.NewRequest(http.MethodPost, origin+path, bytes.NewReader(raw))
		}
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		req.Header.Set(uiprotocol.UIRevisionHeader, uiprotocol.UIRevisionCurrent)
		if body != nil {
			req.Header.Set("Origin", origin)
			req.Header.Set("Content-Type", "application/json")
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
		if err != nil || resp.StatusCode != want {
			t.Fatalf("%s: got %d, want %d, read error %v, body %s", path, resp.StatusCode, want, err, raw)
		}
		return raw
	}
	list := func(count int, hadProjects bool, removed ...string) webProjectListResponse {
		t.Helper()
		var out webProjectListResponse
		raw := request(webProjectsPath+"list", "", nil, http.StatusOK)
		if err := uiprotocol.DecodeStrict(raw, &out); err != nil || out.Creator == nil ||
			len(out.Projects) != count || out.HasRealProjects != hadProjects || !slices.Equal(out.RemovedExampleIDs, removed) {
			t.Fatalf("unexpected directory %s, err=%v", raw, err)
		}
		return out
	}
	projectPath := func(p webProjectInfo) string { return webProjectsPath + p.ID + "/web/" }
	session := func(p webProjectInfo) string {
		t.Helper()
		var out backend.WebSessionOut
		raw := request(projectPath(p)+"session", "", struct{}{}, http.StatusOK)
		if err := uiprotocol.DecodeStrict(raw, &out); err != nil || out.InstanceID != p.InstanceID || out.CSRF == "" {
			t.Fatalf("unexpected session %s, err=%v", raw, err)
		}
		return out.CSRF
	}
	base := func() uiprotocol.Base {
		return uiprotocol.Base{APIVersion: uiprotocol.APIVersion, RequestID: "trash-test"}
	}
	board := func(p webProjectInfo, csrf, fn string, args any, want int) uiprotocol.BoardOut {
		t.Helper()
		raw := request(projectPath(p)+"api", csrf, map[string]any{"func_name": fn, "func_args": args}, want)
		var out uiprotocol.BoardOut
		if want == http.StatusOK {
			if err := uiprotocol.DecodeStrict(raw, &out); err != nil || out.InstanceID != p.InstanceID {
				t.Fatalf("unexpected board %s, err=%v", raw, err)
			}
		}
		return out
	}
	creator := *list(0, false).Creator
	creatorCSRF := session(creator)
	scope := webTrashScope{InstanceID: creator.InstanceID, WorkspaceID: creator.WorkspaceID}
	example := webTrashRequest{webTrashScope: scope, CommandID: "example-remove", Action: "delete_example",
		TargetID: "example-coding", ExpectedRevision: 1, Confirmed: true}
	request(projectPath(creator)+"trash/apply", "invalid", example, http.StatusForbidden)
	unknown := example
	unknown.TargetID = "example-unknown"
	request(projectPath(creator)+"trash/apply", creatorCSRF, unknown, http.StatusNotFound)
	exampleReceipt := request(projectPath(creator)+"trash/apply", creatorCSRF, example, http.StatusOK)
	if !bytes.Contains(exampleReceipt, []byte(`"revision":2`)) {
		t.Fatalf("example receipt: %s", exampleReceipt)
	}
	replay := request(projectPath(creator)+"trash/apply", creatorCSRF, example, http.StatusOK)
	if !bytes.Contains(replay, []byte(`"replayed":true`)) {
		t.Fatalf("expected replay: %s", replay)
	}
	conflict := example
	conflict.TargetID = "example-retail"
	request(projectPath(creator)+"trash/apply", creatorCSRF, conflict, http.StatusConflict)
	list(0, false, "example-coding")

	create := uiprotocol.WebProjectCreateRequest{
		InstanceID: creator.InstanceID, WorkspaceID: creator.WorkspaceID, CommandID: "create-trash-fixture",
		Objective: "回收站合成需求", Label: "合成工程",
	}
	if !explicitRoot {
		create.LocationRef, create.LocationName = creator.Location.Ref, filepath.Base(parent)
	}
	var made webProjectCreateResponse
	raw := request(projectPath(creator)+"create", creatorCSRF, create, http.StatusOK)
	if err := uiprotocol.DecodeStrict(raw, &made); err != nil || made.Project.Revision != 1 || made.GoalID == "" {
		t.Fatalf("unexpected project %s, err=%v", raw, err)
	}
	p := made.Project
	pCSRF := session(p)
	pURL, err := url.Parse(origin + projectPath(p))
	if err != nil {
		t.Fatal(err)
	}
	oldCookies := jar.Cookies(pURL)
	get := func(p webProjectInfo, csrf string, trash bool) uiprotocol.BoardOut {
		return board(p, csrf, uiprotocol.FuncBoardGet, uiprotocol.BoardGetArgs{Base: base(), Trash: trash, IncludeClosed: !trash}, http.StatusOK)
	}
	current := get(p, pCSRF, false)
	if len(current.Goals) != 1 || current.Goals[0].ID != made.GoalID {
		t.Fatalf("unexpected initial board: %+v", current.Goals)
	}
	goal := current.Goals[0]
	sibling := board(p, pCSRF, uiprotocol.FuncBoardApply, uiprotocol.BoardApplyArgs{
		Base: base(), ExpectedBackendInstanceID: p.InstanceID, Action: uiprotocol.BoardActionCreateGoal,
		CommandID: "sibling", TopicID: goal.TopicID, Title: "同工程的另一条目标",
	}, http.StatusOK)
	if sibling.Receipt == nil || sibling.Receipt.TargetID == "" {
		t.Fatalf("missing sibling receipt: %+v", sibling)
	}
	dropGoal := uiprotocol.BoardApplyArgs{
		Base: base(), ExpectedBackendInstanceID: p.InstanceID, Action: uiprotocol.BoardActionDeleteGoal,
		CommandID: "drop-goal", GoalID: goal.ID, ExpectedRevision: goal.Revision, Confirmed: true,
	}
	unconfirmed := dropGoal
	unconfirmed.Confirmed = false
	board(p, pCSRF, uiprotocol.FuncBoardApply, unconfirmed, http.StatusBadRequest)
	result := board(p, pCSRF, uiprotocol.FuncBoardApply, dropGoal, http.StatusOK)
	afterDelete := get(p, pCSRF, false)
	if result.Receipt == nil || result.Receipt.Revision != goal.Revision+1 ||
		len(afterDelete.Goals) != 1 || afterDelete.Goals[0].ID != sibling.Receipt.TargetID {
		t.Fatalf("unexpected goal removal: receipt=%+v goals=%+v", result.Receipt, afterDelete.Goals)
	}
	stale := dropGoal
	stale.CommandID = "old-update"
	stale.Confirmed = false
	stale.Action = uiprotocol.BoardActionUpdateGoal
	stale.Title = "旧页签改名"
	board(p, pCSRF, uiprotocol.FuncBoardApply, stale, http.StatusNotFound)

	ask := uiprotocol.BoardApplyArgs{
		Base: base(), ExpectedBackendInstanceID: p.InstanceID, Action: uiprotocol.BoardActionAskQuestion,
		CommandID: "pending-fixture", GoalID: sibling.Receipt.TargetID, ExpectedRevision: sibling.Receipt.Revision,
		QuestionKind: "text", Prompt: "请核对合成条件",
	}
	pending := board(p, pCSRF, uiprotocol.FuncBoardApply, ask, http.StatusOK)
	if len(pending.Goals) != 1 || pending.Goals[0].PendingQuestion == nil {
		t.Fatalf("missing pending question: %+v", pending.Goals)
	}
	project := webTrashRequest{webTrashScope: scope, CommandID: "drop-project", Action: "delete_project",
		TargetID: p.ID, ExpectedRevision: p.Revision, Confirmed: true}
	blocked := request(projectPath(creator)+"trash/apply", creatorCSRF, project, http.StatusConflict)
	var removalError uiprotocol.ErrorResponse
	if err := uiprotocol.DecodeStrict(blocked, &removalError); err != nil ||
		removalError.Error.Code != uiprotocol.CodeConflict ||
		!bytes.Contains([]byte(removalError.Error.Message), []byte("未结束")) {
		t.Fatalf("expected pending-work message, got %s (%v)", blocked, err)
	}
	list(1, true, "example-coding")
	board(p, pCSRF, uiprotocol.FuncBoardApply, uiprotocol.BoardApplyArgs{
		Base: base(), ExpectedBackendInstanceID: p.InstanceID, Action: uiprotocol.BoardActionCancelQuestion,
		CommandID: "cancel-fixture", GoalID: sibling.Receipt.TargetID, QuestionID: pending.Goals[0].PendingQuestion.ID,
	}, http.StatusOK)
	request(projectPath(creator)+"trash/apply", creatorCSRF, project, http.StatusOK)
	list(0, true, "example-coding")
	request(projectPath(p)+"session", "", struct{}{}, http.StatusNotFound)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	request(webProjectsPath+p.ID+"/", "", nil, http.StatusSeeOther)
	request(projectPath(p)+"api", "", nil, http.StatusNotFound)
	client.CheckRedirect = nil
	request(projectPath(creator)+"create", creatorCSRF, create, http.StatusConflict)

	sameListener := project
	sameListener.Action, sameListener.CommandID, sameListener.ExpectedRevision = "restore_project", "restore-same-listener", p.Revision+1
	request(projectPath(creator)+"trash/apply", creatorCSRF, sameListener, http.StatusOK)
	p = list(1, true, "example-coding").Projects[0]
	board(p, pCSRF, uiprotocol.FuncBoardGet, uiprotocol.BoardGetArgs{Base: base()}, http.StatusForbidden)
	pCSRF = session(p)
	project.CommandID, project.ExpectedRevision = "drop-before-restart", p.Revision
	request(projectPath(creator)+"trash/apply", creatorCSRF, project, http.StatusOK)
	marker := filepath.Join(parent, p.Folder, webProjectIdentityFile)
	if raw, err := os.ReadFile(marker); err != nil || string(raw) != p.ID {
		t.Fatalf("project directory marker changed: %q %v", raw, err)
	}

	oldOrigin := origin
	stop()
	origin, stop = start()
	if origin == oldOrigin {
		stop()
		origin, stop = start()
	}
	if origin == oldOrigin {
		t.Fatal("restart did not change the listener")
	}
	defer stop()
	creator = *list(0, true, "example-coding").Creator
	creatorCSRF = session(creator)
	scope = webTrashScope{InstanceID: creator.InstanceID, WorkspaceID: creator.WorkspaceID}
	raw = request(projectPath(creator)+"trash", creatorCSRF, scope, http.StatusOK)
	var trash struct {
		webTrashScope
		Projects         []webTrashEntry   `json:"projects"`
		Examples         []webTrashEntry   `json:"examples"`
		ExampleRevisions map[string]uint64 `json:"example_revisions"`
	}
	if err := uiprotocol.DecodeStrict(raw, &trash); err != nil || len(trash.Projects) != 1 || trash.Projects[0].ID != p.ID ||
		trash.Projects[0].GoalCount == nil || *trash.Projects[0].GoalCount != 1 ||
		len(trash.Examples) != 1 || trash.Examples[0].ID != "example-coding" {
		t.Fatalf("unexpected trash %s, err=%v", raw, err)
	}
	example.webTrashScope = scope
	replay = request(projectPath(creator)+"trash/apply", creatorCSRF, example, http.StatusOK)
	if !bytes.Contains(replay, []byte(`"replayed":true`)) {
		t.Fatalf("expected replay across restart: %s", replay)
	}
	project.webTrashScope = scope
	project.Action, project.CommandID = "restore_project", "restore-project"
	request(projectPath(creator)+"trash/apply", creatorCSRF, project, http.StatusConflict)
	project.ExpectedRevision = trash.Projects[0].Revision
	request(projectPath(creator)+"trash/apply", creatorCSRF, project, http.StatusOK)
	p = list(1, true, "example-coding").Projects[0]
	currentURL, err := url.Parse(origin + projectPath(p))
	if err != nil {
		t.Fatal(err)
	}
	for _, cookie := range oldCookies {
		if cookie.Name == webProjectCookiePrefix(pURL.Host)+p.ID {
			cookie.Name = webProjectCookiePrefix(currentURL.Host) + p.ID
			cookie.Path = webProjectsPath + p.ID + "/"
			jar.SetCookies(currentURL, []*http.Cookie{cookie})
		}
	}
	board(p, pCSRF, uiprotocol.FuncBoardGet, uiprotocol.BoardGetArgs{Base: base()}, http.StatusForbidden)
	pCSRF = session(p)
	active, removed := get(p, pCSRF, false), get(p, pCSRF, true)
	if len(active.Goals) != 1 || active.Goals[0].ID != sibling.Receipt.TargetID ||
		removed.TrashedGoals == nil || len(*removed.TrashedGoals) != 1 || (*removed.TrashedGoals)[0].ID != goal.ID ||
		(*removed.TrashedGoals)[0].TopicTitle != current.Topics[0].Title {
		t.Fatalf("project restoration unexpectedly changed goals: %+v %+v", active.Goals, removed.TrashedGoals)
	}
	restore := dropGoal
	restore.ExpectedBackendInstanceID = p.InstanceID
	restore.Action, restore.CommandID = uiprotocol.BoardActionRestoreGoal, "restore-goal"
	restore.ExpectedRevision = (*removed.TrashedGoals)[0].Revision
	board(p, pCSRF, uiprotocol.FuncBoardApply, restore, http.StatusOK)
	if active = get(p, pCSRF, false); len(active.Goals) != 2 {
		t.Fatalf("restored goal missing: %+v", active.Goals)
	}
	example.webTrashScope = scope
	example.Action, example.CommandID, example.ExpectedRevision = "restore_example", "restore-example", trash.ExampleRevisions["example-coding"]
	request(projectPath(creator)+"trash/apply", creatorCSRF, example, http.StatusOK)
	list(1, true)
}
