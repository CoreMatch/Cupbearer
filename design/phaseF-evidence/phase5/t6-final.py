import json
import subprocess
import time

def api(method, path):
    out = subprocess.run(["bash", "/www/phaseF5/t6-api.sh", method, path],
                         capture_output=True, text=True).stdout
    head, _, code = out.rpartition("HTTP=")
    try:
        return code.strip(), json.loads(head)
    except Exception:
        return code.strip(), {"raw": head[:4000]}

def sh(cmd):
    r = subprocess.run(cmd, shell=True, capture_output=True, text=True)
    return (r.stdout + r.stderr).strip()

final = {"captured_at_utc": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())}
for key, path in (("deploy_status", "/deploy/status"),
                  ("deploy_preflight", "/deploy/preflight"),
                  ("deploy_deliveries", "/deploy/deliveries"),
                  ("deploy_runs", "/deploy/runs")):
    code, body = api("GET", path)
    final[key] = {"http": code, "data": body.get("data", body)}

kr = "/www/wwwroot/grail-origin/data/keyring.env.json"
final["keyring"] = json.loads(sh("cat %s" % kr) or "{}")

bins = {}
for name, exe in (("hasd", "/www/wwwroot/hasd/hasd"),
                  ("avalon", "/www/wwwroot/avl/avalon"),
                  ("cascade", "/www/wwwroot/casc/cascade")):
    pid = sh("pgrep -x %s | head -1" % name)
    bins[name] = {
        "pid": pid,
        "started": sh("ps -o lstart= -p %s" % pid) if pid else "",
        "exe_link": sh("readlink /proc/%s/exe" % pid) if pid else "",
        "disk_sha": sh("sha256sum %s | cut -c1-64" % exe) if sh("test -f %s; echo $?" % exe) == "0" else "absent",
        "exe_sha": sh("sha256sum /proc/%s/exe | cut -c1-64" % pid) if pid else "",
    }
final["binaries"] = bins
final["listen_ports"] = sh("ss -ltnp 2>/dev/null | grep -E ':(2700|2780|5123|5124|5125|8080)' | awk '{print $4, $5, $6}'")
final["health"] = {
    "hasd_2700": sh("curl -s -o /dev/null -w %{http_code} --max-time 6 http://127.0.0.1:2700/healthz"),
    "grail_2780": sh("curl -s -o /dev/null -w %{http_code} --max-time 6 http://127.0.0.1:2780/healthz"),
    "avalon_rooms": sh("curl -s -o /dev/null -w %{http_code} --max-time 8 http://127.0.0.1:5125/v1/rooms"),
    "avalon_health": sh("curl -s -o /dev/null -w %{http_code} --max-time 8 http://127.0.0.1:5125/v1/health"),
    "cascade_healthz": sh("curl -s -o /dev/null -w %{http_code} --max-time 8 http://127.0.0.1:8080/healthz"),
}
final["helper_proc"] = sh("pgrep -af avalon-helper.jar | head -2")
text = json.dumps(final, ensure_ascii=False, indent=1)
open("/www/phaseF5/t6-final.json", "w").write(text)
ps = final["deploy_status"]["data"].get("projects") or []
print("wrote /www/phaseF5/t6-final.json bytes=%d projects=%d healthy=%d" % (
    len(text.encode()), len(ps), sum(1 for p in ps if p.get("healthy"))))
print("preflight blockers=%d warnings=%d" % (
    len(final["deploy_preflight"]["data"].get("blockers") or []),
    len(final["deploy_preflight"]["data"].get("warnings") or [])))
for p in ps:
    if p.get("project") in ("avalon", "cascade", "ha-cupbearer"):
        print("%-12s %-36s %s healthy=%s snap=%s" % (p.get("project"), p.get("active_version"),
              (p.get("binary_sha256") or "")[:12], p.get("healthy"), p.get("latest_snapshot_id")))
print("deliveries:", [(d.get("seq"), d.get("state")) for d in final["deploy_deliveries"]["data"]["deliveries"][:6]])
