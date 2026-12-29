// Package browser 实现 TEDA B11 T47 受控基础浏览器操作（Browser Use，BU）驱动。
//
// 本包严格实现 internal/interaction.Driver 契约，通过独立受限的 Python Playwright
// 子进程组与 Go 侧以 stdio NDJSON 通讯，提供以下安全边界：
//
//   - 按 GoalID 隔离独立受限进程组、临时工作目录与 Playwright 临时浏览器上下文，
//     绝不复用宿主用户浏览器配置、Cookie、登录态或持久化存储；退出仅清理自身进程。
//   - 默认拒绝跨来源导航与子请求、跨站重定向、弹窗、新标签页、文件下载、文件上传、
//     密码与敏感输入框、凭据泄漏、表单提交/登录/交易动作以及全屏截图。
//   - 严禁执行模型或外部生成的脚本；所有浏览器侧逻辑封闭在嵌入的 worker_script.py 中。
//   - 取消与关闭立即终止对应目标的受限进程组并确认清场，断线或超时绝不自动重放动作。
//
// 接入说明（供 T56 统一动作引擎与上游宿主集成）：
//
//	avail := browser.Probe(ctx, cfg)
//	drv, err := browser.New(cfg)
//	// 注册到统一动作引擎，并在进程退出或目标结束时调用 drv.ReleaseGoal / drv.Close。
package browser
