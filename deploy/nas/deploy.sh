#!/bin/bash
# Songloft 镜像推 NAS + 重建容器（WSL 侧权威路径）。
# 前置：deploy/nas/build-image.sh 已在 WSL 构建好 songloft-fork:full；preflight.sh 通过。
# 流程：docker save | ssh docker load → 打回滚 tag → compose up -d --force-recreate → 健康/版本校验。
set -euo pipefail
export DOCKER_CONFIG="${DOCKER_CONFIG:-/tmp/docker-config}"
NAS="${NAS:-zxsadmin@10.10.10.2}"
DIR="/volume2/docker/songloft"
TAG="songloft-fork:full"

echo "=== [0] preflight（漂移/凭据；镜像新鲜度在重建后复检）==="
PREFLIGHT_SKIP_IMAGE=1 bash "$(dirname "$0")/preflight.sh"

echo "=== [1] NAS 上当前镜像打回滚 tag ==="
CUR_ID="$(ssh -o BatchMode=yes "$NAS" "/usr/local/bin/docker images --format '{{.ID}}' $TAG 2>/dev/null | head -1")"
if [ -n "$CUR_ID" ]; then
  ssh -o BatchMode=yes "$NAS" "/usr/local/bin/docker tag $CUR_ID songloft-fork:rollback-pre-lastframe-20261217" 2>&1 | tail -2
  echo "rollback tag -> $CUR_ID"
fi

echo "=== [2] 推镜像（WSL docker save | ssh docker load）==="
docker save "$TAG" | ssh -o BatchMode=yes "$NAS" '/usr/local/bin/docker load' 2>&1 | tail -3

echo "=== [3] recreate 容器 ==="
ssh -o BatchMode=yes "$NAS" "cd $DIR && /usr/local/bin/docker compose up -d --force-recreate" 2>&1 | tail -10

echo "=== [4] 等待健康 + 版本 ==="
sleep 25
curl -s --max-time 10 http://10.10.10.2:58091/api/v1/version 2>&1; echo ""
curl -s -o /dev/null -w "health http=%{http_code}\n" --max-time 10 http://10.10.10.2:58091/api/v1/health 2>&1

echo "=== [5] 容器状态 ==="
ssh -o BatchMode=yes "$NAS" "/usr/local/bin/docker ps --format '{{.Names}}\t{{.Image}}\t{{.Status}}' | grep songloft" 2>&1 | head -3

echo "=== [6] 新 verifier 版本串存在 ==="
ssh -o BatchMode=yes "$NAS" "/usr/local/bin/docker exec songloft sh -c 'strings /app/songloft | grep -m1 split-v2-20261217 || echo NO'" 2>&1 | head -2

echo "=== [7] 复检 preflight（镜像新鲜度 vs 仓库 HEAD）==="
bash "$(dirname "$0")/preflight.sh"
