# TEDA L2 运行镜像

> 更新时间：2026-12-11 12:51（修改记录见 [changelog.md](changelog.md)）

本目录是独立打包单元 P2，产出 `teda-l2:dev`（标签 `org.teda.runtime=l2`）。镜像只包含三家官方 ACP 入口及其锁定依赖，不含自研 L1，也不含任何凭据或模型配置。任务内核通过 Docker stdio 拉起入口并注入任务独占配置。

## 固定版本

| 项目 | 版本 | 说明 |
| --- | --- | --- |
| 基础镜像 | `node:24-bookworm-slim@sha256:115c0283a4266dd3efe6c0cd3841738842d8fd66fb8b4fd2eebbaee2ff7d27b8` | 两阶段同一 digest，Node ABI 与 CPU、libc 一致 |
| `@agentclientprotocol/codex-acp` | 2.13.0 | 包内自带 `@openai/codex` 0.172.0 |
| `@agentclientprotocol/claude-agent-acp` | 0.117.0 | 依赖 `@anthropic-ai/claude-agent-sdk` 0.3.341 及平台包 |
| `@minimax-ai/code` | 0.8.2 | 要求 Node >=24 <27，与基础镜像 Node 24 匹配 |
| `better-sqlite3` | 12.11.1（lockfile 锁定） | 在构建阶段按目标平台取得绑定 |

依赖由 `package-lock.json` 锁定（lockfileVersion 3，复用前置副本，仅改根包名）。`npm ci` 不重新解析版本。

## 构建

```bash
cd runtime/l2 && ./build.sh          # 默认 teda-l2:dev，可用 TEDA_L2_IMAGE 覆盖
```

构建阶段安装 `python3 make g++`，以 `--ignore-scripts=false` 正常执行 install 脚本，让 `better-sqlite3` 通过 `prebuild-install` 或 `node-gyp rebuild` 得到本平台绑定，随后在构建阶段内断言 in-memory 读写可用。最终镜像不包含编译器。基础镜像内的 npm 11.21.3 默认执行 install 脚本；前置副本缺绑定是因为宿主 npm 12 的 install-scripts 拦截。

## 三个固定入口

镜像入口统一为 `node`，入口文件作为参数传入。`mcode acp` 不接受 `--model`，模型由任务独占 profile 的 `defaultModel` 决定。

```bash
docker run --rm -i teda-l2:dev /opt/l2/node_modules/@agentclientprotocol/codex-acp/dist/index.js
docker run --rm -i teda-l2:dev /opt/l2/node_modules/@agentclientprotocol/claude-agent-acp/dist/index.js
docker run --rm -i teda-l2:dev /opt/l2/node_modules/@minimax-ai/code/cli.js acp
```

## 运行边界

镜像以 `node`（uid 1000）运行，`HOME=/tmp/home`，工作目录 `/workspace`。推荐参数与冒烟脚本一致，不挂宿主 HOME、socket 或登录缓存，认证由任务内核经环境变量或任务独占配置注入。

```bash
docker run --rm -i \
  --network none --read-only \
  --tmpfs /tmp:rw,nosuid,nodev,size=64m,mode=1777 \
  --tmpfs /workspace:rw,nosuid,nodev,size=64m,mode=1777 \
  --cap-drop ALL --security-opt no-new-privileges \
  --pids-limit 128 --memory 512m --cpus 1 --user node \
  teda-l2:dev /opt/l2/node_modules/@agentclientprotocol/codex-acp/dist/index.js
```

`--network none` 只用于无凭据冒烟。真实编码需要模型网络时，由授权档位显式替换网络参数，其余加固保持不变。

## 冒烟

```bash
cd runtime/l2 && python3 smoke.py
```

宿主 Python stdlib 作为 ACP 客户端，经 `docker run -i` 的 stdio 驱动镜像内入口，每个入口 20 秒硬上限，不发模型请求、不使用凭据。检查项：

1. `better-sqlite3` 在 `/workspace` 可写、只读 rootfs、非 root 下打开 in-memory 数据库并读写。
2. 三个入口分别完成 `initialize`（`protocolVersion=1`）和 `session/new`。
3. 结束后显式 stop/remove，确认无 `teda-p2-` 前缀容器残留。

结果写入 `smoke-result.json`。判定分三类，`auth_required` 表示握手成功但缺少认证，是认证缺口，不算握手失败。退出码 0 表示 SQLite 通过、三个入口握手均完成、无残留。

| 判定 | 含义 |
| --- | --- |
| `session_new_ok` | `session/new` 返回 `sessionId` |
| `auth_required` | `initialize` 成功，`session/new` 返回认证类错误 |
| `handshake_failed` / `initialize_failed` | 握手未完成，或返回非认证类错误 |
