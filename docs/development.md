# 开发文档

> 更新时间 2026-12-29 23:20（修改记录见 [changelog.md](changelog.md)）

面向贡献者与集成者。TEDA（Tag and Experience Driven Agent，标签与经验驱动智能体）v0.7 开发预览，采用 Go 1.26+、Node.js 24，命令按 Linux/macOS Bash 编写。

## 目录结构

| 路径 | 说明 |
| --- | --- |
| `cmd/teda` | 命令行与网页工作台入口 |
| `cmd/teda-backend` | 独立 JSON 后台，只监听回环并接受结构化请求 |
| `cmd/teda-mcp`、`cmd/teda-model` | MCP 与模型相关命令入口 |
| `internal/` | 后台、配置、执行、验收、交互与 UI 协议等实现 |
| `web/` | React + TypeScript + Vite 网页工作台，构建产物在 `web/dist` |
| `runtime/` | L2 运行镜像与角色提示词等运行时材料 |
| `scripts/` | UI 边界检查与构建辅助脚本 |
| `docs/` | 公开文档、第三方声明与案例材料 |

网页资源通过 `webui` 构建标签嵌入 Go 二进制，因此要先构建 `web/`，再带 `-tags webui` 构建。

## 构建

```bash
git clone https://github.com/fengzhi09/teda-open.git
cd teda-open
mkdir -p bin
(cd web && npm ci && npm run build)
go build -trimpath -tags webui -o ./bin/ ./cmd/teda ./cmd/teda-backend ./cmd/teda-mcp ./cmd/teda-model
export PATH="$PWD/bin:$PATH"
teda web
```

`teda web` 默认监听 `127.0.0.1:4200`，启动后向标准输出打印一行真实访问地址，不自动打开浏览器，也不输出原生凭据。它需要同级的 `teda-backend`，因此请保留 `bin/` 下的全部产物并把 `bin/` 加入 `PATH`。

启动看板只代表界面可用；模型配置与编码执行资源仍需按[使用指南 · 配置入口](guide.md#配置入口)准备。源码结构与运行时材料中的第三方声明请保持原样。

## 开发检查

在仓库根目录运行：

```bash
python3 scripts/check-ui-boundary.py
go test -tags webui ./web
(cd web && npm test)
```

- `scripts/check-ui-boundary.py` 检查 UI 生产代码的依赖边界：`tui`、`uiclient`、`uiprotocol` 只能依赖 UI 协议/传输层，且 `tui` 不直接读取宿主数据。
- `go test -tags webui ./web` 运行带嵌入式网页资源的 Web 包测试。
- `(cd web && npm test)` 运行网页端 Vitest 测试。

文档不声称这些检查在所有环境都会通过；请以本机实际输出为准。

## 文档约定

- 公开文档使用中文，按实际源码、命令和界面文字编写，简洁具体，不写未核实的结论。
- 每份文档开头保留一行精确到分钟的更新时间，并链接同目录 `changelog.md`。
- 文档变更同步记录到同目录 `changelog.md`。
- 不写入真实密钥、含令牌的地址、内部材料、私有仓库信息或个人数据；示例中的密钥只用占位符或环境变量名。
- 保留 [MITNC-1.0 许可](../LICENSE) 与第三方声明：[ACP Go SDK NOTICE](licenses/acp-go-sdk/NOTICE)、[ACP Go SDK LICENSE](licenses/acp-go-sdk/LICENSE)、[数据展示许可](../web/public/data-display-LICENSES.txt)、[Primer 许可](../web/public/primer-LICENSE.txt)。

## 当前发布状态

- 版本：v0.7 开发预览，暂未发布可下载包。
- 产品示例：[https://fengzhi09.github.io/teda-site/](https://fengzhi09.github.io/teda-site/)（交互演示，不连接后台）。
- 源码：[https://github.com/fengzhi09/teda-open](https://github.com/fengzhi09/teda-open)。
- 文档不承诺效果；以源码、测试和实际运行结果为准。
