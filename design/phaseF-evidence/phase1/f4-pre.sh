#!/usr/bin/env bash
# F4 前置验收：原站运行态快照 + 新 hasd 产物下载与校验（dev 侧）。
set -u
# 脱敏（第六段方案a）：口令不落盘，运行前 export SSHPASS=<root@www.lan 口令>（值见工作区 AGENTS.md 生产环境节）
SSH="sshpass -e ssh -o StrictHostKeyChecking=no root@www.lan"
RD=$($SSH 'python3 -c "import json;print(json.load(open(\"/www/wwwroot/grail-origin/credentials.json\"))[\"read_tokens\"][0][\"token\"])"')
PRE=/tmp/phaseF1/f4-pre
mkdir -p "$PRE"
{
  echo "captured_at_utc=$(date -u +%FT%TZ)"
  echo "== hasd process"
  $SSH 'P=$(pgrep -f "current/hasd" | head -1); echo pid=$P; tr "\0" " " < /proc/$P/cmdline; echo; readlink /proc/$P/exe; readlink /proc/$P/cwd; ps -o pid,ppid,user,etime,rss -p $P'
  echo "== releases/current"
  $SSH 'cd /www/wwwroot/hasd && ls -la; echo "--- current ->"; readlink -f current; echo "--- sha256"; sha256sum current/hasd; stat -c "%s %y" current/hasd'
  echo "== keyring"
  curl -s -m 15 http://www.lan:2780/v1/keyring -o "$PRE/keyring.json" -w "http=%{http_code}\n"
  python3 -c "import json;d=json.load(open('$PRE/keyring.json'));p=d['payload'];print('projects',len(p['projects']),sorted(p['projects']));print('seq',p['seq']);print('root',p['root_public_key'])"
  echo "== latest per project (read token)"
  : > "$PRE/latest.jsonl"
  for p in hrpauth haygg hasl hasp sdkhandler winnerproxy mca avalon cascade cupbearer-webui ha-cupbearer velocitygate bedwarsrel-mca grail ha-service-guard-plugin; do
    curl -s -m 15 -H "Authorization: Bearer $RD" "http://www.lan:2780/v1/projects/$p/channels/ci/resolve?version=latest" \
      | python3 -c "
import json,sys
d=json.load(sys.stdin)
if 'version' in d:
    print('$p', d['version'], 'seq='+str(d['seq']), 'res='+','.join(f\"{r['name']}@{r['platform']}:{r['digest']}\" for r in d['resources']))
else:
    print('$p', 'NONE', json.dumps(d)[:100])
" | tee -a "$PRE/latest.jsonl"
  done
  echo "== data dir (origin)"
  $SSH 'du -sb /www/wwwroot/grail-origin/data; find /www/wwwroot/grail-origin/data -type f | wc -l; find /www/wwwroot/grail-origin/data -maxdepth 1 -printf "%p %s\n" | sort | head -20; echo "-- meta"; ls -la /www/wwwroot/grail-origin/data/meta | head -20; echo "-- blobs count"; ls /www/wwwroot/grail-origin/data/blobs 2>/dev/null | wc -l'
  echo "== deploy side (:2700)"
  curl -s -m 15 -o "$PRE/healthz-2700.json" -w "healthz2700=%{http_code}\n" http://www.lan:2700/api/v1/healthz
  curl -s -m 15 -o "$PRE/status-2700.json" -w "deploy_status=%{http_code}\n" http://www.lan:2700/api/v1/deploy/status
  curl -s -m 15 -o "$PRE/deliveries-2700.json" -w "deliveries_2780=%{http_code}\n" -H "Authorization: Bearer $RD" http://www.lan:2780/v1/deliveries
  python3 - <<PY
import json
try:
    d=json.load(open("$PRE/status-2700.json"))
    u=(d.get("data") or {}).get("units") or []
    print("units:", len(u))
    for x in u[:20]:
        print("   ", x.get("project") or x.get("service_id"), "layout=", x.get("layout"), "status=", x.get("status"), "version=", x.get("version") or x.get("current_version"))
except Exception as e:
    print("status parse fail", e)
PY
  echo "== listeners"
  $SSH 'ss -lntp | grep -E "2780|2700"'
} 2>&1 | tee "$PRE/snapshot.log"

echo "== 下载新 hasd 产物（交付面 canonical URL，read token）"
V=ci-a8ad4a030efd-c12d838b9bbb
curl -s -m 30 -H "Authorization: Bearer $RD" "http://www.lan:2780/v1/manifest?project=ha-cupbearer&channel=ci&version=$V&platform=linux-amd64" -o "$PRE/manifest.json" -w "manifest_http=%{http_code}\n"
python3 -c "import json;d=json.load(open('$PRE/manifest.json'));print({k:d.get(k) for k in ('project','channel','version','platform','resource','digest','size','signature') if k in d})" 2>&1 | head -5
curl -s -m 120 -H "Authorization: Bearer $RD" "http://www.lan:2780/ha-cupbearer/ci/$V?platform=linux-amd64" -o "$PRE/hasd" -w "fetch_http=%{http_code} size=%{size_download}\n"
sha256sum "$PRE/hasd" | tee "$PRE/hasd.sha256"
echo "期望 digest: sha256:c71f69b8e03e... （见 f1-published-verify.jsonl）"
