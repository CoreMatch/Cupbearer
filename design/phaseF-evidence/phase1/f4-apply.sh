#!/usr/bin/env bash
# F4 hasd 自升级（人工路径：编排器从不重启自己，故不经交付面 apply）。
# 顺序：上传新二进制到 releases/<ver>/ → 备份在跑二进制为 /www/wwwroot/ 带时间戳 .old
# → 优雅停止 → 切 current → 同参数同工作目录重启 → 验收。任一步失败即停，不删任何东西。
set -euo pipefail
# 脱敏（第六段方案a）：口令不落盘，运行前 export SSHPASS=<root@www.lan 口令>（值见工作区 AGENTS.md 生产环境节）
SSH="sshpass -e ssh -o StrictHostKeyChecking=no root@www.lan"
SCP="sshpass -e scp -o StrictHostKeyChecking=no"
VER=ci-a8ad4a030efd-c12d838b9bbb
TS=$(date -u +%Y%m%d%H%M%S)
LOCAL=/tmp/phaseF1/f4-pre/hasd
EXPECT=c71f69b8e03e0552b6bb66e8ce08002dcf7f986861395362654794e8ed564bda
LOG=/tmp/phaseF1/f4-apply.log
exec > >(tee -a "$LOG") 2>&1
echo "===== F4 apply start utc=$(date -u +%FT%TZ)"
sha256sum "$LOCAL" | grep -q "^$EXPECT" || { echo "ABORT: 本地产物摘要不符"; exit 1; }

echo "-- 1) 上传到 releases/$VER/"
$SSH "mkdir -p /www/wwwroot/hasd/incoming"
$SCP "$LOCAL" root@www.lan:/www/wwwroot/hasd/incoming/hasd.$VER
$SSH "install -m 755 /www/wwwroot/hasd/incoming/hasd.$VER /dev/null 2>/dev/null || true
mkdir -p /www/wwwroot/hasd/releases/$VER
install -m 755 /www/wwwroot/hasd/incoming/hasd.$VER /www/wwwroot/hasd/releases/$VER/hasd
sha256sum /www/wwwroot/hasd/releases/$VER/hasd"

echo "-- 2) 备份在跑二进制（不删原文件）"
$SSH "cd /www/wwwroot/hasd && OLD=\$(readlink -f current)/hasd && echo \"old binary: \$OLD\" && cp -p \$OLD /www/wwwroot/hasd.\$(basename \$(dirname \$OLD)).old-$TS && ls -l /www/wwwroot/hasd.*.old-$TS && sha256sum /www/wwwroot/hasd.*.old-$TS"

echo "-- 3) 优雅停止旧 hasd"
$SSH 'set -e
N=$(pgrep -x hasd | wc -l); echo "hasd_procs=$N"
[ "$N" = "1" ] || { echo "ABORT: 预期单个 hasd 进程，实际 $N"; exit 2; }
P=$(pgrep -x hasd | head -1); echo "pid=$P"
tr "\0" " " < /proc/$P/cmdline; echo; readlink /proc/$P/cwd
kill -TERM "$P"
for i in $(seq 1 20); do sleep 1; if ! kill -0 "$P" 2>/dev/null; then echo "exited after ${i}s"; break; fi; done
if kill -0 "$P" 2>/dev/null; then echo "STILL_RUNNING"; exit 3; fi
ss -lntp | grep -E "2780|2700" || echo "(ports released)"'

echo "-- 4) 切 current 并以同参数重启"
$SSH "set -e
cd /www/wwwroot/hasd
ln -sfn releases/$VER current
readlink current
setsid nohup ./current/hasd >> /www/wwwlogs/go/cupbearer.log 2>&1 < /dev/null &
sleep 4
P=\$(pgrep -x hasd | head -1); echo \"new pid=\$P\"
ls -l /proc/\$P/exe; readlink /proc/\$P/cwd; tr '\0' ' ' < /proc/\$P/cmdline; echo
ss -lntp | grep -E '2780|2700'"
echo "===== F4 apply done utc=$(date -u +%FT%TZ)"
