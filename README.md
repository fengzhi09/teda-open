<img align="right" src="web/public/assets/teda.svg" alt="TEDA" width="84" />

# TEDA · 标签与经验驱动智能体

**Tag and Experience Driven Agent**　·　v0.7 开发预览　·　[MITNC-1.0](LICENSE)

[试跑库存任务 ↗](https://fengzhi09.github.io/teda-site/)　·　[使用指南](docs/guide.md)　·　[开发文档](docs/development.md)　·　[文档地图](docs/README.md)

> 更新时间 2026-12-29 23:20（修改记录见 [changelog.md](changelog.md)）

你说“库存少于 5 件时提醒我”。当库存正好是 5，程序应该怎么做？TEDA 在动手前把这条边界写进方案。你可以核对它选了哪些资料、获准修改什么，再看独立验收的结果。

## 看任务如何完成

> 只改 `stock.js`，保留现有导出。库存少于 5 件时返回 `low`，其余返回 `ok`。先给我方案。

[![库存示例，从目标、方案、授权到独立验收](docs/assets/first-goal.svg)](https://fengzhi09.github.io/teda-site/)

[在浏览器中试一次](https://fengzhi09.github.io/teda-site/) · 无需安装。演示使用固定数据，不调用真实模型。

| 工作台中的一步 | 你可以核对什么 |
| --- | --- |
| 看方案 | 标签帮助找出相关文件和规则。先检查此次变更是否只涉及 `stock.js`。 |
| 授权执行 | 确认执行环境与范围后，受管任务在隔离副本中工作。 |
| 看验收结果 | 独立复核候选补丁。**4 → low，5 → ok，6 → ok**，恰好 5 件时无需预警。 |
| 决定交付 | 接受或退回候选补丁。合入工程需要单独决定。 |

## 快速开始

当前**暂未发布可下载包**，从源码构建试用。需要 Go 1.26+、Node.js 24；以下命令按 Linux/macOS Bash 编写。

```bash
git clone https://github.com/fengzhi09/teda-open.git
cd teda-open
mkdir -p bin
(cd web && npm ci && npm run build)
go build -trimpath -tags webui -o ./bin/ ./cmd/teda ./cmd/teda-backend ./cmd/teda-mcp ./cmd/teda-model
export PATH="$PWD/bin:$PATH"
teda web
```

`teda web` 默认监听 `127.0.0.1:4200`，启动后只向终端打印一行真实访问地址，不自动打开浏览器。打开该地址即可进入本机网页工作台。

**启动看板不等于已有模型和执行资源。** 模型配置与执行档位由后台读取和登记，缺失时界面会提示未就绪与缺项，不会冒充可用。配置入口和走通步骤见[使用指南 · 配置入口](docs/guide.md#配置入口)。

## 下一步

- **想在本机试用**　先打开看板里的售前问答或计圈示例，再按[使用指南](docs/guide.md)接入自己的顾问。
- **想参与开发**　按[开发文档](docs/development.md)找到目标、执行、复核和界面代码，运行对应的检查。
- **想了解数据边界**　标签用于筛选资料。跨工程读取、工具使用和对外操作需要相应授权。请勿在问题报告中粘贴凭据、私人会话或含令牌的地址。

## 许可

TEDA 原创部分采用 [MITNC-1.0（MIT + NO CLAUDE）](LICENSE)，以源码可用（source-available）方式发布。第 2 节明确排除 Anthropic 及条款列明的关联方等主体。再分发时须保留版权、许可和排除条款。

第三方材料保留各自的许可和署名，见 [ACP Go SDK 声明](docs/licenses/acp-go-sdk/NOTICE)、[ACP Go SDK 许可](docs/licenses/acp-go-sdk/LICENSE)、[数据展示依赖](web/public/data-display-LICENSES.txt) 和 [Primer 许可](web/public/primer-LICENSE.txt)。
