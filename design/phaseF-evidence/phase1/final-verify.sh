#!/usr/bin/env bash
# 收尾核对：原点 ci 渠道 latest 与各仓 F3 提交的一致性（台账矩阵的唯一事实源）。
set -uo pipefail
# 脱敏（第六段方案a）：口令不落盘，运行前 export SSHPASS=<root@www.lan 口令>（值见工作区 AGENTS.md 生产环境节）
SSH="sshpass -e ssh -o StrictHostKeyChecking=no root@www.lan"
RD=$($SSH 'python3 -c "import json;print(json.load(open(\"/www/wwwroot/grail-origin/credentials.json\"))[\"read_tokens\"][0][\"token\"])"')
declare -A REPO=(
  [hrpauth]=hrpauth/Armorial-Core [haygg]=hrpauth/HRPAuth-Yggdrasil-API [hasl]=hrpauth/HASkinLib
  [hasp]=hrpauth/HASkinProxy [sdkhandler]=hrpauth/HA-WebUI-SDKHandler [winnerproxy]=hrpauth/WinnerProxy
  [mca]=matchcore/MatchCoreArena-Server [avalon]=rw/Avalon [cascade]=rw/Cascade
  [cupbearer-webui]=maintanance/Cupbearer-WebUI [ha-cupbearer]=maintanance/Cupbearer
  [velocitygate]=matchcore/MatchCoreArena-VelocityGate [bedwarsrel-mca]=matchcore/BedwarsRel-MCA
  [grail]=maintanance/Grail
)
echo "project|latest_version|seq|resources|manifest_source|repo_dirty_pushed"
for p in hrpauth haygg hasl hasp sdkhandler winnerproxy mca avalon cascade cupbearer-webui ha-cupbearer velocitygate bedwarsrel-mca grail ha-service-guard-plugin; do
  curl -s -m 15 -H "Authorization: Bearer $RD" "http://www.lan:2780/v1/projects/$p/channels/ci/resolve?version=latest" -o /tmp/phaseF1/final-resolve-$p.json
  line=$(python3 -c "
import json
d=json.load(open('/tmp/phaseF1/final-resolve-$p.json'))
if 'version' not in d: print('NONE|-|-|'+str(d.get('code') or d.get('error'))[:60]); raise SystemExit
print(d['version'], d.get('seq'), ';'.join(f\"{r['name']}@{r['platform']}:{r['digest'][7:19]}({r['size']})\" for r in d['resources']))")
  rel=${REPO[$p]:-}
  src="-"; pushed="-"
  if [[ -n "$rel" ]]; then
    m=/home/lnb/Desktop/HA/$rel/deploy-manifest.yaml
    if [[ -f "$m" ]]; then src=$(grep -A1 -E "^\s+artifact:" "$m" | grep -oE "source: [a-z_]+" | head -1 | cut -d' ' -f2); fi
    pushed=$(git -C /home/lnb/Desktop/HA/$rel rev-parse --short=12 HEAD 2>/dev/null)
    local_ahead=$(git -C /home/lnb/Desktop/HA/$rel rev-list --count @{u}..HEAD 2>/dev/null || echo "?")
    pushed="$pushed/unpushed=$local_ahead"
  fi
  echo "$p|$line|$src|$pushed"
done | tee /tmp/phaseF1/final-verify.log
