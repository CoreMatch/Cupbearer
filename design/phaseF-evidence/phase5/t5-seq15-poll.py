import json, time, urllib.request, urllib.error

T = "<REDACTED:X-Deploy-Token>"
DID = "ci-ec93c5a1ade24a9a4cc86d687e1065666c40ed72"


def g(p):
    r = urllib.request.Request("http://127.0.0.1:2700" + p, headers={"X-Deploy-Token": T})
    return json.load(urllib.request.urlopen(r))


deadline = time.time() + 900
while time.time() < deadline:
    try:
        d = g("/api/v1/deploy/deliveries/" + DID)["data"]
    except urllib.error.HTTPError:
        time.sleep(15)
        continue
    open("/www/phaseF5/t5-seq15-detail-before.json", "w").write(json.dumps(d, ensure_ascii=False, indent=1))
    plan = d.get("plan") or {}
    print("seq", d["seq"], "state", d["state"], "services", d.get("services"))
    print("plan_digest", plan.get("plan_digest"))
    print("blockers", json.dumps(plan.get("blockers"), ensure_ascii=False)[:500])
    for s in plan.get("steps", []):
        if s.get("ok") is False or s["name"].startswith("verify"):
            print("  step", s["name"], "ok=", s.get("ok"), "|", (s.get("detail") or "")[:220])
    break
else:
    print("NOT_DISCOVERED")
