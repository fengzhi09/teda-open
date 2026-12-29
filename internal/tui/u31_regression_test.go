package tui

// U31 回归：F29 独立复核指出的六条反例，这里全部断言修复后的正确行为。

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

// u31Server 是真实 HTTP 假后台，请求与响应都经 uiclient 的严格编解码。block 返回真时 handler
// 停在独立的 stop 通道上，测试结束关闭 stop 后 handler 立即返回，httptest 的 Close 不会卡住。
// instance 返回的值写进每个响应的 instance_id，测试可以中途切换它来模拟后台换实例。
func u31Server(t *testing.T, timeout time.Duration, block func(name string, n int) bool,
	instance func() string) (*uiclient.Client, *fakeBackend) {
	t.Helper()
	stop := make(chan struct{})
	fb := &fakeBackend{}
	routes := taskRoutes(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req uiprotocol.Request
		if err := json.Unmarshal(raw, &req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		var args map[string]any
		_ = json.Unmarshal(req.FuncArgs, &args)
		fb.record(req.FuncName, args)
		if block != nil && block(req.FuncName, fb.count(req.FuncName)) {
			<-stop
			return
		}
		base := uiprotocol.Base{APIVersion: uiprotocol.APIVersion, RequestID: asString(args["request_id"]), InstanceID: instance()}
		w.Header().Set("Content-Type", "application/json")
		handler, ok := routes[req.FuncName]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(uiprotocol.ErrorResponse{
				APIVersion: base.APIVersion, RequestID: base.RequestID, InstanceID: base.InstanceID,
				Error: uiprotocol.Problem{Code: uiprotocol.CodeUnknownFunction, Message: "unknown"},
			})
			return
		}
		out := handler(args, base)
		if problem, isProblem := out.(*uiprotocol.Problem); isProblem {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(uiprotocol.ErrorResponse{
				APIVersion: base.APIVersion, RequestID: base.RequestID, InstanceID: base.InstanceID, Error: *problem,
			})
			return
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(func() { close(stop); srv.Close() })
	// 不固定实例：手工连接的界面从选项里读取实例，换实例后仍能收到响应。
	client, err := uiclient.New(uiclient.Config{URL: srv.URL, Token: "test-token", Timeout: timeout})
	if err != nil {
		t.Fatal(err)
	}
	return client, fb
}

func ctrl(r rune) tea.KeyPressMsg { return tea.KeyPressMsg{Code: r, Mod: tea.ModCtrl} }

// u31OpenTask 把详情页设到 task-1、修订 3、运行中，并通过真实读取把界面带到详情页。
func u31OpenTask(t *testing.T, m *model) {
	t.Helper()
	drain(t, m, m.openTaskDetail("task-1"))
	if m.tasks.screen != taskScreenDetail || m.tasks.revision != 3 {
		t.Fatalf("前提不成立：应打开 task-1 修订 3，实际 screen=%d rev=%d", m.tasks.screen, m.tasks.revision)
	}
}

//  1. 真实 HTTP 超时后结果未知：Esc 回主页，主页有可见入口，Ctrl+S 回到同一命令的核对页，
//     Enter 用同一编号、同一参数、同一实例核对；进入核对页本身不发请求。

// 1b) 详情页同样有入口：空输入 Enter 与 Ctrl+S 都只回到核对页，不直接发请求。

// 2) 每次核对都是用户按 Enter：同一编号核对四次以上仍可继续，没有永久占用槽的上限。

// 3) 后台换实例：取消与拒绝权限都不改绑、不重发；冻结参数原样保留并可诊断；新命令必须重新确认。

// 3b) 后台明确返回 BackendChanged：命令未执行，界面重新读取选项以便绑定当前实例。

// 4a) 旧修订的事件页只追加事件，修订与阶段不退回；同一修订的新阶段是正常推进；
//
//	较早请求的迟到同修订回执因查询代次过期被丢弃，不拿到达先后当新鲜度。

// 4b) 写命令在途时该任务的状态读取暂停；写回执之后按事件→详情重读。在途写之前发出的旧读取
//
//	即使带回更晚的阶段也会被丢弃，不会与写回执交错后互相覆盖。

// namesAfter 返回某函数最后一次调用之后出现的函数名顺序。
func (f *fakeBackend) namesAfter(name string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	last := -1
	for i, got := range f.names {
		if got == name {
			last = i
		}
	}
	return append([]string(nil), f.names[last+1:]...)
}

//  5. 用户已切到别的任务：迟到的 Submit 回执只结算命令，不把选择抢回去，也不读取新任务。
//     用户仍在确认页或主页等待时，回执照常跳到新任务详情。

// 5b) 其它命令的迟到回执同样不改当前任务与页面；新任务的状态不被写入。

//  6. 来源选择页与任务页用同一焦点规则：输入框为空时 q、r 也进入输入框；刷新用 Ctrl+R，
//     退出用 Ctrl+C，Esc 取消 @ 后的关键词搜索并保留草稿。
