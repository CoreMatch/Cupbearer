#!/usr/bin/env bash
# F3 提交：每仓只 explicit add deploy-manifest.yaml（绝不裹入既有脏文件），原子提交后 push。
set -u
HA=/home/lnb/Desktop/HA
MSG="切源：部署清单产物来源由 local_path 改为 grail

HA 生产切换第一段 F3（2026-12-14）。baremetal.artifact（插件仓为
plugin.artifact）的 source 由 local_path 切到 Grail 原点：
base_url http://www.lan:2780、渠道 ci、版本取渠道 latest、信任锚留在
部署端凭据文件。原 local_path / local_versions 口径降级为注释保留，
供人工回切；未删除任何清单事实。grail ci --validate-only 通过。"
: > /tmp/phaseF1/f3-commits.log
for rel in hrpauth/Armorial-Core hrpauth/HRPAuth-Yggdrasil-API hrpauth/HASkinLib \
           hrpauth/HASkinProxy hrpauth/HA-WebUI-SDKHandler hrpauth/WinnerProxy \
           matchcore/MatchCoreArena-Server rw/Avalon rw/Cascade \
           maintanance/Cupbearer maintanance/Cupbearer-WebUI \
           matchcore/MatchCoreArena-VelocityGate matchcore/BedwarsRel-MCA; do
  d="$HA/$rel"
  br="$(git -C "$d" rev-parse --abbrev-ref HEAD)"
  {
    echo "########## $rel ($br)"
    git -C "$d" show --stat --oneline --name-only HEAD | head -3
    git -C "$d" add -- deploy-manifest.yaml || { echo "ADD_FAILED"; continue; }
    staged="$(git -C "$d" diff --cached --name-only | tr '\n' ' ')"
    echo "staged: $staged"
    if [ "$staged" != "deploy-manifest.yaml " ]; then echo "STAGE_UNEXPECTED"; git -C "$d" status --porcelain; continue; fi
    git -C "$d" commit -q -m "$MSG" && echo "committed: $(git -C "$d" rev-parse --short=12 HEAD)"
    git -C "$d" push origin "HEAD:$br" 2>&1 | tail -2
    echo "post-push dirty:"; git -C "$d" status --porcelain | head -8
  } >>/tmp/phaseF1/f3-commits.log 2>&1
done
tail -c 2500 /tmp/phaseF1/f3-commits.log
