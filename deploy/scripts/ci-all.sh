#!/usr/bin/env bash
# =============================================================================
# HA 全仓一键 CI：`bash ci-all.sh` —— 薄封装，一切委托 `grail ci all`。
# 凭据不再由本脚本探测：grail 自带持久化凭据库（<UserConfigDir>/grail/credentials.json，
# 0600）。首次使用前运行一次 `grail login` 录入即可；被原站拒绝时 CLI 会现场重索取。
# 显式环境变量（GRAIL_PUBLISH_TOKEN / GRAIL_READ_TOKEN / CUPBEARER_DEPLOY_TOKEN /
# GRAIL_ROOT_PUBLIC_KEY）仍可覆盖。
#
# 语义分层——本脚本只调用，不实现任何 CI/部署逻辑：
#   Grail     —— `grail ci all` 自动发现各级子目录（≤3 层）的 delivery.yaml，逐仓执行
#                差异检查 → 构建发布 → 提交交付 → 自动 approve/apply → 等终态；
#   Cupbearer —— hasd 收到交付后镜像更新、推导计划并执行服务升级协议（switch/verify/回滚兜底）。
#
# 用法:  bash ci-all.sh [HA-workspace-root] [grail ci all 的其余参数，如 --validate-only]
# 环境:  GRAIL   grail 二进制路径（默认 PATH 中的 grail，其次 <root>/maintanance/Grail/grail）
# 退出:  非零即有仓库失败，明细见 grail 输出末尾的 ci-all summary
# =============================================================================
set -uo pipefail

ROOT="${1:-/home/lnb/Desktop/HA}"
[ $# -gt 0 ] && shift
GRAIL="${GRAIL:-$(command -v grail || true)}"
[ -n "$GRAIL" ] || GRAIL="$ROOT/maintanance/Grail/grail"
[ -x "$GRAIL" ] || {
  echo "grail binary not found; build it: (cd $ROOT/maintanance/Grail && go build -o grail .)" >&2
  exit 1
}
cd "$ROOT" || exit 1
exec "$GRAIL" ci all "$@"
