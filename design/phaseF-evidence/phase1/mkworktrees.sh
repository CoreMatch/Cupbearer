#!/usr/bin/env bash
# F1 前置：为每个待发布仓在 /tmp/phaseF1/clean 建 HEAD 的分离式 worktree，
# 保持 HA 目录相对层级（delivery.yaml 的 env_manifest 是 ../../maintanance/Cupbearer/... 相对路径）。
set -u
HA=/home/lnb/Desktop/HA
CLEAN=/tmp/phaseF1/clean
mkdir -p "$CLEAN"
for rel in maintanance/Cupbearer maintanance/Cupbearer-WebUI maintanance/Grail \
           hrpauth/Armorial-Core hrpauth/HRPAuth-Yggdrasil-API hrpauth/HASkinLib \
           hrpauth/HASkinProxy hrpauth/HA-WebUI-SDKHandler hrpauth/WinnerProxy \
           matchcore/MatchCoreArena-Server matchcore/MatchCoreArena-VelocityGate \
           matchcore/BedwarsRel-MCA rw/Avalon rw/Cascade; do
  d="$CLEAN/$rel"
  if [ -d "$d" ]; then echo "exists $rel"; continue; fi
  mkdir -p "$(dirname "$d")"
  lg="/tmp/phaseF1/f1-worktree-$(echo "$rel" | tr '/' '_').log"
  if git -C "$HA/$rel" worktree add --detach "$d" HEAD >"$lg" 2>&1; then
    echo "OK   $rel @ $(git -C "$d" rev-parse --short=12 HEAD) dirty=$(git -C "$d" status --porcelain | wc -l)"
  else
    echo "FAIL $rel: $(tail -2 "$lg" | tr '\n' ' ')"
  fi
done
