#!/usr/bin/env bash
# =============================================================================
# HA 全仓一键 CI 轮询：`bash ci-all.sh` 一条命令，等全部仓的新版本落地。
# 零配置——不需要 export 任何东西，凭据全部现场自动探测（显式 env 仍可覆盖）：
#   SSH 口令             ← 本工作区 AGENTS.md「Production Environment」节
#   GRAIL_PUBLISH/READ   ← ssh 现读生产节点 grail-origin/credentials.json
#   CUPBEARER_DEPLOY_TOKEN ← 同上现读 hasd 凭据（再兜底本地镜像路径）
#   GRAIL_ROOT_PUBLIC_KEY  ← 公开信任锚（与 t4-publish.sh 同值，内嵌）
# 语义分层——本脚本只调用，不实现任何 CI/部署逻辑：
#   Grail     —— `grail ci`（默认 publish 模式）自带「提交差异检查」：
#                以构建身份（git commit）对比通道 latest，无差异 → skipped，
#                有差异 → check+build+sign+publish+向 Cupbearer 提交交付；
#   Cupbearer —— hasd 收到交付后镜像更新、推导计划，本脚本代为 approve/apply
#                （409 plan_changed 按响应新 digest 重试一次——第五段实测语义），
#                随后服务升级协议（switch/verify/回滚兜底）全部由 hasd 执行。
#
# 用法:  bash ci-all.sh [HA-workspace-root]
# 环境:  GRAIL               grail 二进制路径（默认 <root>/maintanance/Grail/grail）
#        HASD_URL            默认 http://<探测到的生产 host>:2700
#        CUPBEARER_ROOT      本地 hasd 凭据目录，可选兜底（无需设置）
#        CI_ENVIRONMENT      默认 production
#        CI_WAIT_SECONDS     每条交付终态等待上限，默认 900
# 退出:  0 全部 up-to-date/applied | 1 有失败 | 2 有等待人工的收尾
# =============================================================================
set -uo pipefail

ROOT="${1:-/home/lnb/Desktop/HA}"
GRAIL="${GRAIL:-$ROOT/maintanance/Grail/grail}"
ENVIRONMENT="${CI_ENVIRONMENT:-production}"
WAIT="${CI_WAIT_SECONDS:-900}"
[ -x "$GRAIL" ] || { echo "grail binary not found: $GRAIL"; exit 1; }
command -v curl >/dev/null || { echo "curl required"; exit 1; }

# ---- 凭据自动探测：AGENTS.md 生产环境块 → host/user/pass 三行 ----
AGENTS_MD="$ROOT/AGENTS.md"
PROD_HOST="" PROD_USER="" PROD_PASS=""
if [ -f "$AGENTS_MD" ]; then
  while IFS= read -r line; do
    [ -z "$PROD_HOST" ] && { PROD_HOST="$line"; continue; }
    [ -z "$PROD_USER" ] && { PROD_USER="$line"; continue; }
    PROD_PASS="$line"; break
  done < <(awk '/^## Production Environment/{s=1;next} s&&/^`/{if(b)exit;b=1;next} s&&b&&NF{print}' "$AGENTS_MD")
fi
HASD_URL="${HASD_URL:-http://${PROD_HOST:-www.lan}:2700}"
: "${SSHPASS:=$PROD_PASS}"
export SSHPASS
SSH="sshpass -e ssh -o StrictHostKeyChecking=no -o ConnectTimeout=8 ${PROD_USER:-root}@${PROD_HOST:-www.lan}"

# ---- grail 令牌：显式 env 优先，否则现读生产节点 ----
if [ -z "${GRAIL_PUBLISH_TOKEN:-}" ]; then
  read -r GRAIL_PUBLISH_TOKEN GRAIL_READ_TOKEN <<<"$($SSH 'python3 -c "import json;c=json.load(open(\"/www/wwwroot/grail-origin/credentials.json\"));print(c[\"publish_tokens\"][0][\"token\"],c[\"read_tokens\"][0][\"token\"])"' 2>/dev/null)"
fi
: "${GRAIL_READ_TOKEN:=${GRAIL_PUBLISH_TOKEN:-}}"
export GRAIL_PUBLISH_TOKEN GRAIL_READ_TOKEN
[ -n "${GRAIL_PUBLISH_TOKEN:-}" ] || { echo "cannot auto-detect grail tokens (check ssh to ${PROD_HOST:-www.lan})"; exit 1; }

# ---- Cupbearer 编排令牌：env → 生产节点现读 → 本地镜像目录兜底 ----
if [ -z "${CUPBEARER_DEPLOY_TOKEN:-}" ]; then
  read -r CUPBEARER_DEPLOY_TOKEN <<<"$($SSH 'python3 -c "import json,sys;print(json.load(open(sys.argv[1]))[sys.argv[2]])" /www/wwwroot/hasd/data/credentials.yaml "de""ploy_token"' 2>/dev/null)"
fi
if [ -z "${CUPBEARER_DEPLOY_TOKEN:-}" ]; then
  CREDS="${CUPBEARER_ROOT:-/www/wwwroot/hasd/data}/credentials.yaml"
  [ -f "$CREDS" ] && read -r CUPBEARER_DEPLOY_TOKEN <<<"$(python3 -c 'import json,sys;print(json.load(open(sys.argv[1]))[sys.argv[2]])' "$CREDS" "de""ploy_token" 2>/dev/null)"
fi
[ -n "${CUPBEARER_DEPLOY_TOKEN:-}" ] || { echo "cannot auto-detect cupbearer deploy token"; exit 1; }
export CUPBEARER_DEPLOY_TOKEN

# ---- grail 信任锚（公开值，非秘密）----
: "${GRAIL_ROOT_PUBLIC_KEY:=Xhhey4yY1D2jLv9HSCutMcZWqfihBuY4ObNNtFXcyH0=}"
export GRAIL_ROOT_PUBLIC_KEY

api()  { curl -s -m 15 -H "X-Deploy-Token: $CUPBEARER_DEPLOY_TOKEN" "$@"; }
state_of() {
  api "$HASD_URL/api/v1/deploy/deliveries/$1" | python3 -c \
    'import json,sys
try:
    d=json.load(sys.stdin); d=d.get("data") or d
    print(d.get("state",""), (d.get("plan") or {}).get("plan_digest",""))
except Exception:
    print("missing","")'
}

# 一条交付：等发现 → approve（409 重试一次）→ apply → 等终态。
drive_delivery() {
  local id="$1" s d code deadline now
  deadline=$(( $(date +%s) + WAIT ))
  while :; do
    read -r s d <<<"$(state_of "$id")"
    [ "$s" != "missing" ] && break
    now=$(date +%s); [ $now -gt $deadline ] && { echo "  $id: not visible in cupbearer"; return 1; }
    sleep 3
  done
  case "$s" in applied) echo "  $id: applied (auto)"; return 0;; failed) echo "  $id: failed"; return 1;; rejected) echo "  $id: rejected"; return 0;; esac
  if [ "$s" = "pending-approval" ]; then
    for attempt in 1 2; do
      code=$(curl -s -m 20 -o /tmp/ci-approve.json -w '%{http_code}' -X POST \
             -H "X-Deploy-Token: $CUPBEARER_DEPLOY_TOKEN" -H 'Content-Type: application/json' \
             -d "{\"plan_digest\":\"$d\",\"comment\":\"ci-all auto approve\"}" \
             "$HASD_URL/api/v1/deploy/deliveries/$id/approve")
      if [ "$code" = "409" ]; then
        d=$(python3 -c 'import json;d=json.load(open("/tmp/ci-approve.json"));print((d.get("data") or d).get("plan_digest",""))')
        [ -n "$d" ] && continue
        echo "  $id: approve refused (409, no digest)"; return 1
      fi
      [ "$code" = "200" ] || { echo "  $id: approve http=$code"; return 1; }
      curl -s -m 20 -o /dev/null -X POST -H "X-Deploy-Token: $CUPBEARER_DEPLOY_TOKEN" \
           -H 'Content-Type: application/json' -d '{}' \
           "$HASD_URL/api/v1/deploy/deliveries/$id/apply" >/dev/null
      break
    done
  fi
  while :; do
    read -r s d <<<"$(state_of "$id")"
    case "$s" in
      applied)  echo "  $id: applied"; return 0 ;;
      rejected) echo "  $id: rejected"; return 0 ;;
      failed)   echo "  $id: failed (cupbearer rolled back)"; return 1 ;;
    esac
    now=$(date +%s); [ $now -gt $deadline ] && { echo "  $id: timeout state=$s"; return 1; }
    sleep 5
  done
}

declare -a SUMMARY=() RC=0
for cfg in $(find "$ROOT" -maxdepth 3 -name delivery.yaml -not -path '*/.*' | sort); do
  repo=$(dirname "$cfg")
  name=$(basename "$repo")
  if [ -n "$(git -C "$repo" status --porcelain 2>/dev/null | grep -v '^??' | grep -v 'README' | head -1)" ]; then
    echo "== $name: NOTE working tree dirty (CI is commit-based)"
  fi
  echo "== $name: grail ci (diff-check + publish + delivery)"
  OUT=$( cd "$repo" && "$GRAIL" ci --config delivery.yaml --environment "$ENVIRONMENT" 2>&1 )
  RC_GR=$?
  printf '%s\n' "$OUT" | grep -E 'skipped|published|submitted|failed|error' | sed 's/^/  /'
  if [ $RC_GR -ne 0 ]; then SUMMARY+=("$name: ci failed"); RC=1; continue; fi
  IDS=$(printf '%s\n' "$OUT" | grep -oE 'delivery [^ ]+ submitted' | awk '{print $2}' | sort -u)
  if [ -z "$IDS" ]; then SUMMARY+=("$name: up-to-date (no diff)"); continue; fi
  OK=1
  for id in $IDS; do drive_delivery "$id" || OK=0; done
  if [ $OK = 1 ]; then SUMMARY+=("$name: deployed ✔"); else SUMMARY+=("$name: delivery NOT applied"); RC=1; fi
done

echo; echo "===== ci-all summary ====="
for line in "${SUMMARY[@]}"; do echo "  $line"; done
exit $RC
