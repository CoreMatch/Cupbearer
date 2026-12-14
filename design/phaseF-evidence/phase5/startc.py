import sys, os, json, subprocess

os.chdir("/www/server/panel/class_v2")
sys.path.insert(0, "/www/server/panel/class_v2")
sys.path.append("/www/server/panel/class")
sys.path.append("/www/server/panel")

import public  # noqa
from projectModelV2 import goModel  # noqa

m = goModel.main()
pinfo = m.get_project_find("cupbearer")
print("CFG exe=", pinfo["project_config"].get("project_exe"), "| cmd=", pinfo["project_config"].get("project_cmd"),
      "| path=", pinfo["project_config"].get("project_path"), "| run_user=", pinfo["project_config"].get("run_user"))
obj = public.to_dict_obj({"project_name": "cupbearer"})
try:
    res = m.start_project(obj)
    print("START_RESULT:", json.dumps(res, ensure_ascii=False, default=str)[:800])
except Exception as e:
    print("START_EXC:", repr(e))
print("PIDS:", subprocess.run(["pgrep", "-x", "hasd"], capture_output=True, text=True).stdout.strip())
