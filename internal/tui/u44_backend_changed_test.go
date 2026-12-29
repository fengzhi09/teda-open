package tui

import (
	"strings"
	"sync"
	"testing"
)

// u44Backend 是可切换实例标识的真实 HTTP 后台。客户端固定到启动时的实例，与 teda --backend-config 的构造一致。
// adopt 为真时新实例对绑定旧实例的写命令返回成功体，否则返回 409 BackendChanged；两种响应都不该被采纳。
type u44Backend struct {
	mu       sync.Mutex
	current  string
	adopt    bool
	block    func(name string) bool
	override map[string]route
	fb       *fakeBackend
}

func (b *u44Backend) instance() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.current
}

func (b *u44Backend) switchTo(instance string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.current = instance
}

// u44Visible 是用户在主页与详情页能看到的全部分文本：状态栏、页面正文与页脚。
func u44Visible(m *model) string {
	return m.status + "|" + m.taskHomeView() + "|" + m.taskDetailView() + "|" + m.taskFooter()
}

func u44Require(t *testing.T, cond bool, format string, args ...any) {
	t.Helper()
	if !cond {
		t.Fatalf(format, args...)
	}
}

// u44RestartGuidance 断言页面正文留有明确的重新运行指引，且没有误报与谎称。
func u44RestartGuidance(t *testing.T, m *model) {
	t.Helper()
	for name, view := range map[string]string{"主页": m.taskHomeView(), "详情": m.taskDetailView()} {
		flat := strings.ReplaceAll(strings.ReplaceAll(view, " ", ""), "\n", "")
		for _, needle := range []string{"后台实例已变化", "请退出并重新运行teda--backend-config", "原connection.json路径", "重新连接后核对目标记录再确认"} {
			u44Require(t, strings.Contains(flat, needle), "%s正文应包含指引 %q，实际 %q", name, needle, view)
		}
		for _, needle := range []string{"任务状态已变化", "已重连", "自动重连", "已重新连接", "teda work"} {
			u44Require(t, !strings.Contains(view, needle), "%s正文不应出现 %q，实际 %q", name, needle, view)
		}
	}
}

// 部署路径：后台重启成新实例，对新实例的写命令回 409 BackendChanged。界面保留旧命令的诊断，
// 给出重新运行 teda --backend-config 的指引，不改绑、不重发、不采纳新实例数据。

// 新实例对旧命令返回成功体时，固定客户端同样拒绝：界面不采纳新任务，也不谎称已提交或未执行。

// 同实例的普通修订不符仍是“任务状态变化”，不混入实例变化的指引。

// 连接中断或超时时没有证据说明实例已变：只给条件提示，保留同编号核对，不退役、不改绑。

// 指引只在固定实例重新给出被采纳的响应时撤下；退役命令的诊断继续保留。

// 界面对稳定错误码的分类不依赖回执来源：options、list、events、detail 与命令在 BackendChanged 下
// 走同一条路径，RevisionMismatch 与 Transport 各自保持原说明。
