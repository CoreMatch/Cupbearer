#!/usr/bin/env bash
# F1b：F4 之后补交交付版本（新 hasd 提供 POST /v1/deliveries）。
# 幂等：已发布的构建 identity 会被 grail ci 判为 skipped（不重新构建/上传），
# 只提交交付记录。节点侧策略未配置规则 → 交付处置为 register-only，不会触发动作。
# 跳过：cascade（干净检出检查未通过，产物未发布，交付必然被缺产物门禁挡住）、
#       velocitygate / bedwarsrel-mca（kind: plugin，无 desired 期望配置，本就不提交交付）。
set -uo pipefail
CLEAN=/tmp/phaseF1/clean
GRAIL=/tmp/phaseF1/out/grail   # 由干净 Grail 检出（93716e9）构建，与发布的 grail 产物同一构建口径
LOGD=/tmp/phaseF1
export GRAIL_ROOT_PUBLIC_KEY='Xhhey4yY1D2jLv9HSCutMcZWqfihBuY4ObNNtFXcyH0='
# 脱敏（第六段方案a）：口令不落盘，运行前 export SSHPASS=<root@www.lan 口令>（值见工作区 AGENTS.md 生产环境节）
SSH="sshpass -e ssh -o StrictHostKeyChecking=no root@www.lan"
read -r GRAIL_PUBLISH_TOKEN GRAIL_READ_TOKEN <<<"$($SSH 'python3 -c "import json;c=json.load(open(\"/www/wwwroot/grail-origin/credentials.json\"));print(c[\"publish_tokens\"][0][\"token\"],c[\"read_tokens\"][0][\"token\"])"')"
export GRAIL_PUBLISH_TOKEN GRAIL_READ_TOKEN

# <发布项目名>|<干净工作树相对路径>
PROJECTS=(
  "hrpauth|hrpauth/Armorial-Core"
  "haygg|hrpauth/HRPAuth-Yggdrasil-API"
  "hasl|hrpauth/HASkinLib"
  "hasp|hrpauth/HASkinProxy"
  "sdkhandler|hrpauth/HA-WebUI-SDKHandler"
  "winnerproxy|hrpauth/WinnerProxy"
  "mca|matchcore/MatchCoreArena-Server"
  "avalon|rw/Avalon"
  "cupbearer-webui|maintanance/Cupbearer-WebUI"
  "ha-cupbearer|maintanance/Cupbearer"
)
: > "$LOGD/f1b-summary.log"
for entry in "${PROJECTS[@]}"; do
  p="${entry%%|*}"; rel="${entry##*|}"
  dir="$CLEAN/$rel"
  echo "===== $p ($rel) $(date -u +%T)"
  if [[ ! -d "$dir" ]]; then echo "$p|no-worktree" >>"$LOGD/f1b-summary.log"; continue; fi
  ( cd "$dir" && "$GRAIL" ci --config delivery.yaml --environment production --project "$p" --publish ) \
    >"$LOGD/f1b-$p.log" 2>&1
  rc=$?
  did=$(grep -oE 'delivery [^ ]+ submitted' "$LOGD/f1b-$p.log" | head -1 | awk '{print $2}')
  st=$(grep -oE 'delivery [^ ]+ submitted \([^)]*\)' "$LOGD/f1b-$p.log" | head -1 | sed 's/.*(\([^)]*\))/\1/')
  echo "$p|rc=$rc|delivery=${did:-none}|${st:-}" >>"$LOGD/f1b-summary.log"
  tail -3 "$LOGD/f1b-$p.log"
done
echo "===== 原点交付记录"
curl -s -m 15 -H "Authorization: Bearer $GRAIL_READ_TOKEN" http://www.lan:2780/v1/deliveries \
  | tee "$LOGD/f1b-origin-deliveries.json" | python3 -c "
import json,sys
d=json.load(sys.stdin)
items=d.get('deliveries') or d.get('items') or []
print('count', len(items), 'cursor', repr(d.get('cursor', d.get('next_cursor'))))
for it in (items if isinstance(items,list) else []):
    print('  ', it.get('delivery_id'), 'seq', it.get('seq'), it.get('issued_at'), str(it.get('services') or it.get('service_count') or '')[:60])
"
echo "===== 节点侧交付与状态（策略处置应为 register_only）"
curl -s -m 20 http://www.lan:2700/api/v1/deploy/deliveries > "$LOGD/f1b-node-deliveries.json" 2>&1
head -c 1500 "$LOGD/f1b-node-deliveries.json"; echo
echo "===== 进程未被波及"
$SSH 'pgrep -x hasd | tr "\n" " "; echo; ps -o lstart=,etime= -p $(pgrep -x hasd | head -1);
      grep -c "orchestration enabled" /www/wwwlogs/go/cupbearer.log'
curl -s -m 20 http://www.lan:2700/api/v1/deploy/status -o "$LOGD/f1b-status.json" -w "deploy_status=%{http_code}\n"
python3 - <<PY
import json
d=json.load(open("$LOGD/f1b-status.json"))["data"]["projects"]
print("healthy:",sum(1 for x in d if x.get("healthy")),"/",len(d))
for x in sorted(d,key=lambda y:y["project"]):
    print(f"   {x['project']:<22} declared={x.get('declared_version')} active={x.get('active_version')} healthy={x.get('healthy')}")
PY
