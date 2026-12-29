#!/usr/bin/env bash
# 交叉构建 teda、teda-backend、teda-mcp 与 teda-model：windows/darwin/linux × amd64/arm64，CGO 关闭。
# 只做构建，不在目标系统上运行；产物默认写到 dist/<os>_<arch>/，可用 OUT_DIR 改写。
# 用法：scripts/build-matrix.sh [--webui] [os/arch ...]，不带参数时构建全部六个目标。
# 在干净的 Linux 工作树先运行 (cd web && npm ci)。分发包默认只构建本机目标。
# 六目标制包（Windows 需要 zip）：scripts/build-matrix.sh --package --webui \
#   linux/amd64 linux/arm64 windows/amd64 windows/arm64 darwin/amd64 darwin/arm64
# OUT_DIR 下检查外层 *.sha256，解包后按 README.txt 核对 SHA256SUMS 和启动。
set -euo pipefail

cd "$(dirname "$0")/.."
export CGO_ENABLED=0

build_flags=(-trimpath)
webui=0
package=0
while [ "$#" -gt 0 ]; do
  case "$1" in
    --webui) webui=1 ;;
    --package) package=1 ;;
    *) break ;;
  esac
  shift
done
if [ "$webui" -eq 1 ]; then
  build_flags+=(-tags webui)
fi

progs=(teda teda-backend teda-mcp teda-model)
out_root="${OUT_DIR:-dist}"

assert_release_source() {
  local actual_revision status file
  actual_revision="$(git rev-parse HEAD)"
  status="$(git status --porcelain --untracked-files=normal)"
  if [[ "$actual_revision" != "$revision" || -n "$status" ]]; then
    echo "打包需要保持同一提交和干净的工作树，请先核对 Git 状态。" >&2
    return 1
  fi
  for file in web/.env web/.env.local web/.env.production web/.env.production.local; do
    if [[ -e "$file" || -L "$file" ]]; then
      echo "分发构建不能读取本机网页环境文件：$file" >&2
      return 1
    fi
  done
}

verify_release_examples() (
  local snapshot="web/src/agents/release-examples.json" generated
  generated="$(mktemp "${TMPDIR:-/tmp}/teda-release-examples.XXXXXXXX")"
  trap 'rm -f -- "$generated"' EXIT
  GOOS="$(go env GOHOSTOS)" GOARCH="$(go env GOHOSTARCH)" \
    GOPROXY=off GOTOOLCHAIN=local go run -mod=readonly ./scripts/release-examples > "$generated"
  if ! cmp -s "$snapshot" "$generated"; then
    echo "发布示例快照与本机复跑结果不一致。请运行 go run ./scripts/release-examples 核对并更新 $snapshot。" >&2
    return 1
  fi
  echo "verified release examples: 女装售前 W02、太空飞车 G10"
)

write_quickstart() {
  local os="$1" label="$2" check="sha256sum -c SHA256SUMS"
  echo "TEDA 本机试用包  $label"
  cat <<'EOF'

请核对系统和处理器。darwin 代表 macOS，amd64 代表 x86_64。
从可信来源取得压缩包和对应的 .sha256，核对摘要后解压到空目录。
保留整个目录结构。在本文件所在目录打开终端，先校验包内文件并对照
SOURCE_REVISION 中的完整提交号。任一项不符请停止。
EOF
  if [[ "$os" == windows ]]; then
    cat <<'EOF'

在 PowerShell 中核对
  Get-Content .\SHA256SUMS | ForEach-Object {
    $hash, $file = $_ -split '  ', 2
    if ((Get-FileHash -LiteralPath $file -Algorithm SHA256 -ErrorAction Stop).Hash -ne $hash) { throw "校验失败 $file" }
  }
  Get-Content .\SOURCE_REVISION

查看版本并启动本机多工程看板
  $teda = (Resolve-Path -LiteralPath .\bin\teda.exe).Path
  & $teda version
  & $teda web -a 127.0.0.1:0
EOF
  else
    if [[ "$os" == darwin ]]; then
      check="shasum -a 256 -c SHA256SUMS"
    fi
    printf '\n在终端中核对\n  %s\n  cat SOURCE_REVISION\n' "$check"
    cat <<'EOF'

查看版本并启动本机多工程看板
  teda="$PWD/bin/teda"
  "$teda" version
  "$teda" web -a 127.0.0.1:0
EOF
  fi
  cat <<'EOF'

在浏览器打开终端打印的完整地址。Ctrl+C 停止看板，已启动的受管任务可能继续。

可选，单独打开一个已有工程
在用户主目录新建 current.json，内容为 {"current":true}。如文件已存在，
请另选文件名并相应修改命令。停止看板后，在同一终端切换到已授权的
实际工程目录，确认当前位置后再执行下列命令。不要在解包目录执行。
EOF
  if [[ "$os" == windows ]]; then
    printf '%s\n' '  & $teda web -c "$HOME\current.json"'
  else
    echo '  "$teda" web -c "$HOME/current.json"'
  fi
  cat <<'EOF'

包内不含模型权重、密钥、登录信息或执行环境。对话和编码需另行配置。
摘要只用于核对文件完整性。本试用包没有发行签名或公证。
EOF
}

package_target() (
  umask 022
  local os="${1%/*}" arch="${1#*/}" filename="$2" stage archive checksum prog ext=""
  local label="${filename%%.*}"
  if [[ "$os" == windows ]]; then
    ext=.exe
  fi
  archive="$out_root/$filename"
  checksum="$archive.sha256"
  stage="$(mktemp -d "$out_root/.teda-package.XXXXXXXX")"
  trap 'rm -rf -- "$stage"' EXIT
  mkdir -p "$stage/$label/bin"
  for prog in "${progs[@]}"; do
    GOOS="$os" GOARCH="$arch" go build "${build_flags[@]}" -o "$stage/$label/bin/$prog$ext" "./cmd/$prog"
  done
  assert_release_source
  git archive "$revision" "${release_files[@]}" | tar -xf - -C "$stage/$label"
  printf '%s\n' "$revision" > "$stage/$label/SOURCE_REVISION"
  write_quickstart "$os" "$label" > "$stage/$label/README.txt"
  (
    cd "$stage/$label"
    sha256sum SOURCE_REVISION README.txt bin/* "${release_files[@]}" > SHA256SUMS
  )
  (
    cd "$stage"
    if [[ "$os" == windows ]]; then
      ZIPOPT= ZIP= zip -qr "$filename" "$label"
    else
      tar -czf "$filename" "$label"
    fi
    sha256sum "$filename" > "$filename.sha256"
  )
  assert_release_source
  ln -T -- "$stage/$filename.sha256" "$checksum"
  if ! ln -T -- "$stage/$filename" "$archive"; then
    unlink -- "$checksum"
    return 1
  fi
  echo "packaged $archive"
)

if [ "$package" -eq 1 ]; then
  if [[ "$webui" -ne 1 || "$(go env GOHOSTOS)" != linux ]]; then
    echo "分发包须在 Linux 主机上使用 --package --webui 构建。" >&2
    exit 1
  fi
  targets=("$@")
  if [ "${#targets[@]}" -eq 0 ]; then
    targets=("linux/$(go env GOHOSTARCH)")
  fi
  revision="$(git rev-parse HEAD)"
  assert_release_source
  declare -A filenames=()
  for target in "${targets[@]}"; do
    case "$target" in
      linux/amd64|linux/arm64|darwin/amd64|darwin/arm64) suffix=tar.gz ;;
      windows/amd64|windows/arm64)
        command -v zip >/dev/null || { echo "Windows 制包需要 zip。" >&2; exit 1; }
        suffix=zip ;;
      *) echo "不支持的分发目标：$target" >&2; exit 1 ;;
    esac
    if [[ -n "${filenames[$target]:-}" ]]; then
      echo "重复的分发目标：$target" >&2
      exit 1
    fi
    filenames[$target]="teda-${target/\//-}-${revision:0:12}.$suffix"
    archive="$out_root/${filenames[$target]}"
    if [[ -e "$archive" || -L "$archive" || -e "$archive.sha256" || -L "$archive.sha256" ]]; then
      echo "发行文件已存在，请更换 OUT_DIR：$archive" >&2
      exit 1
    fi
  done
  roles=(chat adviser draft-question diagnostic coding-plan coding-execute presales-language data-display
    workspace action-offer l1-action l2-summary l3-domain l3-experience
    l3-debug l3-adviser l3-fix l3-verify l4-route l5)
  release_files=(
    scripts/feedback_stats.py scripts/feedback_snapshot.py scripts/feedback_trends.py
    scripts/feedback_governance.py scripts/feedback_trends.html
  )
  for role in "${roles[@]}"; do
    release_files+=("runtime/prompts/$role.md")
  done
  for file in "${release_files[@]}"; do
    entry="$(git ls-tree "$revision" -- "$file")"
    case "$entry" in
      '100644 blob '*|'100755 blob '*) ;;
      *) echo "提交中的公开发行资源须为普通文件：$file" >&2; exit 1 ;;
    esac
  done
  verify_release_examples
  (cd web && npm run build)
  assert_release_source
  mkdir -p "$out_root"
  out_root="$(cd "$out_root" && pwd)"
  for target in "${targets[@]}"; do
    package_target "$target" "${filenames[$target]}"
  done
  exit 0
fi

if [[ "$webui" -eq 1 && ( ! -f web/dist/index.html || ! -f web/dist/admin.html ) ]]; then
  echo "缺少网页资源，请先在 web 目录运行 npm ci 和 npm run build。" >&2
  exit 1
fi

if [ "$#" -gt 0 ]; then
  targets=("$@")
else
  targets=(windows/amd64 windows/arm64 darwin/amd64 darwin/arm64 linux/amd64 linux/arm64)
fi
failed=0
for target in "${targets[@]}"; do
  if [[ "$target" != */* ]]; then
    echo "FAILED invalid target $target (expected os/arch)" >&2
    failed=1
    continue
  fi
  goos="${target%/*}"
  goarch="${target#*/}"
  if [ -z "$goos" ] || [ -z "$goarch" ] || [[ "$goarch" == */* ]]; then
    echo "FAILED invalid target $target (expected os/arch)" >&2
    failed=1
    continue
  fi
  out="${out_root}/${goos}_${goarch}"
  ext=""
  [ "$goos" = "windows" ] && ext=".exe"
  mkdir -p "$out"
  for prog in "${progs[@]}"; do
    if GOOS="$goos" GOARCH="$goarch" go build "${build_flags[@]}" -o "$out/$prog$ext" "./cmd/$prog"; then
      echo "built $out/$prog$ext"
    else
      echo "FAILED $goos/$goarch $prog" >&2
      failed=1
    fi
  done
done
echo "go: $(go version)"
echo "仅完成构建；这些二进制未在 windows 或 darwin 上运行过。"
exit "$failed"
