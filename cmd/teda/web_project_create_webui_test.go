//go:build webui && !windows

package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"teda/internal/backend"
	"teda/internal/backendlaunch"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

func TestWebProjectCreationRealWebUI(t *testing.T) {
	bin := buildWebUIBackendBinary(t)
	isolateWebCmdEnv(t)
	t.Setenv("TEDA_STATE_DIR", "")
	t.Setenv("TEDA_BACKEND_BINARY", bin)
	t.Setenv("TEDA_CODING_ISOLATION", "docker")
	writeGoalTestMcodeConfig(t, os.Getenv("HOME"), "project-fixture", "fixture-model", "https://fixture.invalid/v1", true)
	parent := t.TempDir()
	if err := os.Mkdir(filepath.Join(parent, "既有目录"), 0o700); err != nil {
		t.Fatal(err)
	}
	args := []string{"-c", writeWebTestConfig(t, map[string]any{"addr": "127.0.0.1:0", "projects_root": parent})}
	start := func() (string, func()) { return startWebProjectCreation(t, bin, args) }
	origin, stop := start()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Jar: jar, Timeout: 12 * time.Second}
	send := func(method, path, body, csrf string, edit func(*http.Request), want int) []byte {
		t.Helper()
		req, err := http.NewRequest(method, origin+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		if method == http.MethodPost {
			req.Header.Set("Origin", origin)
			req.Header.Set("Content-Type", "application/json")
		}
		if csrf != "" {
			req.Header.Set(backend.WebCSRFHeader, csrf)
		}
		if edit != nil {
			edit(req)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != want {
			t.Fatalf("%s %s: status=%d want=%d err=%v body=%s", method, path, resp.StatusCode, want, err, raw)
		}
		return raw
	}
	directory := func(want int) ([]webProjectInfo, webProjectInfo) {
		t.Helper()
		raw := send(http.MethodGet, webProjectsPath+"list", "", "", nil, http.StatusOK)
		var list webProjectListResponse
		if uiprotocol.DecodeStrict(raw, &list) != nil || list.Projects == nil || len(list.Projects) != want ||
			list.Creator == nil || list.Creator.Label != "新建项目" || list.Creator.ID == "" || list.Creator.InstanceID == "" || list.Creator.WorkspaceID == "" || strings.Contains(string(raw), parent) {
			t.Fatalf("错误的创建入口列表：%s", raw)
		}
		return list.Projects, *list.Creator
	}
	session := func(p webProjectInfo) string {
		t.Helper()
		raw := send(http.MethodPost, webProjectsPath+p.ID+"/web/session", "{}", "", nil, http.StatusOK)
		var out backend.WebSessionOut
		if uiprotocol.DecodeStrict(raw, &out) != nil || out.CSRF == "" || out.InstanceID != p.InstanceID || out.Handoff != nil {
			t.Fatalf("错误的工程会话：%s", raw)
		}
		return out.CSRF
	}
	_, creator := directory(0)
	creatorPath := webProjectsPath + creator.ID + "/web/"
	creatorCSRF := session(creator)
	for _, endpoint := range []string{"managed/preflight", "managed/prepare", "handoff", "admin"} {
		send(http.MethodPost, creatorPath+endpoint, "{}", creatorCSRF, nil, http.StatusNotFound)
	}
	if creator.RouteThreshold == nil || *creator.RouteThreshold != 75 {
		t.Fatalf("默认归属评分阈值错误：%+v", creator)
	}
	thresholdBody, err := json.Marshal(webRouteThreshold{InstanceID: creator.InstanceID, WorkspaceID: creator.WorkspaceID, Threshold: 0})
	if err != nil {
		t.Fatal(err)
	}
	send(http.MethodPost, creatorPath+"route-threshold", string(thresholdBody), "wrong", nil, http.StatusForbidden)
	for _, raw := range []string{
		strings.Replace(string(thresholdBody), `"threshold":0`, `"threshold":null`, 1),
		strings.Replace(string(thresholdBody), `"threshold":0`, `"threshold":0,"threshold":100`, 1),
		strings.Replace(string(thresholdBody), `"threshold":0`, `"threshold":101`, 1),
		strings.Replace(string(thresholdBody), `"threshold":0`, `"threshold":2.5`, 1),
	} {
		send(http.MethodPost, creatorPath+"route-threshold", raw, creatorCSRF, nil, http.StatusBadRequest)
	}
	send(http.MethodPost, creatorPath+"route-threshold", strings.Replace(string(thresholdBody), creator.WorkspaceID, "other-project", 1), creatorCSRF, nil, http.StatusForbidden)
	send(http.MethodPost, creatorPath+"route-threshold", strings.Replace(string(thresholdBody), creator.InstanceID, "other-instance", 1), creatorCSRF, nil, http.StatusConflict)
	rawThreshold := send(http.MethodPost, creatorPath+"route-threshold", string(thresholdBody), creatorCSRF, nil, http.StatusOK)
	if string(thresholdBody) != strings.TrimSpace(string(rawThreshold)) {
		t.Fatalf("归属评分阈值回执错误：%s", rawThreshold)
	}
	_, configured := directory(0)
	if configured.RouteThreshold == nil || *configured.RouteThreshold != 0 {
		t.Fatalf("配置后列表阈值错误：%+v", configured)
	}
	routeBody, _ := json.Marshal(uiprotocol.WebProjectRouteRequest{InstanceID: creator.InstanceID, WorkspaceID: creator.WorkspaceID, Objective: "新建气象沙盘"})
	send(http.MethodPost, creatorPath+"route", string(routeBody[:len(routeBody)-1])+`,"threshold":100}`, creatorCSRF, nil, http.StatusBadRequest)
	caps := `{"func_name":"ui.capabilities.get","func_args":{"api_version":"1","request_id":"caps"}}`
	board := `{"func_name":"ui.board.get","func_args":{"api_version":"1","request_id":"board"}}`
	send(http.MethodPost, creatorPath+"api", caps, creatorCSRF, nil, http.StatusOK)
	send(http.MethodPost, creatorPath+"api", board, creatorCSRF, nil, http.StatusForbidden)
	voice, _ := json.Marshal(uiprotocol.WebVoiceRequest{InstanceID: creator.InstanceID, WorkspaceID: creator.WorkspaceID, PCMBase64: "AAA="})
	send(http.MethodPost, creatorPath+"voice", string(voice), creatorCSRF, nil, http.StatusUnprocessableEntity)
	payload := func(command, label, objective string) string {
		t.Helper()
		raw, err := json.Marshal(uiprotocol.WebProjectCreateRequest{
			InstanceID: creator.InstanceID, WorkspaceID: creator.WorkspaceID, CommandID: command, Label: label, Objective: objective,
		})
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	objectiveA := "做一个合成的气象沙盘，先拟订离线输入和检验条件。"
	objectiveB := "做一个合成的温室记录工具，先讨论种植批次。"
	bodyA := payload("project-a", "气象沙盘", objectiveA)
	send(http.MethodPost, creatorPath+"create", bodyA, "wrong", nil, http.StatusForbidden)
	send(http.MethodPost, creatorPath+"create", bodyA, creatorCSRF, func(r *http.Request) {
		r.Header.Set("Origin", "https://other.invalid")
	}, http.StatusForbidden)
	send(http.MethodPost, creatorPath+"create", bodyA[:len(bodyA)-1]+`,"path":"../已有目录"}`, creatorCSRF, nil, http.StatusBadRequest)
	send(http.MethodPost, creatorPath+"create", strings.Replace(bodyA, creator.WorkspaceID, "other-project", 1), creatorCSRF, nil, http.StatusForbidden)
	send(http.MethodPost, creatorPath+"create", strings.Replace(bodyA, creator.InstanceID, "other-instance", 1), creatorCSRF, nil, http.StatusConflict)
	directory(0)

	create := func(body string) webProjectInfo {
		t.Helper()
		raw := send(http.MethodPost, creatorPath+"create", body, creatorCSRF, nil, http.StatusOK)
		var out webProjectCreateResponse
		if uiprotocol.DecodeStrict(raw, &out) != nil || out.InstanceID != creator.InstanceID || out.WorkspaceID != creator.WorkspaceID ||
			out.GoalID == "" || out.GoalID != out.Project.GoalID || out.Project.ID == creator.ID || out.Project.InstanceID == creator.InstanceID ||
			out.Project.WorkspaceID == creator.WorkspaceID || out.Project.Folder == "" || filepath.Base(out.Project.Folder) != out.Project.Folder {
			t.Fatalf("错误的创建回执：%s", raw)
		}
		return out.Project
	}
	a := create(bodyA)
	if repeat := create(bodyA); repeat != a {
		t.Fatalf("同命令返回了不同工程：%+v %+v", repeat, a)
	}
	send(http.MethodPost, creatorPath+"create", payload("project-a", "气象沙盘", "改变需求"), creatorCSRF, nil, http.StatusConflict)
	bodyB := payload("project-b", "", objectiveB)
	b := create(bodyB)
	if a.ID == b.ID || a.InstanceID == b.InstanceID || a.WorkspaceID == b.WorkspaceID || a.Folder == b.Folder || a.GoalID == b.GoalID {
		t.Fatalf("两次创建错误共享了绑定：%+v %+v", a, b)
	}
	checkProject := func(p webProjectInfo, objective string) {
		t.Helper()
		csrf := session(p)
		path := webProjectsPath + p.ID + "/web/"
		raw := send(http.MethodPost, path+"api", board, csrf, nil, http.StatusOK)
		var out uiprotocol.BoardOut
		if uiprotocol.DecodeStrict(raw, &out) != nil || out.InstanceID != p.InstanceID || out.Workspace == nil || out.Workspace.WorkspaceID != p.WorkspaceID ||
			len(out.Topics) != 1 || len(out.Goals) != 1 || out.Goals[0].ID != p.GoalID || out.Goals[0].Objective != objective || out.Goals[0].CurrentTask != nil {
			t.Fatalf("错误的目标归属或启动了任务：%s", raw)
		}

		if err := os.WriteFile(filepath.Join(parent, p.Folder, "交付.md"), []byte(objective), 0600); err != nil {
			t.Fatal(err)
		}
		resource, _ := json.Marshal(uiprotocol.WebResourceRequest{InstanceID: p.InstanceID, WorkspaceID: p.WorkspaceID, Action: "read", Target: "交付.md"})
		if raw := send(http.MethodPost, path+"resource", string(resource), csrf, nil, http.StatusOK); string(raw) != objective {
			t.Fatalf("created project resource %s", raw)
		}
		send(http.MethodPost, path+"create", bodyA, csrf, nil, http.StatusNotFound)
	}
	checkProject(a, objectiveA)
	checkProject(b, objectiveB)
	directory(2)
	stop()

	// The same browser may still hold cookies scoped to the stable project paths.
	origin, stop = start()
	projects, restoredCreator := directory(2)
	if restoredCreator.ID != creator.ID || restoredCreator.WorkspaceID != creator.WorkspaceID {
		t.Fatalf("重启后创建入口换了工作空间：%+v %+v", creator, restoredCreator)
	}
	if restoredCreator.RouteThreshold == nil || *restoredCreator.RouteThreshold != 0 {
		t.Fatalf("重启后未保留归属评分阈值：%+v", restoredCreator)
	}
	creator = restoredCreator
	creatorCSRF = session(creator)
	reopened := make(map[string]webProjectInfo)
	for _, prior := range []struct {
		p                         webProjectInfo
		objective, command, label string
	}{{a, objectiveA, "project-a", "气象沙盘"}, {b, objectiveB, "project-b", ""}} {
		restored := create(payload(prior.command, prior.label, prior.objective))
		if restored.ID != prior.p.ID || restored.WorkspaceID != prior.p.WorkspaceID || restored.Folder != prior.p.Folder || restored.GoalID != prior.p.GoalID {
			t.Fatalf("重启后的回放改变工程或目标：%+v %+v", prior.p, restored)
		}
		checkProject(restored, prior.objective)
		reopened[prior.p.ID] = restored
	}
	projectA, projectB := reopened[a.ID], reopened[b.ID]
	pathA := webProjectsPath + projectA.ID + "/web/"
	pathB := webProjectsPath + projectB.ID + "/web/"
	var base backend.WebSessionOut
	if uiprotocol.DecodeStrict(send(http.MethodPost, pathA+"session", "{}", "", nil, http.StatusOK), &base) != nil || base.CSRF == "" {
		t.Fatal("恢复原工程会话失败")
	}
	csrfB := func() string {
		var current backend.WebSessionOut
		if uiprotocol.DecodeStrict(send(http.MethodPost, pathB+"session", "{}", "", nil, http.StatusOK), &current) != nil || current.CSRF == "" {
			t.Fatal("另一个工程的会话无效")
		}
		return current.CSRF
	}()
	paths, err := backendlaunch.LocateManaged(filepath.Join(parent, a.Folder))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { killTestManagedBackend(paths.ConfigPath) })
	assertions := []backend.WebManagedAssertion{{Kind: "file_contains", Path: "交付.md", Text: "气象沙盘"}}
	preBody, _ := json.Marshal(backend.WebManagedPreflightRequest{Profile: "mcode", Isolation: "docker", Assertions: assertions})
	send(http.MethodPost, pathA+"managed/preflight", string(preBody), csrfB, nil, http.StatusForbidden)
	var pre backend.WebManagedPreflightOut
	preRaw := send(http.MethodPost, pathA+"managed/preflight", string(preBody), base.CSRF, nil, http.StatusOK)
	if uiprotocol.DecodeStrict(preRaw, &pre) != nil || !pre.Ready || pre.Registered || pre.Running || pre.PlanDigest == "" || pre.WorkspaceID != a.WorkspaceID {
		t.Fatalf("新工程受管预检错误：%s", preRaw)
	}
	prepare := func(workspace, digest string) string {
		raw, _ := json.Marshal(backend.WebManagedPrepareRequest{Profile: "mcode", Isolation: "docker", Assertions: assertions, WorkspaceID: workspace, PlanDigest: digest})
		return string(raw)
	}
	send(http.MethodPost, pathA+"managed/prepare", prepare(b.WorkspaceID, pre.PlanDigest), base.CSRF, nil, http.StatusForbidden)
	send(http.MethodPost, pathA+"managed/prepare", prepare(a.WorkspaceID, "stale"), base.CSRF, nil, http.StatusBadRequest)
	send(http.MethodPost, pathA+"managed/prepare", strings.Replace(prepare(a.WorkspaceID, pre.PlanDigest), "{", `{"workspace_path":"/synthetic/path",`, 1), base.CSRF, nil, http.StatusBadRequest)
	if _, err := os.Stat(paths.ConfigPath); !os.IsNotExist(err) {
		t.Fatal("预检或被拒绝的准备已写入工程配置")
	}
	var prepared backend.WebManagedPrepareOut
	preparedRaw := send(http.MethodPost, pathA+"managed/prepare", prepare(a.WorkspaceID, pre.PlanDigest), base.CSRF, nil, http.StatusOK)
	if uiprotocol.DecodeStrict(preparedRaw, &prepared) != nil || !prepared.Registered || !prepared.Running ||
		prepared.InstanceID == "" || prepared.InstanceID == base.InstanceID || prepared.WorkspaceID != a.WorkspaceID || prepared.ConfigRevision == "" {
		t.Fatalf("新工程受管准备错误：%s", preparedRaw)
	}
	switchBody, _ := json.Marshal(map[string]string{"action": "switch", "expected_instance_id": prepared.InstanceID, "expected_config_revision": prepared.ConfigRevision})
	send(http.MethodPost, pathA+"handoff", strings.Replace(string(switchBody), prepared.ConfigRevision, "stale", 1), base.CSRF, nil, http.StatusConflict)
	send(http.MethodPost, pathA+"handoff", strings.Replace(string(switchBody), prepared.InstanceID, b.InstanceID, 1), base.CSRF, nil, http.StatusConflict)
	var switched backend.WebHandoffOut
	switchedRaw := send(http.MethodPost, pathA+"handoff", string(switchBody), base.CSRF, nil, http.StatusOK)
	if uiprotocol.DecodeStrict(switchedRaw, &switched) != nil || !switched.Switched || switched.CSRF == base.CSRF ||
		switched.PreviousInstanceID != base.InstanceID || switched.InstanceID != prepared.InstanceID || switched.Handoff == nil || switched.Handoff.WorkspaceID != a.WorkspaceID {
		t.Fatalf("新工程受管交接回执错误：%s", switchedRaw)
	}
	send(http.MethodPost, pathA+"api", board, base.CSRF, nil, http.StatusForbidden)
	var restored backend.WebSessionOut
	restoredRaw := send(http.MethodPost, pathA+"session", "{}", "", nil, http.StatusOK)
	if uiprotocol.DecodeStrict(restoredRaw, &restored) != nil || restored.CSRF != switched.CSRF || restored.InstanceID != switched.InstanceID ||
		!restored.ExpiresAt.Equal(switched.ExpiresAt) || restored.Handoff == nil || restored.Handoff.State != backend.WebManagedStateActive {
		t.Fatalf("刷新未恢复当前受管会话：%s", restoredRaw)
	}
	var managedBoard uiprotocol.BoardOut
	managedRaw := send(http.MethodPost, pathA+"api", board, switched.CSRF, nil, http.StatusOK)
	if uiprotocol.DecodeStrict(managedRaw, &managedBoard) != nil || managedBoard.InstanceID != switched.InstanceID || managedBoard.Workspace == nil ||
		managedBoard.Workspace.WorkspaceID != a.WorkspaceID || len(managedBoard.Goals) != 1 || managedBoard.Goals[0].ID != a.GoalID || managedBoard.Goals[0].CurrentTask != nil {
		t.Fatalf("受管实例未读回同一目标：%s", managedRaw)
	}
	startDenied := `{"func_name":"ui.goals.start","func_args":{"api_version":"1","request_id":"unauthorized-start","expected_backend_instance_id":"` + switched.InstanceID + `","confirmed":false}}`
	denial := send(http.MethodPost, pathA+"api", startDenied, switched.CSRF, nil, http.StatusForbidden)
	var refused uiprotocol.ErrorResponse
	if uiprotocol.DecodeStrict(denial, &refused) != nil || refused.InstanceID != switched.InstanceID || refused.Error.Code != uiprotocol.CodeConsentRequired {
		t.Fatalf("目标启动未经过受管实例的原生校验：%s", denial)
	}
	send(http.MethodPost, pathB+"api", board, switched.CSRF, nil, http.StatusForbidden)
	var revoked backend.WebHandoffOut
	revokedRaw := send(http.MethodPost, pathA+"handoff", `{"action":"revoke"}`, switched.CSRF, nil, http.StatusOK)
	if uiprotocol.DecodeStrict(revokedRaw, &revoked) != nil || !revoked.Revoked || !revoked.Switched || revoked.CSRF == switched.CSRF ||
		revoked.PreviousInstanceID != switched.InstanceID || revoked.InstanceID != base.InstanceID || revoked.Handoff == nil || revoked.Handoff.State != backend.WebManagedStatePaused {
		t.Fatalf("撤回没有清理旧实例并恢复原会话：%s", revokedRaw)
	}
	send(http.MethodPost, pathA+"api", board, switched.CSRF, nil, http.StatusForbidden)
	send(http.MethodPost, pathA+"api", board, revoked.CSRF, nil, http.StatusOK)
	var reconnected backend.WebHandoffOut
	if uiprotocol.DecodeStrict(send(http.MethodPost, pathA+"handoff", string(switchBody), revoked.CSRF, nil, http.StatusOK), &reconnected) != nil ||
		reconnected.InstanceID != switched.InstanceID || reconnected.CSRF == revoked.CSRF {
		t.Fatal("显式重新切换未绑定已核验的受管服务")
	}
	if err := os.Chmod(paths.ConfigPath, 0644); err != nil {
		t.Fatal(err)
	}
	drift := send(http.MethodPost, pathA+"api", board, reconnected.CSRF, nil, http.StatusConflict)
	if uiprotocol.DecodeStrict(drift, &refused) != nil || refused.Error.Code != uiprotocol.CodeBackendChanged {
		t.Fatalf("受管配置漂移后没有拒绝访问：%s", drift)
	}
	if err := os.Chmod(paths.ConfigPath, 0600); err != nil {
		t.Fatal(err)
	}
	send(http.MethodPost, pathA+"api", board, reconnected.CSRF, nil, http.StatusUnauthorized)
	otherRaw := send(http.MethodPost, pathB+"api", board, csrfB, nil, http.StatusOK)
	if !strings.Contains(string(otherRaw), b.GoalID) || strings.Contains(string(otherRaw), a.GoalID) {
		t.Fatalf("受管会话切换后另一工程的目标错误：%s", otherRaw)
	}
	entries, err := os.ReadDir(parent)
	if err != nil || len(entries) != 3 || len(projects) != 2 {
		t.Fatalf("父目录不是已有目录加两个新工程：%v %v", entries, err)
	}

	outside := t.TempDir()
	projectPath := filepath.Join(parent, a.Folder)
	if err := os.Rename(projectPath, filepath.Join(parent, "moved-a")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, projectPath); err != nil {
		t.Fatal(err)
	}
	send(http.MethodPost, webProjectsPath+a.ID+"/web/session", "{}", "", nil, http.StatusConflict)
	stop()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err = runWebWithOptions(ctx, args, webRunOptions{Binary: bin, Out: io.Discard})
	if err == nil || errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "目录无法核验") {
		t.Fatalf("重启竟然接入被链接替换的工程：%v", err)
	}
	entries, err = os.ReadDir(outside)
	if err != nil || len(entries) != 0 {
		t.Fatalf("链接目标被写入：%v %v", entries, err)
	}
}

func startWebProjectCreation(t *testing.T, bin string, args []string) (string, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done, ready := make(chan error, 1), make(chan string, 1)
	go func() {
		done <- runWebWithOptions(ctx, args, webRunOptions{
			Binary: bin, Out: io.Discard,
			OnReady: func(info uiclient.WebAccessInfo, _ string, _ bool) { ready <- info.URL },
		})
	}()
	var page string
	select {
	case page = <-ready:
	case err := <-done:
		cancel()
		t.Fatalf("空白工程入口未就绪：%v", err)
	case <-time.After(15 * time.Second):
		cancel()
		t.Fatal("等待空白工程入口超时")
	}
	stopped := false
	stop := func() {
		t.Helper()
		if stopped {
			return
		}
		stopped = true
		cancel()
		if err := <-done; err != nil {
			t.Errorf("关闭工程入口：%v", err)
		}
	}
	t.Cleanup(stop)
	return strings.TrimSuffix(page, webProjectsPath), stop
}
