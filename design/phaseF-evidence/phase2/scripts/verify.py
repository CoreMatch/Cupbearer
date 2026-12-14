import json, os, sys, urllib.request, urllib.error

TK = json.load(open("/www/wwwroot/hasd/data/credentials.yaml"))["deploy_token"]


def api(path, payload=None, method=None):
    data = json.dumps(payload).encode() if payload is not None else None
    req = urllib.request.Request("http://127.0.0.1:2700/api/v1/deploy" + path, data=data,
                                 headers={"X-Deploy-Token": TK, "Content-Type": "application/json"},
                                 method=method or ("POST" if data else "GET"))
    try:
        r = urllib.request.urlopen(req, timeout=300)
        return json.loads(r.read().decode())
    except urllib.error.HTTPError as e:
        return json.loads(e.read().decode())


d = api("/status")["data"]
print("%-24s %-9s %-24s %-6s %-6s %-8s %-4s %s" % ("project", "layout", "state", "frozen", "healthy", "rollbck", "pid?", "binary"))
for p in sorted(d["projects"], key=lambda x: x.get("project", "")):
    print("%-24s %-9s %-24s %-6s %-6s %-8s %-4s %s" % (
        p.get("project"), p.get("layout"), p.get("state") or "-",
        p.get("frozen"), p.get("healthy"), p.get("rollback_available"),
        "yes" if p.get("pid") else "no", p.get("binary_path")))
print()
print("=== panel pid -> exe ===")
for n in sorted(os.listdir("/var/tmp/gopids")):
    try:
        pid = int(open("/var/tmp/gopids/" + n).read().strip())
    except Exception:
        print(n, "bad pidfile"); continue
    try:
        exe = os.readlink("/proc/%d/exe" % pid)
    except OSError:
        exe = "DEAD"
    print("%-24s %8s %s" % (n, pid, exe))
