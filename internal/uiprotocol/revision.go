package uiprotocol

// 响应视图协商。api_version 仍为 1：它约束入参与公共字段；这里只协商输出中按修订新增的字段。

// UIRevisionHeader 是 HTTP 请求头名；不带该头的客户端按修订 1 的旧视图收到响应。
const UIRevisionHeader = "Teda-UI-Revision"

// UIRevisionCurrent 是当前响应视图修订，表示客户端能解码目标当前任务与聊天预算报价。
const UIRevisionCurrent = "2"
