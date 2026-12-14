import json, os, sys, time, hashlib, urllib.request, urllib.error

MANIFEST = sys.argv[1]
NAME = sys.argv[2] if len(sys.argv) > 2 else MANIFEST
LOG = "/tmp/phaseF2/once-%s.log" % MANIFEST
out = open(LOG, "w")


def say(*a):
    s = " ".join(str(x) for x in a)
    out.write(s + "\n")
    print(s)


TK = json.load(open("/www/wwwroot/hasd/data/credentials.yaml"))["deploy_token"]


def api(path, payload):
    req = urllib.request.Request("http://127.0.0.1:2700/api/v1/deploy" + path,
                                 data=json.dumps(payload).encode(),
                                 headers={"X-Deploy-Token": TK, "Content-Type": "application/json"})
    try:
        r = urllib.request.urlopen(req, timeout=300)
        return json.loads(r.read().decode())
    except urllib.error.HTTPError as e:
        return json.loads(e.read().decode())


def status():
    r = urllib.request.urlopen("http://127.0.0.1:2700/api/v1/deploy/status", timeout=30)
    d = json.loads(r.read().decode())["data"]
    for p in d["projects"]:
        if p.get("project") == MANIFEST:
            return p
    return None


pidfile = "/var/tmp/gopids/%s.pid" % NAME


def pid():
    try:
        return int(open(pidfile).read().strip())
    except Exception:
        return None


def readlink(p):
    try:
        return os.readlink("/proc/%d/exe" % p)
    except Exception:
        return None


say("=== once", MANIFEST, "panel=" + NAME, time.strftime("%F %T"))
say("status-before:", json.dumps(status(), ensure_ascii=False))
p0 = pid()
say("pid0", p0, "exe", readlink(p0))
m = api("/migrate", {"project": MANIFEST})
say("---- migrate ----")
say(json.dumps(m, ensure_ascii=False, indent=1)[:5000])
d = m.get("data") or {}
p1 = pid()
sha = ""
rp = readlink(p1) if p1 else None
if rp and not rp.endswith("(deleted)"):
    try:
        sha = hashlib.sha256(open(rp, "rb").read()).hexdigest()
    except Exception:
        sha = "ERR"
say("=== RESULT", MANIFEST, d.get("state"), "frozen:", d.get("frozen"),
    "layout_after:", d.get("layout_after"), "pid", p0, "->", p1, "exe", rp,
    "sha", sha, "source_sha", d.get("source_sha256"))
say("status-after:", json.dumps(status(), ensure_ascii=False))
out.close()
sys.exit(0 if d.get("state") == "verified" else 6)
