#!/usr/bin/env bash
# F4 前置（补）：规范 URL 取件 + 摘要校验 + 存量态基线（projects/healthy 列表）。
set -u
# 脱敏（第六段方案a）：口令不落盘，运行前 export SSHPASS=<root@www.lan 口令>（值见工作区 AGENTS.md 生产环境节）
SSH="sshpass -e ssh -o StrictHostKeyChecking=no root@www.lan"
RD=$($SSH 'python3 -c "import json;print(json.load(open(\"/www/wwwroot/grail-origin/credentials.json\"))[\"read_tokens\"][0][\"token\"])"')
PRE=/tmp/phaseF1/f4-pre
V=ci-a8ad4a030efd-c12d838b9bbb
{
  echo "captured_at_utc=$(date -u +%FT%TZ)"
  echo "== 规范 URL 取件 /ha-cupbearer/ci/$V/linux-amd64"
  curl -s -m 180 -H "Authorization: Bearer $RD" -o "$PRE/hasd" -w "http=%{http_code} size=%{size_download}\n" \
    "http://www.lan:2780/ha-cupbearer/ci/$V/linux-amd64"
  echo "-- resolve 声明 digest:"
  curl -s -m 15 -H "Authorization: Bearer $RD" "http://www.lan:2780/v1/projects/ha-cupbearer/channels/ci/resolve?version=$V" \
    | python3 -c "import json,sys;d=json.load(sys.stdin);print(d['version'],[ (r['name'],r['platform'],r['digest'],r['size']) for r in d['resources']])" | tee "$PRE/resolve-digest.txt"
  sha256sum "$PRE/hasd" | tee "$PRE/hasd.sha256"
  file "$PRE/hasd"
  echo "== 存量基线：deploy/status projects"
  curl -s -m 15 http://www.lan:2700/api/v1/deploy/status -o "$PRE/status.json"
  python3 - <<PY
import json
d=json.load(open("$PRE/status.json"))["data"]
ps=d["projects"]
print("projects:", len(ps), "healthy_unhealthy:", sum(1 for x in ps if x.get("healthy")))
for x in sorted(ps, key=lambda y: y["project"]):
    print(f"   {x['project']:<22} kind={x.get('kind'):<8} mgr={x.get('manager'):<8} declared={x.get('declared_version')} active={x.get('active_version')} healthy={x.get('healthy')}")
PY
  echo "== 原点存量：blobs 数量/总大小、meta 项目数、journal 行数"
  $SSH 'find /www/wwwroot/grail-origin/data/blobs -type f | wc -l; du -sb /www/wwwroot/grail-origin/data; ls /www/wwwroot/grail-origin/data/meta | wc -l; wc -l < /www/wwwroot/grail-origin/data/journal.jsonl; sha256sum /www/wwwroot/grail-origin/data/states.env.json /www/wwwroot/grail-origin/data/keyring.env.json'
  echo "== 生产在跑服务进程数（nohup PPID=1 口径）"
  $SSH 'ps -eo pid,ppid,comm,args --no-headers | awk "\$2==1" | grep -cE "/www/wwwroot/"'
} 2>&1 | tee "$PRE/snapshot2.log"
