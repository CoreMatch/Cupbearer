import sys, os, json, hashlib

os.chdir("/www/server/panel/plugin/ha_service_guard")
sys.path.insert(0, "/www/server/panel/plugin/ha_service_guard")
sys.path.append("/www/server/panel/class_v2")
sys.path.append("/www/server/panel/class")
sys.path.append("/www/server/panel")

from core.config import load_plugin_config  # noqa
from core.panel_projects import PanelProjectProvider  # noqa
from core.discovery import discover  # noqa

cfg = load_plugin_config("/www/server/panel/plugin/ha_service_guard/config.json")
prov = PanelProjectProvider(cfg.project_allowlist)
p = prov.get("cupbearer")
print("guard project.exe      :", p.exe)
print("guard project.port     :", getattr(p, "port", None))
print("guard project.pid_file :", p.pid_file)
print("exe isfile / sha256    :", os.path.isfile(p.exe), hashlib.sha256(open(p.exe, "rb").read()).hexdigest())

found = discover(p)
print("discovered pids        :", found.pids, "| root_pid:", found.root_pid)
print("pid_file_state         :", found.pid_file_state, "| reconciled:", found.reconciled)
if found.root_pid:
    info = found.infos.get(found.root_pid)
    real_running = (info.exe or "").replace(" (deleted)", "").strip()
    print("running exe (/proc)    :", info.exe)
    print("cwd                    :", info.cwd if hasattr(info, "cwd") else None)
    print("cmdline                :", getattr(info, "cmdline", None))
    print("EXE_MATCHES_STABLE_PATH:", os.path.realpath(p.exe) == os.path.realpath(real_running))
