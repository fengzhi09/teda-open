# 使用指南

> 更新时间 2026-12-29 22:18（修改记录见 [changelog.md](changelog.md)）

命令按 Linux/macOS Bash 编写。TEDA v0.7 开发预览暂未发布可下载包，先从源码构建。

## 准备

需要 Go 1.26+、Node.js 24。先按[项目首页 · 快速开始](../README.md#快速开始)完成构建，再确认 `teda` 与 `teda-backend` 在同一 `bin/` 目录且该目录在 `PATH` 中：

```bash
export PATH="$PWD/bin:$PATH"
teda version
teda web -h
```

## 启动网页工作台

```bash
teda web
```

`teda web` 默认监听 `127.0.0.1:4200`，启动后只向终端打印一行真实访问地址，不自动打开浏览器。用浏览器打开打印出的地址即可。

常用参数（来自 `teda web -h`）：

| 参数 | 作用 |
| --- | --- |
| `-a ADDR` | 修改监听地址，默认 `127.0.0.1:4200` |
| `-c FILE` | 指定 JSON 或 YAML 配置文件；支持 `addr`、`projects_root`、`projects`、`backend_url`、`backend_config`、`current` 可选字段 |
| `-v` | 打印版本信息并退出 |
| `-h` | 打印帮助并退出 |

写一个最小的工程配置（YAML），例如：

```yaml
addr: 127.0.0.1:4200
projects:
  - label: 库存示例
    root: /path/to/库存示例
```

再运行 `teda web -c teda-web.yaml`。`projects` 的目录必须是你本机真实的工程目录。配置字段互斥：`current` 不能与 `backend_url`、`backend_config`、`projects`、`projects_root` 同用；`projects` 不能与 `projects_root`、`backend_url`、`backend_config` 同用；`projects_root` 不能与 `backend_url`、`backend_config` 同用。

## 在界面里走通一个目标

![任务完成流程示意](assets/first-goal.svg)

示例需求（直接写进工作台主输入框）：

> 库存少于 5 件返回 low，其余为 ok，只改 stock.js，先给方案。

边界要写清：**4 → low，5 → ok，6 → ok**；只改 `stock.js`。

1. **选择工程。** 在看板底部确认「发送到」的工程和可用智能体。没有配置模型时，可以先看云影连衣裙售前或太空飞车计圈的离线示例。
2. **先看方案。** 在已有库存工程中发送上面的需求。选中目标，点「显示详情」，在概览、配置、任务、交付、工具间切换。要检查可用的资源，直接点「配置 → 资源」。
3. **确认授权。** 在「核对方案」查看自动检查，再展开「本次执行授权」，核对文件、模型、隔离方式、费用和期限。只有准备好后才点「按方案执行并验证」。保存目标本身不会启动执行。
4. **查看交付。** 到「需要你」打开交付复核，检查独立验收报告是否覆盖三个边界，再决定接受或退回。接受补丁并不会自动合入原工程。

点消息可查看本地日期和时间，再点收起。旧记录可能没有时间。同一标签页刷新后，工作台按原目标读取可恢复的对话。连接中断时先核对回执，避免重复发送。

## 配置入口

**启动看板不等于已有模型和执行资源。** 对话未就绪时，工作台会提示「配置后点『刷新数据』」，并提供「配置说明」；缺少执行配置时会列出缺项并拒绝启动。配置由后台读取，界面不会代写真实密钥。

### 对话模型（L3）

后台按以下优先级读取独立推理模型或固定顾问配置：显式注入 > `TEDA_L3_CONFIG` 指定的 JSON 文件 > XDG 配置目录下的 `teda/l3_model.json` > `TEDA_L3_*` 环境变量 > 默认只读顾问。独立推理模型要求 OpenAI `chat/completions` 兼容接口，地址只允许 `https` 或本机回环 `http`。

在 XDG 配置目录创建 `teda/l3_model.json`（Linux 未设置 `XDG_CONFIG_HOME` 时通常是 `~/.config/teda/l3_model.json`），用环境变量名引用密钥，不把密钥写进仓库：

```json
{
  "mode": "independent",
  "model": {
    "base_url": "https://api.example.invalid/v1",
    "model": "你的模型名",
    "api_key_env": "TEDA_L3_MODEL_API_KEY"
  }
}
```

启动前在当前终端设置密钥（不要把真实值写进文档、提交记录或截图）：

```bash
read -rs -p "模型密钥 " TEDA_L3_MODEL_API_KEY
printf '\n'
export TEDA_L3_MODEL_API_KEY
teda web
```

配置文件中的地址与模型名需替换为你使用的服务。已有服务进程无法继承新终端的变量，请在停机条件允许时用当前终端重新启动，并点「刷新数据」核对。密钥只放在本机环境变量或权限受控的本机配置中；公开文档和提交中绝不出现真实密钥。

### 编码执行资源

编码目标还需要可用执行档位（`mcode`、`codex` 或 `pi`；不支持 `claude`）、隔离资源和固定独立验收器：

- 默认隔离为 BoxLite，需要本机有效的 BoxLite 登记与模型路由；Docker 只在显式配置时使用。
- 执行档位从本机已有的对应 Agent 配置读取模型信息，不修改宿主的全局配置。
- 可手工登记受信配置（可选高级命令）：`teda init --base DIR [--isolation boxlite|docker] [--demo DIR] [--workspace DIR --read-root DIR --checks DIR --allow PATH]...`。`--demo DIR` 会在新的空目录生成合成库存工程；已有文件不会被覆盖。
- 日常网页使用也可在确认方案后按界面指引准备当前工程的受管服务；准备前会先展示计划并请求确认，缺少真实模型配置或 BoxLite 能力时会明确拒绝登记，不会静默降级。

完整参数以 `teda help` 与源码为准。若界面显示没有可用执行档位，先按缺项补齐模型配置、隔离资源和验收器，再刷新核对。

## 使用边界

- 标签、套件与资源建议只缩小候选范围；授权目录、撤权和登记状态才是能否使用的依据。
- 权限不会从队列、自动重试、历史或复制内容继承；每次必要授权都须明确给出。
- 独立复核不是替你决定交付：候选补丁、验收报告和草稿都交给人审核，工程不会被自动合入。
- 公开文档与示例不得包含真实密钥、含令牌的地址、内部材料或个人数据。
