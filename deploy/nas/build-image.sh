#!/bin/bash
# Songloft NAS 镜像构建（WSL 侧权威路径）。
#
# 纪律：镜像构建必须在 WSL 侧完成——Go 交叉编译（GOOS=linux）与 docker build 都在 WSL。
# 不再走 Windows cmd.exe 交叉编译那条历史路径（dev/reverse/.../build-songloft-nas.sh）。
# Dockerfile.nas 的 COPY ${SONGLOFT_BIN} 把 WSL 侧二进制带入镜像，构建上下文本身即 WSL。
#
# 用法（仓库根，WSL）：bash deploy/nas/build-image.sh
# 纪律强约束：每次镜像构建必须先过 preflight（漂移/凭据键校验），失败即中止，不靠调用方记得。
# 前置：clients/player-build/web-embedded 存在（full 嵌前端）。
set -euo pipefail
SR="$(cd "$(dirname "$0")/../.." && pwd)"
cd "$SR"

BIN=bin/songloft-linux-amd64-full
export DOCKER_CONFIG="${DOCKER_CONFIG:-/tmp/docker-config}"

echo "=== [0] 强制 preflight（每次构建必检；镜像新鲜度由重建后 deploy.sh 复检）==="
PREFLIGHT_SKIP_IMAGE=1 bash "$SR/deploy/nas/preflight.sh" || { echo "preflight 未通过，禁止构建镜像"; exit 1; }

echo "=== [0b] full 前端产物存在 ==="
[ -f clients/player-build/web-embedded/index.html ] || { echo "缺 web-embedded 前端产物"; exit 1; }

echo "=== [1] 备份现有 full 二进制 ==="
if [ -f "$BIN" ]; then
  STAMP="$(date -u +%Y%m%d-%H%M%S)"
  cp -f "$BIN" "${BIN}.bak-pre-build-${STAMP}"
  ls -lh "${BIN}.bak-pre-build-${STAMP}"
fi

echo "=== [2] WSL 侧交叉编译 full 二进制（嵌前端，无 UPX）==="
VER="$(git describe --tags --always | sed 's/^v//')"
COMMIT="$(git rev-parse --short HEAD)"
BTIME="$(date -u '+%Y-%m-%d_%H:%M:%S')"
echo "VERSION=$VER COMMIT=$COMMIT BUILD_TIME=$BTIME"
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 GOAMD64=v1 \
  go build -ldflags="-s -w -X songloft/internal/version.Version=$VER \
-X songloft/internal/version.GitCommit=$COMMIT \
-X songloft/internal/version.BuildTime=$BTIME" -o "$BIN" .
ls -lh "$BIN"
file "$BIN" | head -1

echo "=== [3] WSL 侧 docker build 镜像（Dockerfile.nas）==="
docker build -f Dockerfile.nas \
  --build-arg SONGLOFT_BIN="$BIN" -t songloft-fork:full . 2>&1 | tail -15

echo "=== [4] 验证镜像版本 ==="
docker run --rm --entrypoint sh songloft-fork:full \
  -c "strings /app/songloft | grep -m1 '$VER' || echo 'no version string'" 2>&1 | head -3
echo "=== DONE (WSL 侧镜像已构建，未推 NAS；推 NAS 用 deploy/nas/deploy.sh) ==="
