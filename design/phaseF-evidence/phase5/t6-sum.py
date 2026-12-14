import json, sys, subprocess, os

def api(method, path, body=None):
    args = ["bash", "/www/phaseF5/t6-api.sh", method, path]
    if body:
        args.append(body)
    out = subprocess.run(args, capture_output=True, text=True).stdout
    head, _, code = out.rpartition("HTTP=")
    try:
        return json.loads(head), code.strip()
    except Exception:
        return {"raw": head}, code.strip()

src = sys.argv[1] if len(sys.argv) > 1 else "/www/phaseF5/t6-status-before.txt"
if src.startswith("api:"):
    d, code = api("GET", src[4:])
    print("HTTP", code)
    data = d.get("data", d)
else:
    d = json.loads(open(src).read().rsplit("HTTP=", 1)[0])
    data = d.get("data", d)

ps = data.get("projects") or []
print("projects=%d healthy=%d" % (len(ps), sum(1 for p in ps if p.get("healthy"))))
for p in ps:
    print("%-28s active=%-40s sha=%-13s healthy=%-5s snap=%s" % (
        p.get("project"), str(p.get("active_version")),
        (p.get("binary_sha256") or "")[:12], p.get("healthy"),
        p.get("latest_snapshot_id")))
print("tinyvisor_reachable=", data.get("tinyvisor_reachable"))
