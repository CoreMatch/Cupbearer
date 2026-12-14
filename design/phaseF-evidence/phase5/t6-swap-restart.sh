#!/bin/bash
# T6 受控换入（窗口1）：原子替换 /www/wwwroot/hasd/hasd 并经面板官方 restart_project 重启
set -u
VER=ci-520bc517c828-181e8564fea3
SRC=/www/wwwroot/hasd/incoming/hasd.$VER
DST=/www/wwwroot/hasd/hasd
TS=$(date +%Y%m%d-%H%M%S)
{
echo "=== swap ts=$TS ver=$VER ==="
echo "--- before ---"
PID0=$(pgrep -x hasd | head -1)
echo "pid0=$PID0"; ls -l /proc/$PID0/exe 2>&1; sha256sum $DST
echo "--- atomic swap ---"
cp -f "$SRC" "$DST.new.$TS" || exit 1
chmod 755 "$DST.new.$TS"
sha256sum "$DST.new.$TS"
mv -f "$DST.new.$TS" "$DST" || exit 1
sha256sum "$DST"; ls -l "$DST"
echo "--- panel official restart ---"
python3 - <<'PY'
import sys, os, json, subprocess
os.chdir("/www/server/panel/class_v2")
sys.path.insert(0, "/www/server/panel/class_v2")
sys.path.append("/www/server/panel/class")
sys.path.append("/www/server/panel")
import public
from projectModelV2 import goModel
m = goModel.main()
pinfo = m.get_project_find("cupbearer")
pc = pinfo["project_config"]
print("CFG exe=", pc.get("project_exe"), "| cmd=", pc.get("project_cmd"), "| path=", pc.get("project_path"), "| run_user=", pc.get("run_user"))
obj = public.to_dict_obj({"project_name": "cupbearer"})
try:
    res = m.restart_project(obj)
    print("RESTART_RESULT:", json.dumps(res, ensure_ascii=False, default=str)[:600])
except Exception as e:
    print("RESTART_EXC:", repr(e))
PY
} 2>&1 | tee /www/phaseF5/t6-swap-window1-$TS.log
