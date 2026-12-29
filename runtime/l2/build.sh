#!/usr/bin/env bash
# 构建 TEDA L2 运行镜像，并打印镜像 ID 与标签。
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")"

IMAGE="${TEDA_L2_IMAGE:-teda-l2:dev}"

docker build --label org.teda.runtime=l2 -t "${IMAGE}" -f Dockerfile .
docker image inspect "${IMAGE}" \
  --format 'IMAGE_ID={{.Id}}
ARCH={{.Architecture}} OS={{.Os}}
LABEL={{index .Config.Labels "org.teda.runtime"}}
SIZE={{.Size}}
REPO_DIGESTS={{json .RepoDigests}}'
