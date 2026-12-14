#!/usr/bin/env bash
# F3 验收：每仓 grail ci --validate-only（离线，只校验配置与 Git 输入）。
set -u
HA=/home/lnb/Desktop/HA
GRAIL="$HA/maintanance/Grail/grail"
declare -A REPOS=(
  [hrpauth]=hrpauth/Armorial-Core
  [haygg]=hrpauth/HRPAuth-Yggdrasil-API
  [hasl]=hrpauth/HASkinLib
  [hasp]=hrpauth/HASkinProxy
  [sdkhandler]=hrpauth/HA-WebUI-SDKHandler
  [winnerproxy]=hrpauth/WinnerProxy
  [mca]=matchcore/MatchCoreArena-Server
  [avalon]=rw/Avalon
  [cascade]=rw/Cascade
  [ha-cupbearer]=maintanance/Cupbearer
  [cupbearer-webui]=maintanance/Cupbearer-WebUI
  [velocitygate]=matchcore/MatchCoreArena-VelocityGate
  [bedwarsrel-mca]=matchcore/BedwarsRel-MCA
)
: > /tmp/phaseF1/f3-validate-summary.log
for p in hrpauth haygg hasl hasp sdkhandler winnerproxy mca avalon cascade ha-cupbearer cupbearer-webui velocitygate bedwarsrel-mca; do
  d="$HA/${REPOS[$p]}"
  if (cd "$d" && "$GRAIL" ci --config delivery.yaml --environment production --project "$p" --validate-only) >/tmp/phaseF1/f3-validate-$p.log 2>&1; then
    echo "$p PASS" | tee -a /tmp/phaseF1/f3-validate-summary.log
  else
    echo "$p FAIL" | tee -a /tmp/phaseF1/f3-validate-summary.log
  fi
done
