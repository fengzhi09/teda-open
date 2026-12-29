# syntax=docker/dockerfile:1
# 基础镜像按 digest 固定；Node ABI 必须与构建阶段一致，所以两阶段用同一 digest。
FROM node:24-bookworm-slim@sha256:115c0283a4266dd3efe6c0cd3841738842d8fd66fb8b4fd2eebbaee2ff7d27b8 AS build

# node-gyp 优先用镜像自带的 /usr/local/include/node 头文件，避免再下载头文件。
ENV npm_config_nodedir=/usr/local
RUN apt-get update \
 && apt-get install -y --no-install-recommends python3 make g++ \
 && rm -rf /var/lib/apt/lists/*

WORKDIR /opt/l2
COPY package.json package-lock.json ./

# 正常执行 install 脚本：better-sqlite3 需要 prebuild-install 或 node-gyp rebuild 得到本平台绑定。
# 前置副本缺绑定的直接原因是 npm 12 的 install-scripts 拦截挡掉了该脚本，这里显式放行。
RUN NPM_CONFIG_IGNORE_SCRIPTS=false \
    NPM_CONFIG_FOREGROUND_SCRIPTS=true \
    NPM_CONFIG_AUDIT=false \
    NPM_CONFIG_FUND=false \
    npm ci --ignore-scripts=false \
 && npm cache clean --force

# 构建阶段断言原生绑定可用，缺绑定时构建直接失败，不留到冒烟才发现。
RUN node -e "\
const Database = require('/opt/l2/node_modules/better-sqlite3');\
const db = new Database(':memory:');\
db.exec('CREATE TABLE t (x INTEGER)');\
db.prepare('INSERT INTO t VALUES (?)').run(42);\
const row = db.prepare('SELECT x FROM t').get();\
if (row.x !== 42) { throw new Error('sqlite in-memory mismatch'); }\
console.log('build-sqlite-ok', process.arch, process.versions.modules);\
"

FROM node:24-bookworm-slim@sha256:115c0283a4266dd3efe6c0cd3841738842d8fd66fb8b4fd2eebbaee2ff7d27b8

LABEL org.teda.runtime="l2"
# 临时 HOME：只读 rootfs 下由运行时的 tmpfs /tmp 提供，不挂宿主 HOME。
ENV HOME=/tmp/home \
    NPM_CONFIG_UPDATE_NOTIFIER=false

RUN mkdir -p /workspace && chown node:node /workspace
COPY --from=build --chown=node:node /opt/l2/node_modules /opt/l2/node_modules

USER node
WORKDIR /workspace

# 统一入口为 node；三个固定入口文件作为参数传入，见 README。
ENTRYPOINT ["node"]
CMD ["--version"]
