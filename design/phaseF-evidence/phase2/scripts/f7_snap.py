import hashlib, json, os, subprocess, sys, tarfile, urllib.request

TK = json.load(open("/www/wwwroot/hasd/data/credentials.yaml"))["deploy_token"]
BASE = "http://127.0.0.1:2700/api/v1/deploy"
LOG = open("/tmp/phaseF2/f7-snapshot-verify.log", "w")


def say(*a):
    s = " ".join(str(x) for x in a)
    LOG.write(s + "\n")
    LOG.flush()
    print(s)


def sha256(p):
    h = hashlib.sha256()
    with open(p, "rb") as fh:
        for c in iter(lambda: fh.read(1 << 20), b""):
            h.update(c)
    return h.hexdigest()


def api(path):
    req = urllib.request.Request(BASE + path, headers={"X-Deploy-Token": TK})
    return json.loads(urllib.request.urlopen(req, timeout=120).read().decode())


say("=== F7 artifact integrity", )
say("hasd snapshot catalogue:", json.dumps(api("/snapshots?limit=20").get("data"), ensure_ascii=False)[:400])

say("--- storage release archives (rollback payloads) ---")
root = "/www/wwwroot/hasd/data/deploy/baremetal/releases"
checked = 0
for proj in ("cupbearer-webui", "haskinproxy"):
    d = os.path.join(root, proj)
    for name in sorted(os.listdir(d)):
        if not name.endswith(".json") or name == "active.json":
            continue
        meta = json.load(open(os.path.join(d, name)))
        v = name[:-5]
        bdir = os.path.join(d, v)
        bins = os.listdir(bdir) if os.path.isdir(bdir) else []
        bpath = os.path.join(bdir, bins[0]) if bins else None
        actual = sha256(bpath) if bpath else ""
        want = meta.get("sha256") or meta.get("binary_sha256") or meta.get("source_sha256") or ""
        say("%s %s: file=%s meta_sha=%s actual=%s match=%s" % (
            proj, v, bins, want[:16], actual[:16], (want.lower() == actual.lower()) if want else "no-meta-sha"))
        checked += 1
say("archives checked:", checked)

say("--- hasd self-rollback bundle ---")
rb = "/www/wwwroot/hasd/data/rollbacks/2026.12.08-origin.1"
for dirpath, dirnames, filenames in os.walk(rb):
    for f in filenames:
        p = os.path.join(dirpath, f)
        say("  ", p, os.path.getsize(p), sha256(p)[:32])
        if tarfile.is_tarfile(p):
            with tarfile.open(p) as t:
                names = t.getnames()
            say("    tar-ok entries:", len(names), names[:5])
say("=== DONE")
LOG.close()
