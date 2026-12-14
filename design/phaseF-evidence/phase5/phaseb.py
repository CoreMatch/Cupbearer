import sys, os, json

os.chdir("/www/server/panel/class_v2")
sys.path.insert(0, "/www/server/panel/class_v2")
sys.path.append("/www/server/panel/class")
sys.path.append("/www/server/panel")
sys.path.append("/www/server/panel/class")
sys.path.append("/www/server/panel")

import public  # noqa
from projectModelV2 import goModel  # noqa

payload = {
    "project_name": "cupbearer",
    "project_exe": "/www/wwwroot/hasd/hasd",
    "project_cmd": "./hasd",
    "project_ps": "hasd",
    "is_power_on": True,
    "run_user": "root",
    "port": 2700,
}
obj = public.to_dict_obj(payload)
m = goModel.main()
before = m.get_project_find("cupbearer")
print("BEFORE:", json.dumps({k: before.get(k) for k in ("id", "name", "path", "ps")}, ensure_ascii=False))
print("BEFORE cfg:", json.dumps(before.get("project_config"), ensure_ascii=False))
res = m.modify_project(obj)
print("MODIFY_RESULT:", json.dumps(res, ensure_ascii=False, default=str))
after = m.get_project_find("cupbearer")
print("AFTER cfg:", json.dumps(after.get("project_config"), ensure_ascii=False))
print("AFTER row:", json.dumps({k: after.get(k) for k in ("id", "name", "path", "ps")}, ensure_ascii=False))
