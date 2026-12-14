#!/bin/bash
# t7-api.sh <METHOD> <api-path> [json-body] — 编排器 API 调用助手（远端执行）
# 令牌现场从 /www/wwwroot/hasd/data/credentials.yaml 读取，不落盘明文。
TOK=$(python3 -c "import json;print(json.load(open('/www/wwwroot/hasd/data/credentials.yaml'))['deploy_token'])")
M=${1:-GET}
P=$2
B=${3:-}
U="http://127.0.0.1:2700/api/v1$P"
if [ -n "$B" ]; then
  curl -s -w '\nHTTP=%{http_code}\n' -X "$M" -H "X-Deploy-Token: $TOK" -H 'Content-Type: application/json' -d "$B" "$U"
else
  curl -s -w '\nHTTP=%{http_code}\n' -X "$M" -H "X-Deploy-Token: $TOK" "$U"
fi
