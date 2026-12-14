import sys, os, json, subprocess

os.chdir("/www/server/panel/class_v2")
sys.path.insert(0, "/www/server/panel/class_v2")
sys.path.append("/www/server/panel/class")
sys.path.append("/www/server/panel")

import public  # noqa
from projectModelV2 import goModel  # noqa

NAME = sys.argv[1] if len(sys.argv) > 1 else "cupbearer"
ACTION = sys.argv[2] if len(sys.argv) > 2 else "restart"
m = goModel.main()
pinfo = m.get_project_find(NAME)
pc = pinfo["project_config"]
print("CFG exe=", pc.get("project_exe"), "| cmd=", pc.get("project_cmd"),
      "| path=", pc.get("project_path"), "| run_user=", pc.get("run_user"))
obj = public.to_dict_obj({"project_name": NAME})
fn = {"restart": m.restart_project, "start": m.start_project, "stop": m.stop_project}[ACTION]
try:
    res = fn(obj)
    print("%s_RESULT: %s" % (ACTION.upper(), json.dumps(res, ensure_ascii=False, default=str)[:800]))
except Exception as e:
    print("EXC:", repr(e))
print("PIDS:", subprocess.run(["pgrep", "-x", "hasd"], capture_output=True, text=True).stdout.strip())
