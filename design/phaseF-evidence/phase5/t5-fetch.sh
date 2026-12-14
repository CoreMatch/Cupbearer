#!/usr/bin/env bash
# T5 采集脚本（在节点上执行）：按前缀抓取编排器/原站证据
# 用法: t5-fetch.sh <tag> [endpoint ...]
set -u
TOK='<REDACTED:X-Deploy-Token>'
OUT=/www/phaseF5
mkdir -p "$OUT"
TAG="$1"; shift
for EP in "$@"; do
  FN="$OUT/${TAG}-$(echo "$EP" | tr '/:' '--').json"
  CODE=$(curl -s -o "$FN" -w '%{http_code}' -H "X-Deploy-Token: $TOK" "http://127.0.0.1:2700${EP}")
  echo "$CODE $EP -> $FN"
done
