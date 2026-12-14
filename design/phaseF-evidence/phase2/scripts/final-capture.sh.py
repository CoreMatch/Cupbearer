import json, os, time, hashlib, urllib.request

TK = json.load(open("/www/wwwroot/hasd/data/credentials.yaml"))["deploy_token"]
BASE = "http://127.0.0.1:2700/api/v1/deploy"


def api(path, payload=None):
    data = json.dumps(payload).encode() if payload is not None else None
    req = urllib.request.Request(BASE + path, data=data,
                                 headers={"X-Deploy-Token": TK, "Content-Type": "application/json"})
    try:
        return json.loads(urllib.request.urlopen(req, timeout=300).read().decode())
    except Exception as e:
        return {"err": str(e)}


print("=== F5–F8 收尾状态采集", time.strftime("%F %T"))
d = api("/status")["data"]
print("%-24s %-9s %-24s %-7s %-7s %-28s %-8s %s" % (
    "project", "layout", "declared/active", "frozen", "healthy", "active_version", "rollbck", "binary_path"))
for p in sorted(d["projects"], key=lambda x: x.get("project", "")):
    print("%-24s %-9s %-24s %-7s %-7s %-28s %-8s %s" % (
        p.get("project"), p.get("layout"), p.get("declared_version") or "-",
        p.get("frozen"), p.get("healthy"), p.get("active_version") or "-",
        p.get("rollback_available"), p.get("binary_path")))

print()
print("=== 运行态核对（pid / exe / sha256 / 监听）")
for n in sorted(os.listdir("/var/tmp/gopids")):
    try:
        pid = int(open("/var/tmp/gopids/" + n).read().strip())
    except Exception:
        print("%-24s bad-pidfile" % n)
        continue
    try:
        exe = os.readlink("/proc/%d/exe" % pid)
    except OSError:
        print("%-24s %8s DEAD" % (n, pid))
        continue
    sha = ""
    f = exe.replace(" (deleted)", "")
    if os.path.exists(f):
        h = hashlib.sha256()
        with open(f, "rb") as fh:
            for c in iter(lambda: fh.read(1 << 20), b""):
                h.update(c)
        sha = h.hexdigest()[:16]
    print("%-24s %8s %-46s sha=%s%s" % (n, pid, exe, sha, " (DELETED-INODE)" if exe.endswith("(deleted)") else ""))

print()
print("=== 监听端口")
os.system("ss -ltnp | awk '{print $4, $6}' | sort | head -40")
print()
print("=== hasd 进程（红线：不得重启）")
os.system("ps -o pid,etime,cmd -p 322989 2>/dev/null; ls -l /proc/322989/exe")
print()
print("=== 旧部署痕迹归档位")
os.system("ls -la /www/backup/old-traces/ 2>/dev/null | tail -20")
print()
print("=== 守卫版本与 http_enabled")
os.system("grep -m1 -o '\"version\"[^,]*' /www/server/panel/plugin/ha_service_guard/index.json 2>/dev/null;"
          " /www/server/panel/pyenv/bin/python -c \"import json;c=json.load(open('/www/server/panel/plugin/ha_service_guard/config.json'));"
          "print('http_enabled=',c.get('http_enabled'),'allowlist_n=',len(c.get('allowlist') or []),'restart_timeout=',c.get('restart_timeout'))\"")
os.system("/www/server/panel/pyenv/bin/python /www/server/panel/plugin/ha_service_guard/cli.py --config /www/server/panel/plugin/ha_service_guard/config.json ping")
