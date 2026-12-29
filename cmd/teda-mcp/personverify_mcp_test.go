package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"teda/internal/goalbook"
	"teda/internal/interactionbridge"
	"teda/internal/personverify"
	"teda/internal/resourceapi"
	"teda/internal/suitemcp"
)

type personVerifyMethodCase struct {
	method string
	tool   string
}

func TestPersonVerifyMCP_RealProcess_StdioAndLoopbackHTTP(t *testing.T) {
	methods := []personVerifyMethodCase{
		{method: personverify.MethodSMS, tool: personverify.ToolSMS},
		{method: personverify.MethodEmail, tool: personverify.ToolEmail},
		{method: personverify.MethodQRCode, tool: personverify.ToolQRCode},
		{method: personverify.MethodWebAuth, tool: personverify.ToolWebAuth},
	}
	runPersonVerifyProcessCases(t, methods)
}

func runPersonVerifyProcessCases(t *testing.T, methods []personVerifyMethodCase) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	bin := filepath.Join(t.TempDir(), "teda-mcp")
	build := exec.Command("go", "build", "-o", bin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("构建真实 cmd/teda-mcp 失败: %v\n%s", err, out)
	}

	wsDir, stateDir, st, codingGoal, _ := setupGoalFixture(t)
	// 按编码任务启动的真实受信约定合成委托：InvocationID 为 coding:<cmd>，固定命令为 coding-link:<cmd>，
	// ExpectedRevision 即任务固定值；mutateGoal 回执记提交后修订，网关还原的固定值为 Revision-1。
	const pvCommandID = "person-verify-1"
	linked, linkRec, err := st.LinkTask(goalbook.LinkTaskInput{
		CommandMeta:  goalbook.CommandMeta{CommandID: "coding-link:" + pvCommandID, ExpectedRevision: codingGoal.Revision},
		GoalID:       codingGoal.ID,
		TaskID:       "task-pv-1",
		InvocationID: "coding:" + pvCommandID,
		Agent:        "agent-pv-1",
	})
	if err != nil {
		t.Fatalf("写入真实任务委托失败: %v", err)
	}
	wsID, err := suitemcp.WorkspaceID(wsDir)
	if err != nil {
		t.Fatal(err)
	}
	taskLink, ok := linked.ActiveTaskLink()
	if !ok {
		t.Fatal("真实任务委托缺少现任链接")
	}
	if linkRec.Operation != "link_task" || linkRec.TargetID != linked.ID || linkRec.ResultID != "task-pv-1" ||
		linkRec.Revision <= 1 || linkRec.Revision-1 != taskLink.GoalRevision || linkRec.Revision-1 != codingGoal.Revision {
		t.Fatalf("合成委托回执不符合受信固定约定: rec=%+v link=%+v", linkRec, taskLink)
	}
	pinned := linkRec.Revision - 1

	toolNames := map[string]bool{
		personverify.ToolSMS: true, "ask_email_code": true, "ask_scan_qrcode": true, "ask_web_auth": true,
	}

	for i, tc := range methods {
		t.Run(tc.method, func(t *testing.T) {
			ref := "pv-ref-" + tc.method + "-1"
			cfgDir := t.TempDir()
			if err := os.Chmod(cfgDir, 0o700); err != nil {
				t.Fatal(err)
			}
			cfgPath := filepath.Join(cfgDir, "personverify.json")
			host := personverify.HostConfig{
				Binding: personverify.Binding{
					WorkspaceID: wsID, SpaceID: "space-1", ProjectID: "proj-1",
					GoalID: linked.ID, GoalRevision: pinned,
					TaskLinkGoalRevision: taskLink.GoalRevision, SpecRevision: taskLink.SpecRevision,
					TaskID: "task-pv-1", Agent: "agent-pv-1", InvocationID: "coding:" + pvCommandID,
					PersonID: "person-1", Requester: "bot-1", Role: "reader", RoleRevision: 1,
					DelegationID: "deleg-1", AuthGeneration: 1,
					Method: tc.method, Purpose: "login-confirm", RequestRef: ref,
					ExpiresAt: time.Now().Add(time.Hour),
				},
				Service: personverify.Service{
					ID: "svc-" + tc.method, Name: "本机虚构验证服务", Version: "1.0.0",
					Purpose: "login-confirm", Method: tc.method, StatusURL: "http://127.0.0.1:1/status",
				},
				RequestTTLSeconds: 600,
			}
			if err := interactionbridge.WritePrivateJSONFile(cfgPath, host); err != nil {
				t.Fatal(err)
			}
			pvState, err := os.MkdirTemp("", "pv-state-")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(pvState) })
			if err := os.Chmod(pvState, 0o700); err != nil {
				t.Fatal(err)
			}
			tok := testToken(t)
			baseArgs := []string{
				"--workspace-dir", wsDir, "--state-dir", stateDir, "--goal", linked.ID,
				"--person-verify-config", cfgPath, "--person-verify-state", pvState,
			}
			// 不覆盖 GOMAXPROCS：子进程继承宿主的单核设置。
			env := append(os.Environ(), resourceapi.DefaultTokenEnv+"="+tok)

			checkSession := func(name string, sess *mcp.ClientSession) {
				disc, err := sess.Discover(ctx, nil)
				if err != nil {
					t.Fatalf("[%s] server/discover 失败: %v", name, err)
				}
				if disc.Capabilities.Tools == nil {
					t.Fatalf("[%s] server/discover 缺少 tools 能力", name)
				}
				tl, err := sess.ListTools(ctx, nil)
				if err != nil {
					t.Fatalf("[%s] ListTools 失败: %v", name, err)
				}
				foundExpected := false
				for _, tool := range tl.Tools {
					if tool.Name == tc.tool {
						foundExpected = true
					}
					if toolNames[tool.Name] && tool.Name != tc.tool {
						t.Fatalf("[%s] 发现泄露了其他验证方式工具 %s", name, tool.Name)
					}
				}
				if !foundExpected {
					t.Fatalf("[%s] 发现缺少当前方式工具 %s", name, tc.tool)
				}
				res, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: tc.tool, Arguments: map[string]any{"request_ref": ref}})
				if err != nil {
					t.Fatalf("[%s] 正呼失败: %v", name, err)
				}
				if res.IsError {
					t.Fatalf("[%s] 正呼返回错误: %s", name, toolText(res))
				}
				var view struct {
					RequestRef string `json:"request_ref"`
					Status     string `json:"status"`
				}
				if err := json.Unmarshal([]byte(toolText(res)), &view); err != nil {
					t.Fatalf("[%s] 解析返回失败: %v raw=%s", name, err, toolText(res))
				}
				if view.RequestRef != ref || view.Status != personverify.StatusPending {
					t.Fatalf("[%s] 发布结果不符: %+v", name, view)
				}
				const syntheticKey, syntheticValue = "pv_synthetic_extra_field", "pv-synthetic-placeholder-value"
				extra, extraErr := sess.CallTool(ctx, &mcp.CallToolParams{Name: tc.tool, Arguments: map[string]any{"request_ref": ref, syntheticKey: syntheticValue}})
				var extraText string
				if extraErr != nil {
					extraText = extraErr.Error()
				} else {
					if !extra.IsError {
						t.Fatalf("[%s] 携带额外合成字段未被拒绝: %s", name, toolText(extra))
					}
					extraText = toolText(extra)
				}
				if extraText == "" {
					t.Fatalf("[%s] 额外字段错误正文为空", name)
				}
				if strings.Contains(extraText, syntheticKey) || strings.Contains(extraText, syntheticValue) {
					t.Fatalf("[%s] 错误正文反射了合成占位字段: %s", name, extraText)
				}
				again, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: tc.tool, Arguments: map[string]any{"request_ref": ref}})
				if err != nil || again.IsError {
					t.Fatalf("[%s] 读回失败: err=%v res=%s", name, err, toolText(again))
				}
				for other := range toolNames {
					if other == tc.tool {
						continue
					}
					denied, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: other, Arguments: map[string]any{"request_ref": ref}})
					if err != nil {
						continue
					}
					if !denied.IsError {
						t.Fatalf("[%s] 跨方式直呼 %s 未被拒绝: %s", name, other, toolText(denied))
					}
				}
			}

			// 1. 真实 stdio 子进程。
			var stdioErr bytes.Buffer
			stdioCmd := exec.CommandContext(ctx, bin, append([]string{"stdio"}, baseArgs...)...)
			stdioCmd.Env = env
			stdioCmd.Stderr = &stdioErr
			stdioClient := mcp.NewClient(&mcp.Implementation{Name: "pv-stdio", Version: "0.1.0"}, nil)
			stdioSess, err := stdioClient.Connect(ctx, &mcp.CommandTransport{Command: stdioCmd}, &mcp.ClientSessionOptions{ProtocolVersion: resourceapi.ProtocolVersion})
			if err != nil {
				t.Fatalf("stdio 连接真实进程失败: %v stderr=%s", err, stdioErr.String())
			}
			checkSession("stdio", stdioSess)
			_ = stdioSess.Close()

			// 2. 真实回环 HTTP serve 子进程。
			httpCmd := exec.CommandContext(ctx, bin, append([]string{"serve", "--listen", "127.0.0.1:0"}, baseArgs...)...)
			httpCmd.Env = env
			stdout, err := httpCmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := httpCmd.Start(); err != nil {
				t.Fatalf("启动回环 HTTP 进程失败: %v", err)
			}
			t.Cleanup(func() {
				_ = httpCmd.Process.Kill()
				_, _ = httpCmd.Process.Wait()
			})
			line, err := bufio.NewReader(stdout).ReadString('\n')
			if err != nil {
				t.Fatalf("读取就绪输出失败: %v", err)
			}
			var ready resourceapi.Readiness
			if err := json.Unmarshal([]byte(strings.TrimSpace(line)), &ready); err != nil || ready.MCPURL == "" {
				t.Fatalf("回环 HTTP 就绪输出无效: %s %v", line, err)
			}
			httpClient := mcp.NewClient(&mcp.Implementation{Name: "pv-http", Version: "0.1.0"}, nil)
			httpSess, err := httpClient.Connect(ctx, &mcp.StreamableClientTransport{
				Endpoint:   ready.MCPURL,
				HTTPClient: &http.Client{Transport: personVerifyBearerRT{token: tok}, Timeout: 10 * time.Second},
			}, &mcp.ClientSessionOptions{ProtocolVersion: resourceapi.ProtocolVersion})
			if err != nil {
				t.Fatalf("HTTP 连接真实进程失败: %v", err)
			}
			checkSession("http", httpSess)
			_ = httpSess.Close()
			_ = i
		})
	}
}

type personVerifyBearerRT struct{ token string }

func (b personVerifyBearerRT) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(clone)
}

func toolText(res *mcp.CallToolResult) string {
	if res == nil || len(res.Content) == 0 {
		return ""
	}
	if tc, ok := res.Content[0].(*mcp.TextContent); ok {
		return tc.Text
	}
	return ""
}
