//go:build webui && !windows

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"teda/internal/backend"
	"teda/internal/backendlaunch"
	"teda/internal/l2config"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

func buildWebUIBackendBinary(t *testing.T) string {
	t.Helper()
	binDir := t.TempDir()
	backendBin := filepath.Join(binDir, "teda-backend")
	build := exec.Command("go", "build", "-tags", "webui", "-o", backendBin, "teda/cmd/teda-backend")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build -tags webui teda-backend 失败：%v\n%s", err, string(out))
	}
	return backendBin
}

func TestWebCommandRealWebUIBackendUnregisteredPersistentBoardAndManagedReuse(t *testing.T) {
	// 先于修改 HOME 构建二进制，以沿用本机 Go 缓存，绝不触发联网下载。
	backendBin := buildWebUIBackendBinary(t)
	isolateWebCmdEnv(t)

	httpClient := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Timeout:       10 * time.Second,
	}

	// 场景一：未登记合成工程，复用本机回环临时服务，验证真实嵌入 web/dist、同源会话、持久看板、基础聊天可用、L2 执行未授权、不改配置。
	unregRoot := t.TempDir()
	t.Chdir(unregRoot)
	runUnregOnce := func(createTopic bool) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		var out bytes.Buffer
		var verifyErr error
		err := runWebWithOptions(ctx, []string{"-c", writeWebTestConfig(t, map[string]any{"current": true})}, webRunOptions{
			Out:    &out,
			Binary: backendBin,
			OnReady: func(info uiclient.WebAccessInfo, mode string, ephemeral bool) {
				defer cancel()
				if !ephemeral {
					verifyErr = errText("未登记工程应为临时本机服务")
					return
				}
				baseURL := strings.TrimSuffix(info.URL, "/web/")

				// 1. 拉取真实构建的 /web/ 与 assets/*
				docReq, _ := http.NewRequest(http.MethodGet, info.URL, nil)
				docReq.Header.Set("Sec-Fetch-Site", "none")
				docResp, err := httpClient.Do(docReq)
				if err != nil {
					verifyErr = err
					return
				}
				docBody, _ := io.ReadAll(docResp.Body)
				_ = docResp.Body.Close()
				if docResp.StatusCode != http.StatusOK || !strings.Contains(string(docBody), "TEDA 工作台") {
					verifyErr = errText("真实 /web/ 页面返回异常：" + docResp.Status)
					return
				}
				re := regexp.MustCompile(`/web/assets/[A-Za-z0-9._-]+\.(?:js|css)`)
				assets := re.FindAllString(string(docBody), -1)
				if len(assets) < 2 {
					verifyErr = errText("真实构建 index.html 缺少 JS/CSS 资源")
					return
				}
				for _, asset := range assets {
					aReq, _ := http.NewRequest(http.MethodGet, baseURL+asset, nil)
					aReq.Header.Set("Origin", baseURL)
					aReq.Header.Set("Sec-Fetch-Site", "same-origin")
					aReq.Header.Set("Referer", info.URL)
					aResp, err := httpClient.Do(aReq)
					if err != nil {
						verifyErr = err
						return
					}
					_, _ = io.Copy(io.Discard, aResp.Body)
					_ = aResp.Body.Close()
					if aResp.StatusCode != http.StatusOK {
						verifyErr = errText("加载静态资源失败：" + asset)
						return
					}
				}

				// 2. 跨源请求与源码探测必须拒绝
				evilReq, _ := http.NewRequest(http.MethodGet, info.URL, nil)
				evilReq.Header.Set("Origin", "http://evil.example")
				evilResp, err := httpClient.Do(evilReq)
				if err != nil {
					verifyErr = err
					return
				}
				_ = evilResp.Body.Close()
				if evilResp.StatusCode != http.StatusForbidden {
					verifyErr = errText("跨源 GET /web/ 应返回 403")
					return
				}
				srcResp, err := httpClient.Get(baseURL + "/web/src/App.tsx")
				if err != nil {
					verifyErr = err
					return
				}
				_ = srcResp.Body.Close()
				if srcResp.StatusCode != http.StatusNotFound {
					verifyErr = errText("源码路径 /web/src/App.tsx 应返回 404")
					return
				}

				// 3. 用同源 /web/session {} 建立会话
				sessionReq, _ := http.NewRequest(http.MethodPost, baseURL+"/web/session", strings.NewReader(`{}`))
				sessionReq.Header.Set("Content-Type", "application/json")
				sessionReq.Header.Set("Origin", baseURL)
				sessionReq.Header.Set("Sec-Fetch-Site", "same-origin")
				sessionResp, err := httpClient.Do(sessionReq)
				if err != nil {
					verifyErr = err
					return
				}
				sessionBody, _ := io.ReadAll(sessionResp.Body)
				_ = sessionResp.Body.Close()
				if sessionResp.StatusCode != http.StatusOK {
					verifyErr = errText("POST /web/session 失败：" + string(sessionBody))
					return
				}
				var sess struct {
					CSRF       string `json:"csrf"`
					InstanceID string `json:"instance_id"`
				}
				_ = json.Unmarshal(sessionBody, &sess)
				sessionCookies := sessionResp.Cookies()
				if len(sessionCookies) != 1 {
					verifyErr = errText("POST /web/session 应只下发一个会话 Cookie")
					return
				}
				cookie := sessionCookies[0]

				callWebAPI := func(funcName, argsJSON string) (int, string) {
					req, _ := http.NewRequest(http.MethodPost, baseURL+"/web/api",
						strings.NewReader(`{"func_name":"`+funcName+`","func_args":`+argsJSON+`}`))
					req.Header.Set("Content-Type", "application/json")
					req.Header.Set("Origin", baseURL)
					req.Header.Set("Sec-Fetch-Site", "same-origin")
					req.Header.Set(backend.WebCSRFHeader, sess.CSRF)
					req.Header.Set(uiprotocol.UIRevisionHeader, uiprotocol.UIRevisionCurrent)
					req.AddCookie(cookie)
					resp, err := httpClient.Do(req)
					if err != nil {
						return 0, err.Error()
					}
					body, _ := io.ReadAll(resp.Body)
					_ = resp.Body.Close()
					return resp.StatusCode, string(body)
				}

				// 4. 核对能力：看板可用、L2 执行未静默授权
				code, capsBody := callWebAPI(uiprotocol.FuncCapabilitiesGet, `{"api_version":"1","request_id":"req-cap-1"}`)
				if code != http.StatusOK {
					verifyErr = errText("ui.capabilities.get 失败：" + capsBody)
					return
				}
				var caps uiprotocol.CapabilitiesOut
				if err := json.Unmarshal([]byte(capsBody), &caps); err != nil {
					verifyErr = err
					return
				}

				if caps.Workspace == nil {
					verifyErr = errText("当前工程缺少绑定")
					return
				}
				if err := os.WriteFile(filepath.Join(unregRoot, "交付.txt"), []byte("current project resource"), 0600); err != nil {
					verifyErr = err
					return
				}
				resourceBody, _ := json.Marshal(uiprotocol.WebResourceRequest{InstanceID: sess.InstanceID, WorkspaceID: caps.Workspace.WorkspaceID, Action: "read", Target: "交付.txt"})
				resourceRequest, _ := http.NewRequest(http.MethodPost, baseURL+uiprotocol.WebResourcePath, strings.NewReader(string(resourceBody)))
				resourceRequest.Header.Set("Origin", baseURL)
				resourceRequest.Header.Set("Content-Type", "application/json")
				resourceRequest.Header.Set(backend.WebCSRFHeader, sess.CSRF)
				resourceRequest.AddCookie(cookie)
				resourceResponse, err := httpClient.Do(resourceRequest)
				if err != nil {
					verifyErr = err
					return
				}
				resourceData, readErr := io.ReadAll(resourceResponse.Body)
				resourceResponse.Body.Close()
				if readErr != nil || resourceResponse.StatusCode != 200 || string(resourceData) != "current project resource" {
					verifyErr = errText("当前工程资源读取失败")
					return
				}
				if !caps.Board.Available {
					verifyErr = errText("未登记工程应开放当前工程持久看板")
					return
				}
				if caps.Tasks.ExecutionAvailable {
					verifyErr = errText("未登记工程绝不得静默授权 L2 编码执行")
					return
				}

				// 5. 首次写入持久议题；第二次重启后验证仍可读回同一持久看板议题
				if createTopic {
					code, applyBody := callWebAPI(uiprotocol.FuncBoardApply,
						`{"api_version":"1","request_id":"req-apply-1","command_id":"cmd-t53-topic-1","expected_backend_instance_id":"`+sess.InstanceID+`","action":"create_topic","title":"T53 未登记工程持久议题"}`)
					if code != http.StatusOK || !strings.Contains(applyBody, "T53 未登记工程持久议题") {
						verifyErr = errText("创建持久议题失败：" + applyBody)
						return
					}
				} else {
					code, boardBody := callWebAPI(uiprotocol.FuncBoardGet, `{"api_version":"1","request_id":"req-board-2"}`)
					if code != http.StatusOK || !strings.Contains(boardBody, "T53 未登记工程持久议题") {
						verifyErr = errText("重启后未读回未登记工程的持久看板议题：" + boardBody)
						return
					}
				}
			},
		})
		if err != nil {
			t.Fatalf("未登记工程 runWebWithOptions 失败：%v", err)
		}
		if verifyErr != nil {
			t.Fatalf("未登记工程联调校验失败：%v", verifyErr)
		}
		text := strings.TrimSpace(out.String())
		if !strings.HasPrefix(text, "http://") || strings.Contains(text, "\n") || strings.Contains(text, "TEDA WebUI 已就绪") {
			t.Fatalf("启动输出应为单行真实 http:// 地址，实际：%q", out.String())
		}
	}

	runUnregOnce(true)
	runUnregOnce(false)

	// 确认未向受管配置目录写入任何配置
	unregPaths, err := backendlaunch.LocateManaged(unregRoot)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(unregPaths.ConfigPath); !os.IsNotExist(err) {
		t.Fatalf("未登记工程不应创建受管配置：%s", unregPaths.ConfigPath)
	}

	// 场景二：已登记合成工程，首次 teda web 自动启动真实受管 teda-backend，二次 teda web 自动复用同一后台实例。
	managedRoot := t.TempDir()
	paths, err := backendlaunch.LocateManaged(managedRoot)
	if err != nil {
		t.Fatal(err)
	}
	if err := backendlaunch.EnsureManagedDir(paths); err != nil {
		t.Fatal(err)
	}
	if _, err := l2config.Init(l2config.InitOptions{Isolation: l2config.IsolationDocker,
		Base:       paths.Dir,
		Workspaces: []string{managedRoot},
	}); err != nil {
		t.Fatalf("l2config.Init 失败：%v", err)
	}
	// 测试结束时停止本测试拉起的真实受管 teda-backend（仅按本测试隔离配置查找进程，不影响其他任何进程）。
	t.Cleanup(func() {
		killTestManagedBackend(paths.ConfigPath)
	})

	var out1 bytes.Buffer
	var info1 uiclient.WebAccessInfo
	var mode1 string
	err = runWebWithOptions(context.Background(), nil, webRunOptions{
		Root:   managedRoot,
		Out:    &out1,
		Binary: backendBin,
		OnReady: func(info uiclient.WebAccessInfo, mode string, ephemeral bool) {
			info1 = info
			mode1 = mode
			if ephemeral {
				t.Errorf("已登记工程不应走 ephemeral 模式")
			}
		},
	})
	if err != nil {
		t.Fatalf("首次受管 teda web 启动失败：%v", err)
	}
	if !strings.Contains(mode1, "已自动启动") {
		t.Fatalf("首次受管启动模式=%q，期望包含 已自动启动", mode1)
	}
	if strings.Contains(out1.String(), "teda init") {
		t.Fatalf("首次受管启动输出不得提示 teda init：\n%s", out1.String())
	}

	var out2 bytes.Buffer
	var info2 uiclient.WebAccessInfo
	var mode2 string
	err = runWebWithOptions(context.Background(), nil, webRunOptions{
		Root:   managedRoot,
		Out:    &out2,
		Binary: backendBin,
		OnReady: func(info uiclient.WebAccessInfo, mode string, ephemeral bool) {
			info2 = info
			mode2 = mode
		},
	})
	if err != nil {
		t.Fatalf("二次受管 teda web 复用失败：%v", err)
	}
	if !strings.Contains(mode2, "复用运行中服务") {
		t.Fatalf("二次受管模式=%q，期望包含 复用运行中服务", mode2)
	}
	if strings.Contains(out2.String(), "teda init") {
		t.Fatalf("二次受管复用输出不得提示 teda init：\n%s", out2.String())
	}
	if info1.URL != info2.URL || info1.InstanceID != info2.InstanceID {
		t.Fatalf("二次应复用同一实例与地址：first=(%s,%s) second=(%s,%s)",
			info1.URL, info1.InstanceID, info2.URL, info2.InstanceID)
	}
	if strings.Contains(info2.URL, "?") {
		t.Fatalf("网页地址不得携带查询参数：%q", info2.URL)
	}
	if strings.Contains(out2.String(), "配对码") {
		t.Fatalf("二次受管复用输出不得包含配对码：\n%s", out2.String())
	}

	// 验证共享受管后台在 teda web 退出后仍持续提供真实 WebUI 静态页与会话服务
	resp, err := httpClient.Get(info2.URL)
	if err != nil {
		t.Fatalf("访问已复用受管后台 /web/ 失败：%v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "TEDA 工作台") {
		t.Fatalf("受管后台 /web/ 异常：%d %s", resp.StatusCode, string(body))
	}
}

type errText string

func (e errText) Error() string { return string(e) }

func killTestManagedBackend(configPath string) {
	// 仅终止命令行包含本测试临时目录 configPath 的 teda-backend 子进程。
	out, err := exec.Command("pgrep", "-f", configPath).Output()
	if err != nil {
		return
	}
	for _, field := range strings.Fields(string(out)) {
		_ = exec.Command("kill", "-TERM", field).Run()
	}
}
