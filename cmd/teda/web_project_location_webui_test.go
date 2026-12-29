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
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"teda/internal/backend"
	"teda/internal/uiprotocol"
)

func TestWebDefaultProjectLocation(t *testing.T) {
	bin := buildWebUIBackendBinary(t)
	isolateWebCmdEnv(t)
	home := os.Getenv("HOME")
	t.Chdir(t.TempDir())
	args := []string{"-a", "127.0.0.1:" + strconv.Itoa(unusedWebTestPort(t))}
	origin, stop := startWebProjectCreation(t, bin, args)
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Jar: jar, Timeout: 12 * time.Second}
	request := func(method, path, csrf string, body []byte, want int) []byte {
		t.Helper()
		req, err := http.NewRequest(method, origin+path, strings.NewReader(string(body)))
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
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != want {
			t.Fatalf("%s %s: status = %d, want %d, err = %v, body = %s", method, path, resp.StatusCode, want, err, raw)
		}
		return raw
	}
	list := func(want int, state string) webProjectInfo {
		t.Helper()
		raw := request(http.MethodGet, webProjectsPath+"list", "", nil, http.StatusOK)
		var out webProjectListResponse
		if uiprotocol.DecodeStrict(raw, &out) != nil || len(out.Projects) != want || out.Creator == nil || out.Creator.Location == nil ||
			out.Creator.Location.State != state || out.Creator.Location.Ref == "" || strings.Contains(string(raw), home) {
			t.Fatalf("列表没有正确的工程位置：%s", raw)
		}
		return *out.Creator
	}
	session := func(p webProjectInfo) string {
		t.Helper()
		raw := request(http.MethodPost, webProjectsPath+p.ID+"/web/session", "", []byte("{}"), http.StatusOK)
		var out backend.WebSessionOut
		if uiprotocol.DecodeStrict(raw, &out) != nil || out.CSRF == "" || out.InstanceID != p.InstanceID {
			t.Fatalf("无法打开隔离创建会话：%s", raw)
		}
		return out.CSRF
	}
	post := func(p webProjectInfo, csrf string, in uiprotocol.WebProjectCreateRequest, want int) []byte {
		t.Helper()
		raw, err := json.Marshal(in)
		if err != nil {
			t.Fatal(err)
		}
		return request(http.MethodPost, webProjectsPath+p.ID+"/web/create", csrf, raw, want)
	}
	assertAbsent := func(path string) {
		t.Helper()
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("路径 %s 应尚未创建：%v", path, err)
		}
	}
	preference := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "teda", "web-projects", "location.json")
	defaultRoot := filepath.Join(home, "TEDA-Projects")
	first := list(0, "suggested")
	if first.Location.Label != "~/TEDA-Projects" {
		t.Fatalf("错误的默认建议：%+v", first.Location)
	}
	csrf := session(first)
	apiPath := webProjectsPath + first.ID + "/web/api"
	capsRequest := []byte(`{"func_name":"ui.capabilities.get","func_args":{"api_version":"1","request_id":"creator-capabilities"}}`)
	var caps uiprotocol.CapabilitiesOut
	raw := request(http.MethodPost, apiPath, csrf, capsRequest, http.StatusOK)
	if uiprotocol.DecodeStrict(raw, &caps) != nil || caps.Workspace == nil || caps.Workspace.WorkspaceID != first.WorkspaceID ||
		!slices.Equal(caps.Functions, []string{uiprotocol.FuncCapabilitiesGet, uiprotocol.FuncManagersRead}) {
		t.Fatalf("空项目页能力有误：%s", raw)
	}
	for _, view := range []uiprotocol.ManagerView{uiprotocol.ManagerViewMCP, uiprotocol.ManagerViewBSP} {
		args := webManagersArgs(first, string(view), view)
		raw := request(http.MethodPost, apiPath, csrf, webManagersRequest(t, args), http.StatusOK)
		var out uiprotocol.ManagersReadOut
		if uiprotocol.DecodeStrict(raw, &out) != nil || out.RequestID != args.RequestID || out.InstanceID != first.InstanceID ||
			out.WorkspaceID != first.WorkspaceID || strings.Contains(string(raw), home) {
			t.Fatalf("空项目页目录归属有误：%s", raw)
		}
		switch view {
		case uiprotocol.ManagerViewMCP:
			if out.MCP == nil || out.BSP != nil || out.MCP.Agents == nil || len(out.MCP.Agents) != 0 || len(out.MCP.Services) == 0 {
				t.Fatalf("空项目页的 MCP 目录有误：%s", raw)
			}
			for _, service := range out.MCP.Services {
				if !strings.HasPrefix(service.ID, "catalog-") || len(service.Tools) == 0 || len(service.Tools[0].InputSchema) == 0 {
					t.Fatalf("静态 MCP 服务的声明有误：%+v", service)
				}
			}
		case uiprotocol.ManagerViewBSP:
			if out.BSP == nil || out.MCP != nil || out.BSP.WorkspaceID != first.WorkspaceID || len(out.BSP.Presets) == 0 ||
				len(out.BSP.Targets)+len(out.BSP.Bindings)+len(out.BSP.Releases) != 0 ||
				out.BSP.CatalogStatus != uiprotocol.BSPInventoryUninitialized || out.BSP.TargetsStatus != uiprotocol.BSPInventoryUninitialized {
				t.Fatalf("空项目页的 BSP 目录有误：%s", raw)
			}
		}
	}
	managerArgs := webManagersArgs(first, "creator-guards", uiprotocol.ManagerViewMCP)
	managerBody := webManagersRequest(t, managerArgs)
	request(http.MethodPost, apiPath, "wrong", managerBody, http.StatusForbidden)
	foreign := managerArgs
	foreign.WorkspaceID = "other-project"
	request(http.MethodPost, apiPath, csrf, webManagersRequest(t, foreign), http.StatusForbidden)
	old := managerArgs
	old.ExpectedBackendInstanceID = "old-instance"
	request(http.MethodPost, apiPath, csrf, webManagersRequest(t, old), http.StatusConflict)
	invalidBody := strings.Replace(string(managerBody), `"view":"mcp"`, `"view":"mcp","scope":"elsewhere"`, 1)
	request(http.MethodPost, apiPath, csrf, []byte(invalidBody), http.StatusBadRequest)
	duplicateBody := strings.Replace(string(managerBody), `"func_name":`, `"func_name":"ui.managers.read","func_name":`, 1)
	request(http.MethodPost, apiPath, csrf, []byte(duplicateBody), http.StatusBadRequest)
	list(0, "suggested")
	threshold, err := json.Marshal(webRouteThreshold{InstanceID: first.InstanceID, WorkspaceID: first.WorkspaceID, Threshold: 100})
	if err != nil {
		t.Fatal(err)
	}
	request(http.MethodPost, webProjectsPath+first.ID+"/web/route-threshold", csrf, threshold, http.StatusOK)
	input := uiprotocol.WebProjectCreateRequest{
		WorkspaceID: first.WorkspaceID, InstanceID: first.InstanceID,
		CommandID: "first", Label: "气象沙盘", Objective: "做一个合成的气象沙盘。",
	}
	post(first, csrf, input, http.StatusBadRequest)
	input.LocationRef, input.LocationName = first.Location.Ref, "个人工程"
	post(first, "wrong", input, http.StatusForbidden)
	stale := input
	stale.InstanceID = "other-instance"
	post(first, csrf, stale, http.StatusConflict)
	stale = input
	stale.CommandID = "bad/command"
	post(first, csrf, stale, http.StatusBadRequest)
	stale = input
	stale.LocationName = "../other"
	post(first, csrf, stale, http.StatusBadRequest)
	customRoot := filepath.Join(home, input.LocationName)
	assertAbsent(defaultRoot)
	assertAbsent(customRoot)
	assertAbsent(preference)

	create := func(p webProjectInfo, csrf string, input uiprotocol.WebProjectCreateRequest) webProjectInfo {
		t.Helper()
		raw := post(p, csrf, input, http.StatusOK)
		var out webProjectCreateResponse
		if uiprotocol.DecodeStrict(raw, &out) != nil || out.Location == nil ||
			out.Location.State != "saved" || out.Location.Label != "~/个人工程" ||
			out.GoalID == "" || out.Project.GoalID != out.GoalID || strings.Contains(string(raw), home) {
			t.Fatalf("错误的选址及创建回执：%s", raw)
		}
		if info, err := os.Stat(filepath.Join(customRoot, out.Project.Folder)); err != nil || !info.IsDir() {
			t.Fatalf("工程没有落在已确认位置：%v", err)
		}
		return out.Project
	}
	one := create(first, csrf, input)
	if repeat := create(first, csrf, input); repeat != one {
		t.Fatalf("首笔重发改变了工程：%+v vs %+v", repeat, one)
	}
	saved := list(1, "saved")
	stale = input
	stale.CommandID, stale.LocationName = "other-command", "其他位置"
	raw = post(saved, csrf, stale, http.StatusConflict)
	if !strings.Contains(string(raw), uiprotocol.CodeProjectLocationConflict) {
		t.Fatalf("位置冲突缺少可识别的错误码：%s", raw)
	}
	assertAbsent(filepath.Join(home, "其他位置"))
	assertAbsent(defaultRoot)
	if _, err := os.Stat(preference); err != nil {
		t.Fatal(err)
	}
	stop()

	origin, stop = startWebProjectCreation(t, bin, args)
	saved = list(1, "saved")
	if saved.RouteThreshold == nil || *saved.RouteThreshold != 100 {
		t.Fatalf("默认工作台重启后未保留归属评分阈值：%+v", saved)
	}
	restartedArgs := webManagersArgs(saved, "after-restart", uiprotocol.ManagerViewMCP)
	request(http.MethodPost, apiPath, csrf, webManagersRequest(t, restartedArgs), http.StatusForbidden)
	csrf = session(saved)
	request(http.MethodPost, apiPath, csrf, webManagersRequest(t, restartedArgs), http.StatusOK)
	input.InstanceID, input.WorkspaceID = saved.InstanceID, saved.WorkspaceID
	replayed := create(saved, csrf, input)
	if replayed.Folder != one.Folder || replayed.GoalID != one.GoalID || replayed.ID != one.ID {
		t.Fatalf("重启重发改变工程或目标：%+v vs %+v", replayed, one)
	}
	input.CommandID, input.LocationRef, input.LocationName = "second", "", ""
	two := create(saved, csrf, input)
	if two.ID == one.ID || two.GoalID == one.GoalID {
		t.Fatalf("第二个请求复用了第一个工程或目标：%+v", two)
	}
	list(2, "saved")
	stop()

	moved := filepath.Join(home, "moved")
	if err := os.Rename(customRoot, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(moved, customRoot); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	err = runWebWithOptions(ctx, nil, webRunOptions{Binary: bin, Out: io.Discard})
	if err == nil || !strings.Contains(err.Error(), "无法核验") {
		t.Fatalf("重启后接入被替换的工程父目录：%v", err)
	}
}
