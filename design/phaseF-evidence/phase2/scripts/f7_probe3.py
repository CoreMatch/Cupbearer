import json, os, urllib.request, urllib.error

TK = json.load(open("/www/wwwroot/hasd/data/credentials.yaml"))["deploy_token"]
BASE = "http://127.0.0.1:2700/api/v1/deploy"
ROOT = "/www/wwwroot/hasd/data/deploy/baremetal/releases"


def api(path):
    try:
        r = urllib.request.urlopen(urllib.request.Request(BASE + path,
                                       headers={"X-Deploy-Token": TK}), timeout=120)
        return json.loads(r.read().decode())
    except urllib.error.HTTPError as e:
        return {"http_error": e.code, "body": e.read().decode()[:400]}


for proj in sorted(os.listdir(ROOT)):
    d = os.path.join(ROOT, proj)
    versions = sorted(x[:-5] for x in os.listdir(d) if x.endswith(".json") and x != "active.json")
    act = ""
    try:
        act = json.load(open(os.path.join(d, "active.json"))).get("version", "")
    except Exception as e:
        act = "ERR:" + str(e)
    kinds = set()
    for v in versions:
        p = os.path.join(d, v)
        if os.path.isdir(p):
            kinds.add("dir:" + ",".join(sorted(os.listdir(p))[:4]))
        else:
            kinds.add("file:" + os.path.basename(p))
    print("%-24s active=%-28s versions=%s" % (proj, act, versions))
    print("     payloads:", list(kinds)[:3])

print()
print("=== migrations records (snapshot refs) ===")
for proj in sorted(os.listdir("/www/wwwroot/hasd/data/deploy/baremetal/migrations")):
    p = "/www/wwwroot/hasd/data/deploy/baremetal/migrations/%s/record.json" % proj
    try:
        rec = json.load(open(p))
    except Exception as e:
        print(proj, "ERR", e)
        continue
    keep = {k: v for k, v in rec.items() if "snap" in k.lower() or k in
            ("project", "layout_before", "layout_after", "state", "tx_id", "result", "binary_sha256", "source_sha256")}
    print(proj, json.dumps(keep, ensure_ascii=False)[:600])
