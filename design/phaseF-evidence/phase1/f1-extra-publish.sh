#!/usr/bin/env bash
# F1 补充发布：Grail CLI 自身（本仓无 delivery.yaml，走 grail 旗标模式）与
# aaPanel 插件 ZIP（GitHub Release CoreMatch/Cupbearer-aaPanel v1.2.0 资产，
# 本机 dist 副本与资产 SHA-256 一致）。口径沿用 publish-ci.sh。
set -u
HA=/home/lnb/Desktop/HA
GRAIL="$HA/maintanance/Grail/grail"
# 脱敏（第六段方案a）：口令不落盘，运行前 export SSHPASS=<root@www.lan 口令>（值见工作区 AGENTS.md 生产环境节）
SSH="sshpass -e ssh -o StrictHostKeyChecking=no root@www.lan"
export GRAIL_PUBLISH_TOKEN=$($SSH 'python3 -c "import json;print(json.load(open(\"/www/wwwroot/grail-origin/credentials.json\"))[\"publish_tokens\"][0][\"token\"])"')
export GRAIL_READ_TOKEN=$($SSH 'python3 -c "import json;print(json.load(open(\"/www/wwwroot/grail-origin/credentials.json\"))[\"read_tokens\"][0][\"token\"])"')
BASE=http://www.lan:2780
W=/tmp/phaseF1/out
mkdir -p "$W"

echo "=== grail CLI 构建（干净 worktree @ $(git -C /tmp/phaseF1/clean/maintanance/Grail rev-parse --short=12 HEAD)）"
( cd /tmp/phaseF1/clean/maintanance/Grail && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
    go build -trimpath -ldflags="-s -w" -o "$W/grail" . ) && ls -l "$W/grail"

GCOMMIT=$(git -C "$HA/maintanance/Grail" rev-parse HEAD)
GSHORT=$(git -C "$HA/maintanance/Grail" rev-parse --short=12 HEAD)
GVER="ci-${GSHORT}-$(date -u +%Y%m%d%H%M%S)"
echo "--- publish grail $GVER"
"$GRAIL" --base-url "$BASE" --project grail --channel ci --version "$GVER" \
  --builder "ci:phaseF1" --commit "$GCOMMIT" \
  --resource "grail:linux-amd64:$W/grail" 2>&1 | tee /tmp/phaseF1/f1-publish-grail-flagmode.log

echo "=== aaPanel 插件 ZIP（dist 副本 == Release 资产 c3e28a41…）"
ZIP="$HA/maintanance/Cupbearer-aaPanel/dist/ha_service_guard-1.2.0.zip"
ZDIG=$(sha256sum "$ZIP" | cut -d' ' -f1)
ACOMMIT=$(git -C "$HA/maintanance/Cupbearer-aaPanel" rev-parse HEAD)
AVER="release-1.2.0-$(date -u +%Y%m%d%H%M%S)"
echo "sha256=$ZDIG commit=$ACOMMIT version=$AVER" | tee /tmp/phaseF1/f1-publish-aapanel.log
"$GRAIL" --base-url "$BASE" --project ha-service-guard-plugin --channel ci --version "$AVER" \
  --builder "ci:phaseF1" --commit "$ACOMMIT" \
  --resource "ha_service_guard:any:$ZIP" 2>&1 | tee -a /tmp/phaseF1/f1-publish-aapanel.log
