#!/usr/bin/env bash
# =============================================================================
# HA 最简 CI 入口 —— 第 F 段全部手工操作链的沉淀。
# 本脚本只做「调用」，其余一切交给两个系统：
#   Grail     —— grail ci --publish：检查、构建、签名、发布、提交交付记录；
#   Cupbearer —— hasd 交付链：发现 → 推导计划 → (批准) → 应用 → 验证/回滚。
#
# 用法:  ci.sh <grail-project> [repo-root]        # repo-root 默认当前目录（内含 delivery.yaml）
# 环境:  GRAIL_* / CI_COMMIT_REF_NAME             # grail 自己的凭据与版本口径（见 Grail README）
#        HASD_URL          默认 http://127.0.0.1:2700
#        HASD_DEPLOY_TOKEN 优先；否则现场读 HASD_CREDS（默认 /www/wwwroot/hasd/data/credentials.yaml，JSON）
#        AUTO_APPROVE=1    对新交付自动 approve+apply（默认留给人工）
#        CI_WAIT_SECONDS   发现与终态各自的等待上限，默认 600
# 退出码: 0 applied | 10 等待人工批准 | 1 失败/超时 | 3 rejected
# =============================================================================
set -uo pipefail

PROJECT="${1:?usage: ci.sh <grail-project> [repo-root]}"
REPO="${2:-.}"
ENVIRONMENT="${ENVIRONMENT:-production}"
HASD_URL="${HASD_URL:-http://127.0.0.1:2700}"
HASD_CREDS="${HASD_CREDS:-/www/wwwroot/hasd/data/credentials.yaml}"
WAIT="${CI_WAIT_SECONDS:-600}"

# 令牌现场读取、不落盘（第五段起的证据口径）。
TOKEN=$(grep -o '"deploy_token"[[:space:]]*:[[:space:]]*"[^"]*"' "$HASD_CREDS" | sed 's/.*:[[:space:]]*"//; s/"$//')
[ -n "$TOKEN" ] || { echo "no deploy token (set HASD_DEPLOY_TOKEN or fix HASD_CREDS)"; exit 1; }

api()  { curl -sf -m 15 -H "X-Deploy-Token: $TOKEN" "$@"; }
list() { api "$HASD_URL/api/v1/deploy/deliveries"; }

# 0) 基线 seq：用于识别本次发布产生的新交付。
BEFORE=$(list | python3 -c 'import json,sys;ds=json.load(sys.stdin)["data"]["deliveries"];print(max([d["seq"] for d in ds],default=0))')

# 1) Grail：CI 的全部（配方与秘密都在 delivery.yaml / GRAIL_* 里，脚本不碰）。
( cd "$REPO" && grail ci --config delivery.yaml --environment "$ENVIRONMENT" --project "$PROJECT" --publish ) \
  || { echo "grail ci failed"; exit 1; }

# 2) Cupbearer：等发现循环把新交付纳管（轮询间隔由 hasd 配置，默认 30s）。
NEW=""
for _ in $(seq "$WAIT"); do
  NEW=$(list | python3 -c "
import json,sys
ds=json.load(sys.stdin)['data']['deliveries']
c=[d for d in ds if d['seq']>$BEFORE]
print(min(c,key=lambda d:d['seq'])['delivery_id'] if c else '')")
  [ -n "$NEW" ] && break
  sleep 1
done
[ -n "$NEW" ] || { echo "delivery not discovered within ${WAIT}s"; exit 1; }
echo "new delivery: $NEW"

view() {
  api "$HASD_URL/api/v1/deploy/deliveries/$NEW" | python3 -c \
    'import json,sys;d=json.load(sys.stdin)["data"];print(d["state"],(d.get("plan") or {}).get("plan_digest",""))'
}

# 3) 可选自动批准：仍然只是调用 cupbearer 的审批/应用端点；
#    409 plan_changed 按响应里的新 digest 重试一次（第五段实测语义）。
if [ "${AUTO_APPROVE:-0}" = 1 ]; then
  for attempt in 1 2; do
    read -r STATE DIGEST <<<"$(view)"
    [ "$STATE" = "pending-approval" ] || break
    RESP=$(curl -s -m 20 -H "X-Deploy-Token: $TOKEN" -H 'Content-Type: application/json' \
           -d "{\"plan_digest\":\"$DIGEST\",\"comment\":\"ci auto approve\"}" \
           -w '\n%{http_code}' "$HASD_URL/api/v1/deploy/deliveries/$NEW/approve")
    CODE=$(printf '%s' "$RESP" | tail -1)
    if [ "$CODE" = "409" ]; then
      DIGEST=$(printf '%s\n' "$RESP" | head -1 | python3 -c 'import json,sys;print(json.load(sys.stdin)["data"]["plan_digest"])')
      continue
    fi
    [ "$CODE" = "200" ] || { echo "approve failed http=$CODE"; exit 1; }
    curl -sf -m 20 -X POST -H "X-Deploy-Token: $TOKEN" -H 'Content-Type: application/json' \
         -d '{}' "$HASD_URL/api/v1/deploy/deliveries/$NEW/apply" >/dev/null \
      || { echo "apply refused"; exit 1; }
    break
  done
fi

# 4) 等终态（应用单飞与回滚兜底都在 cupbearer 里，脚本只观察）。
DEADLINE=$(( $(date +%s) + WAIT ))
while :; do
  read -r STATE DIGEST <<<"$(view)"
  case "$STATE" in
    applied)  echo "applied ✔  $NEW"; exit 0 ;;
    rejected) echo "rejected   $NEW"; exit 3 ;;
    failed)   echo "failed — cupbearer already rolled back; detail tail:"
              api "$HASD_URL/api/v1/deploy/deliveries/$NEW" | tail -c 800; echo; exit 1 ;;
    pending-approval)
              echo "awaiting human approval; plan_digest=$DIGEST"
              echo "  approve: curl -X POST -H \"X-Deploy-Token: \$TOKEN\" -H 'Content-Type: application/json' \\"
              echo "           -d '{\"plan_digest\":\"$DIGEST\",\"comment\":\"…\"}' $HASD_URL/api/v1/deploy/deliveries/$NEW/approve"
              echo "  apply:   curl -X POST -H \"X-Deploy-Token: \$TOKEN\" -d '{}' $HASD_URL/api/v1/deploy/deliveries/$NEW/apply"
              exit 10 ;;
  esac
  [ "$(date +%s)" -gt "$DEADLINE" ] && { echo "timeout, state=$STATE"; exit 1; }
  sleep 3
done
