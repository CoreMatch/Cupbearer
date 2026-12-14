#!/usr/bin/env bash
# F1 发布：逐仓 grail ci --publish（干净 worktree 构建，channel=ci）。
# 原站旧 hasd 无 /v1/deliveries，故本遍统一 --no-submit-delivery；F4 升级后补交交付版本。
set -u
HA=/home/lnb/Desktop/HA
CLEAN=/tmp/phaseF1/clean
GRAIL="$HA/maintanance/Grail/grail"
# 脱敏（第六段方案a）：口令不落盘，运行前 export SSHPASS=<root@www.lan 口令>（值见工作区 AGENTS.md 生产环境节）
SSH="sshpass -e ssh -o StrictHostKeyChecking=no root@www.lan"
export GRAIL_PUBLISH_TOKEN=$($SSH 'python3 -c "import json;print(json.load(open(\"/www/wwwroot/grail-origin/credentials.json\"))[\"publish_tokens\"][0][\"token\"])"')
export GRAIL_READ_TOKEN=$($SSH 'python3 -c "import json;print(json.load(open(\"/www/wwwroot/grail-origin/credentials.json\"))[\"read_tokens\"][0][\"token\"])"')
export GRAIL_ROOT_PUBLIC_KEY=Xhhey4yY1D2jLv9HSCutMcZWqfihBuY4ObNNtFXcyH0=
echo "tokens: pub=${#GRAIL_PUBLISH_TOKEN} read=${#GRAIL_READ_TOKEN}"

ORDER="hasl hasp sdkhandler winnerproxy haygg hrpauth mca ha-cupbearer cupbearer-webui cascade avalon velocitygate bedwarsrel-mca"
declare -A REPOS=(
  [hasl]=hrpauth/HASkinLib
  [hasp]=hrpauth/HASkinProxy
  [sdkhandler]=hrpauth/HA-WebUI-SDKHandler
  [winnerproxy]=hrpauth/WinnerProxy
  [haygg]=hrpauth/HRPAuth-Yggdrasil-API
  [hrpauth]=hrpauth/Armorial-Core
  [mca]=matchcore/MatchCoreArena-Server
  [avalon]=rw/Avalon
  [cascade]=rw/Cascade
  [cupbearer-webui]=maintanance/Cupbearer-WebUI
  [ha-cupbearer]=maintanance/Cupbearer
  [velocitygate]=matchcore/MatchCoreArena-VelocityGate
  [bedwarsrel-mca]=matchcore/BedwarsRel-MCA
)
ONLY="${1:-}"
: > /tmp/phaseF1/f1-publish-summary.log
for p in $ORDER; do
  [ -n "$ONLY" ] && { [ "$ONLY" != "$p" ] && continue; }
  d="$CLEAN/${REPOS[$p]}"
  lg="/tmp/phaseF1/f1-publish-$p.log"
  echo "$(date -u +%T) ---- $p (${REPOS[$p]})" | tee -a /tmp/phaseF1/f1-publish-summary.log
  ( cd "$d" && "$GRAIL" ci --config delivery.yaml --environment production --project "$p" \
      --publish --no-submit-delivery ) >"$lg" 2>&1
  rc=$?
  line=$(grep -E "^$p +[a-z]" "$lg" | tail -1)
  echo "$p rc=$rc ${line:-$(tail -1 "$lg" | head -c 220)}" | tee -a /tmp/phaseF1/f1-publish-summary.log
done
echo "ALL DONE" | tee -a /tmp/phaseF1/f1-publish-summary.log
