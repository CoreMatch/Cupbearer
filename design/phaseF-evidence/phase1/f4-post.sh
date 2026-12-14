#!/usr/bin/env bash
# F4 后置验收：与 /tmp/phaseF1/f4-pre 同口径采集，证明新 hasd 健康、版本可读、原点存量完好。
set -u
# 脱敏（第六段方案a）：口令不落盘，运行前 export SSHPASS=<root@www.lan 口令>（值见工作区 AGENTS.md 生产环境节）
SSH="sshpass -e ssh -o StrictHostKeyChecking=no root@www.lan"
POST=/tmp/phaseF1/f4-post
mkdir -p "$POST"
RD=$($SSH 'python3 -c "import json;print(json.load(open(\"/www/wwwroot/grail-origin/credentials.json\"))[\"read_tokens\"][0][\"token\"])"')
{
  echo "captured_at_utc=$(date -u +%FT%TZ)"
  echo "== 1) 进程与二进制身份"
  $SSH 'pgrep -x hasd | tr "\n" " "; echo; P=$(pgrep -x hasd | head -1);
        ls -l /proc/$P/exe /proc/$P/cwd; tr "\0" " " </proc/$P/cmdline; echo;
        ps -o pid,ppid,user,etime,rss --no-headers -p $P'
  echo "-- go version -m（vcs 修订）"
  $SSH 'go version -m /www/wwwroot/hasd/current/hasd 2>/dev/null | grep -E "^\s+(go|vcs\.|build)" | head -8' || echo "(生产侧无 go，改用本机副本)"
  echo "-- releases/current"
  $SSH 'ls -l /www/wwwroot/hasd/releases; readlink /www/wwwroot/hasd/current;
        sha256sum /www/wwwroot/hasd/current/hasd; ls -l /www/wwwroot/hasd*.old-* 2>/dev/null'
  echo "== 2) 监听端口"
  $SSH 'ss -lntp | grep -E ":(2780|2700|2771|2701)" '
  echo "== 3) 原点面 :2780"
  curl -s -m 10 -o "$POST/healthz-2780.json" -w "healthz2780=%{http_code}\n" http://www.lan:2780/healthz; cat "$POST/healthz-2780.json"; echo
  curl -s -m 10 -o "$POST/keyring.json" -w "keyring=%{http_code}\n" http://www.lan:2780/v1/keyring
  python3 - <<PY
import json
d=json.load(open("$POST/keyring.json")); p=d['payload']
print('projects',len(p['projects']),sorted(p['projects']))
print('seq',p['seq']); print('root',p['root']['public_key'])
PY
  echo "-- GET /v1/deliveries（旧版为 404，期望新版不再是 404）"
  curl -s -m 10 -o "$POST/deliveries-2780.json" -w "deliveries_2780=%{http_code}\n" -H "Authorization: Bearer $RD" http://www.lan:2780/v1/deliveries
  head -c 300 "$POST/deliveries-2780.json"; echo
  echo "== 4) 编排面 :2700"
  curl -s -m 10 -o "$POST/healthz-2700.json" -w "healthz2700=%{http_code}\n" http://www.lan:2700/api/v1/healthz; cat "$POST/healthz-2700.json"; echo
  curl -s -m 20 -o "$POST/status.json" -w "deploy_status=%{http_code}\n" http://www.lan:2700/api/v1/deploy/status
  python3 - <<PY
import json
d=json.load(open("$POST/status.json"))["data"]
ps=d["projects"]
print("projects:",len(ps),"healthy:",sum(1 for x in ps if x.get("healthy")))
for x in sorted(ps,key=lambda y:y["project"]):
    print(f"   {x['project']:<22} kind={x.get('kind'):<8} mgr={x.get('manager'):<8} declared={x.get('declared_version')} active={x.get('active_version')} healthy={x.get('healthy')}")
print("extra keys:",[k for k in d if k!="projects"])
PY
  curl -s -m 15 -o "$POST/manifest.json" -w "manifest=%{http_code}\n" http://www.lan:2700/api/v1/manifest
  echo "== 5) 原点存量数据（与 pre 对比）"
  $SSH 'find /www/wwwroot/grail-origin/data/blobs -type f | wc -l; du -sb /www/wwwroot/grail-origin/data;
        ls /www/wwwroot/grail-origin/data/meta | wc -l; wc -l < /www/wwwroot/grail-origin/data/journal.jsonl;
        sha256sum /www/wwwroot/grail-origin/data/states.env.json /www/wwwroot/grail-origin/data/keyring.env.json;
        sha256sum /www/wwwroot/grail-origin/credentials.json /www/wwwroot/grail-origin/grail.yaml /www/wwwroot/hasd/config.yaml /www/wwwroot/hasd/grail-origin.yaml'
  echo "== 6) 发布面读取回归：各项目 ci latest 仍可签名解析 + 取件摘要一致"
  for p in hrpauth ha-cupbearer cupbearer-webui grail ha-service-guard-plugin; do
    curl -s -m 15 -H "Authorization: Bearer $RD" "http://www.lan:2780/v1/projects/$p/channels/ci/resolve?version=latest" \
      | python3 -c "
import json,sys
d=json.load(sys.stdin)
if 'version' not in d: print('$p ERR',str(d)[:120]); raise SystemExit
print('$p OK',d['version'],';'.join(f\"{r['name']}@{r['platform']}:{r['digest'][7:19]}\" for r in d['resources']))"
  done
  echo "-- 取件 ha-cupbearer latest 头 1MB 校验（不落地整包）"
  V=$(curl -s -m 15 -H "Authorization: Bearer $RD" "http://www.lan:2780/v1/projects/ha-cupbearer/channels/ci/resolve?version=latest" | python3 -c "import json,sys;print(json.load(sys.stdin)['version'])")
  curl -s -m 60 -H "Authorization: Bearer $RD" -r 0-1048575 -o "$POST/part" -w "range_http=%{http_code} size=%{size_download}\n" \
    "http://www.lan:2780/ha-cupbearer/ci/$V/linux-amd64"
  sha256sum "$POST/part" | tee "$POST/part.sha256"
  echo "== 7) 服务侧日志（重启后新增行，含错误扫描）"
  $SSH 'L=/www/wwwlogs/go/cupbearer.log; echo "log_total_lines=$(wc -l < $L) bytes=$(stat -c %s $L)";
        tail -n 40 $L; echo "-- error/panic 计数（全文件）";
        grep -ciE "panic|fatal" $L || echo 0'
  echo "== 8) 其他在跑服务未被波及"
  $SSH 'ps -eo pid,ppid,comm,args --no-headers | awk "\$2==1" | grep -cE "/www/wwwroot/";
        for u in 2771 2701; do printf "port%s=" $u; curl -s -m 5 -o /dev/null -w "%{http_code}\n" http://127.0.0.1:$u/healthz; done'
} 2>&1 | tee "$POST/snapshot.log"
