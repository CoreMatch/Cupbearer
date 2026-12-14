import json, os, sys, time, hashlib, urllib.request, urllib.error

TK = json.load(open("/www/wwwroot/hasd/data/credentials.yaml"))["deploy_token"]
BASE = "http://127.0.0.1:2700/api/v1/deploy"
PROJ = sys.argv[1]
PANEL = sys.argv[2] if len(sys.argv) > 2 else PROJ
OLDER = sys.argv[3]
LOG = open("/tmp/phaseF2/f7-rollback-%s.log" % PROJ, "w")


def say(*a):
    s = " ".join(str(x) for x in a)
    LOG.write(s + "\n")
    LOG.flush()
    print(s)


def api(path, payload=None):
    data = json.dumps(payload).encode() if payload is not None else None
    req = urllib.request.Request(BASE + path, data=data,
                                 headers={"X-Deploy-Token": TK, "Content-Type": "application/json"})
    try:
        r = urllib.request.urlopen(req, timeout=300)
        return json.loads(r.read().decode())
    except urllib.error.HTTPError as e:
        return json.loads(e.read().decode())


def st():
    d = api("/status")["data"]
    for p in d["projects"]:
        if p.get("project") == PROJ:
            return p
    return {}


def pid():
    try:
        return int(open("/var/tmp/gopids/%s.pid" % PANEL).read().strip())
    except Exception:
        return None


def now():
    p = pid()
    if not p:
        return None, None, None
    try:
        exe = os.readlink("/proc/%d/exe" % p)
    except OSError:
        exe = "DEAD"
    sha = ""
    if exe and os.path.exists(exe):
        sha = hashlib.sha256(open(exe, "rb").read()).hexdigest()
    return p, exe, sha


def wait_run(rid, tries=60):
    for _ in range(tries):
        r = api("/runs/%s" % rid)
        d = (r or {}).get("data") or {}
        if d.get("state") in ("done", "failed", "error"):
            return d
        time.sleep(3)
    return d


def active_version():
    p = "/www/wwwroot/hasd/data/deploy/baremetal/releases/%s/active.json" % PROJ
    try:
        return json.load(open(p))
    except Exception as e:
        return {"err": str(e)}


say("=== F7 rollback drill", PROJ, time.strftime("%F %T"))
b = st()
bp = now()
say("before: status", json.dumps(b, ensure_ascii=False))
say("before: pid/exe/sha", bp)
say("before: active.json", json.dumps(active_version(), ensure_ascii=False))

r = api("/rollback", {"project": PROJ, "to": OLDER, "cascade": False})
say("---- rollback request payload to=", OLDER)
say(json.dumps(r, ensure_ascii=False)[:2500])
rid = ((r or {}).get("data") or {}).get("id") or ((r or {}).get("data") or {}).get("run_id")
det = wait_run(rid) if rid else {}
say("---- run", rid, "state", det.get("state"))
say(json.dumps(det, ensure_ascii=False)[:4000])
mp = now()
say("mid: pid/exe/sha", mp)
say("mid: status", json.dumps(st(), ensure_ascii=False))
say("mid: active.json", json.dumps(active_version(), ensure_ascii=False))

cur = b.get("declared_version")
r2 = api("/rollback", {"project": PROJ, "to": cur, "cascade": False})
say("---- restore rollback to=", cur)
say(json.dumps(r2, ensure_ascii=False)[:2500])
rid2 = ((r2 or {}).get("data") or {}).get("id") or ((r2 or {}).get("data") or {}).get("run_id")
det2 = wait_run(rid2) if rid2 else {}
say("---- run", rid2, "state", det2.get("state"))
say(json.dumps(det2, ensure_ascii=False)[:4000])
ap = now()
after = st()
say("after: pid/exe/sha", ap)
say("after: status", json.dumps(after, ensure_ascii=False))
say("after: active.json", json.dumps(active_version(), ensure_ascii=False))
ok = (after.get("healthy") and ap[2] == bp[2] and ap[1] == bp[1])
say("=== DRILL", PROJ, "OK" if ok else "CHECK-MANUALLY",
    "restored_sha_match:", ap[2] == bp[2], "healthy:", after.get("healthy"),
    "version:", after.get("active_version"))
LOG.close()
sys.exit(0 if ok else 6)
