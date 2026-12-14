import json, os, urllib.request, urllib.error

TK = json.load(open("/www/wwwroot/hasd/data/credentials.yaml"))["deploy_token"]
BASE = "http://127.0.0.1:2700/api/v1/deploy"


def api(path):
    try:
        r = urllib.request.urlopen(urllib.request.Request(BASE + path,
                                       headers={"X-Deploy-Token": TK}), timeout=120)
        return json.loads(r.read().decode())
    except urllib.error.HTTPError as e:
        return {"http_error": e.code, "body": e.read().decode()[:600]}


s = api("/snapshots?limit=50")
print(json.dumps(s, ensure_ascii=False, indent=1)[:6000])
print("=== dirs ===")
for root in ("/www/wwwroot/hasd/data/deploy", "/www/wwwroot/hasd/data/rollbacks",
             "/www/wwwroot/hasd/data/artifacts", "/www/wwwroot/hasd/data/staging"):
    if os.path.isdir(root):
        print(root, sorted(os.listdir(root))[:20])
