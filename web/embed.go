// Package web 提供编译期嵌入的前端静态构建产物入口。
// 默认构建（未传 -tags webui）不要求先执行 npm ci / npm run build，此时 DistFS 返回 (nil, false)；
// 启用 -tags webui 构建时，通过 Go embed 只读打包 web/dist 构建结果，绝不从用户当前工作目录动态读取脚本。
package web

import "io/fs"

// 网页静态构建产物对应的受限协议版本约定，与后端 internal/uiprotocol 对齐。
const (
	ExpectedAPIVersion = "1"
	ExpectedUIRevision = "2"
)

// DistFS 返回编译期嵌入的 web/dist 只读文件系统。
// 当当前构建未包含 WebUI 静态资源时返回 (nil, false)。
func DistFS() (fs.FS, bool) {
	return embeddedFS()
}

// Embedded 报告当前二进制是否在编译期嵌入了 WebUI 静态资源。
func Embedded() bool {
	_, ok := embeddedFS()
	return ok
}

// ProtocolMeta 返回当前静态前端构建所匹配的协议版本与响应视图修订号。
func ProtocolMeta() (apiVersion, uiRevision string) {
	return ExpectedAPIVersion, ExpectedUIRevision
}
