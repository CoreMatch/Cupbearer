#!/usr/bin/env bash
# F1 验收：用只读令牌回读每个项目在 ci 渠道的 latest，确认产物已发布并可签名解析。
set -u
# 脱敏（第六段方案a）：口令不落盘，运行前 export SSHPASS=<root@www.lan 口令>（值见工作区 AGENTS.md 生产环境节）
SSH="sshpass -e ssh -o StrictHostKeyChecking=no root@www.lan"
RD=$($SSH 'python3 -c "import json;print(json.load(open(\"/www/wwwroot/grail-origin/credentials.json\"))[\"read_tokens\"][0][\"token\"])"')
out=/tmp/phaseF1/f1-published-verify.jsonl
: > "$out"
for p in hrpauth haygg hasl hasp sdkhandler winnerproxy mca avalon cascade \
         cupbearer-webui ha-cupbearer velocitygate bedwarsrel-mca grail ha-service-guard-plugin; do
  r=$(curl -s -m 15 -H "Authorization: Bearer $RD" "http://www.lan:2780/v1/projects/$p/channels/ci/resolve?version=latest")
  echo "$r" | python3 -c "
import json,sys
raw=sys.stdin.read()
try:
    d=json.loads(raw)
except Exception:
    print('$p PARSE_FAIL '+raw[:120]); raise SystemExit
if 'version' not in d:
    print('$p ERR '+raw[:120]); raise SystemExit
res=';'.join(f\"{x['name']}@{x['platform']}:{x['digest'][7:19]}({x['size']})\" for x in d['resources'])
print(f\"$p OK {d['version']} seq={d['seq']} {res}\")
" | tee -a "$out"
done
