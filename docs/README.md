# TEDA 文档

> 更新时间 2026-12-29 23:20（修改记录见 [changelog.md](changelog.md)）

TEDA（Tag and Experience Driven Agent，标签与经验驱动智能体）v0.7 开发预览公开文档入口。

## 从哪里开始

| 文档 | 适合谁 | 内容 |
| --- | --- | --- |
| [项目首页](../README.md) | 第一次了解 TEDA | 先体验交互演示，再看任务如何完成、快速开始和常见问题 |
| [使用指南](guide.md) | 使用者 | 从源码构建启动、实际界面流程、配置入口与边界 |
| [开发文档](development.md) | 贡献者与集成者 | 源码结构、构建命令、开发检查与文档约定 |
| [变更记录](changelog.md) | 所有人 | 文档目录的变更记录 |

## 两个入口

**先体验产品流程**：打开 [TEDA 交互演示](https://fengzhi09.github.io/teda-site/)。示例只演示交互，不连接本机后台，也不代表真实模型或执行结果；看任务如何完成可配合[首页](../README.md#看任务如何完成)里的流程示意图。

**使用与源码分开**：

- 使用 TEDA：读[使用指南](guide.md)，需要 Go 1.26+、Node.js 24，目前从源码构建，暂未发布可下载包。
- 改代码或跑检查：读[开发文档](development.md)。

## 当前边界

- TEDA 是 v0.7 开发预览，文档包含本机看板和源码构建步骤。
- 启动看板不等于已有模型和执行资源；缺少配置或权限时会如实提示缺项。
- 标签、套件和资源建议只做筛选与建议，不产生授权。
- 编码任务在隔离副本中运行并经独立复核，只交付候选补丁与验收报告，不自动合入工程；交付由人决定。
- 第三方声明保留在仓库原位置：[ACP Go SDK NOTICE](licenses/acp-go-sdk/NOTICE)、[ACP Go SDK LICENSE](licenses/acp-go-sdk/LICENSE)、[数据展示许可](../web/public/data-display-LICENSES.txt)、[Primer 许可](../web/public/primer-LICENSE.txt)。TEDA 原创部分采用 [MITNC-1.0](../LICENSE)。

## 相关链接

- 产品示例：[https://fengzhi09.github.io/teda-site/](https://fengzhi09.github.io/teda-site/)
- 源码：[https://github.com/fengzhi09/teda-open](https://github.com/fengzhi09/teda-open)

## 本目录变更

- [changelog.md](changelog.md)
