import json, os, urllib.request, urllib.error, sys

TK = json.load(open("/www/wwwroot/hasd/data/credentials.yaml"))["deploy_token"]
BASE = "http://127.0.0.1:2700/api/v1/deploy"


def api(path, payload=None):
    data = json.dumps(payload).encode() if payload is not None else None
    try:
        r = urllib.request.urlopen(urllib.request.Request(BASE + path, data=data,
                                       headers={"X-Deploy-Token": TK, "Content-Type": "application/json"}), timeout=300)
        return json.loads(r.read().decode())
    except urllib.error.HTTPError as e:
        return {"http_error": e.code, "body": e.read().decode()[:800]}


projects = sys.argv[1:] or ["winnerproxy", "haskinproxy", "cupbearer-webui", "avalon", "cascade", "hrpauth"]
for p in projects:
    print("=====", p)
    s = api("/snapshots?project=%s&limit=5" % p)
    d = (s or {}).get("data") or {}
    items = d.get("items") or d.get("snapshots") or []
    print(" snapshots:", len(items))
    for it in items[:5]:
        print("   ", json.dumps(it, ensure_ascii=False)[:400])
    runs = api("/runs?project=%s&limit=6" % p)
    rd = (runs or {}).get("data") or {}
    rr = rd.get("items") or rd.get("runs") or []
    for it in rr[:6]:
        print("   run", json.dumps(it, ensure_ascii=False)[:300])
print("=== storage releases on disk ===")
for root in ("/www/wwwroot/hasd/data/releases", "/www/wwwroot/hasd/data/storage",
             "/www/wwwroot/hasd/data/deploy/storage", "/www/wwwroot/hasd/data"):
    if os.path.isdir(root):
        print(root, sorted(os.listdir(root))[:25])
