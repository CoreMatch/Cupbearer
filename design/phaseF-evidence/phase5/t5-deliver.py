#!/usr/bin/env python3
"""T5 交付链驱动：轮询发现 -> 取 plan_digest -> approve -> apply -> 轮询 run 终态
在节点上执行。用法: t5-deliver.py <delivery_id> <tag>
证据写到 /www/phaseF5/<tag>-*.json；stdout 打印关键数值。"""
import json, subprocess, sys, time, urllib.request, urllib.error

API = "http://127.0.0.1:2700"
TOK = "<REDACTED:X-Deploy-Token>"
OUT = "/www/phaseF5"


def req(method, path, body=None):
    data = json.dumps(body).encode() if body is not None else None
    r = urllib.request.Request(API + path, data=data, method=method,
                               headers={"X-Deploy-Token": TOK, "Content-Type": "application/json"})
    try:
        with urllib.request.urlopen(r, timeout=30) as resp:
            return resp.status, json.loads(resp.read().decode() or "{}")
    except urllib.error.HTTPError as e:
        raw = e.read().decode()
        try:
            return e.code, json.loads(raw or "{}")
        except Exception:
            return e.code, {"raw": raw}


def save(tag, obj):
    with open(f"{OUT}/{tag}.json", "w") as fh:
        json.dump(obj, fh, ensure_ascii=False, indent=1)


def main():
    did, tag = sys.argv[1], sys.argv[2]
    seq = None
    # 1. 等发现（discovery 间隔 300s）
    deadline = time.time() + 900
    while time.time() < deadline:
        code, d = req("GET", "/api/v1/deploy/deliveries")
        for item in d.get("data", {}).get("deliveries", []):
            if item.get("delivery_id") == did:
                seq = item
                break
        if seq:
            break
        time.sleep(15)
    if not seq:
        print(f"NOT_DISCOVERED {did}")
        save(f"{tag}-deliveries", d)
        return 2
    print(f"discovered seq={seq['seq']} state={seq['state']} pending_reason_code={seq.get('pending_reason_code')}")
    save(f"{tag}-list-entry", seq)

    # 2. 详情 + plan_digest
    code, det = req("GET", f"/api/v1/deploy/deliveries/{did}")
    save(f"{tag}-detail-before", det)
    plan = (det.get("data") or {}).get("plan") or {}
    digest = plan.get("plan_digest")
    blockers = plan.get("blockers")
    print(f"detail_http={code} plan_digest={digest} blockers={json.dumps(blockers, ensure_ascii=False)[:400]}")

    # 3. approve（409 plan_changed 用新值重试一次）
    code, ap = req("POST", f"/api/v1/deploy/deliveries/{did}/approve",
                   {"plan_digest": digest, "comment": "用户批准（2026-12-14）：清单口径修复后重发布应用"})
    print(f"approve_http={code} msg={ap.get('message','')[:200]}")
    save(f"{tag}-approve", ap)
    if code == 409:
        new = ((ap.get("data") or {}).get("plan") or {}).get("plan_digest") or \
              (ap.get("data") or {}).get("plan_digest") or ap.get("plan_digest")
        print(f"approve 409 plan_changed, retry with {new}")
        code2, det2 = req("GET", f"/api/v1/deploy/deliveries/{did}")
        save(f"{tag}-detail-retry", det2)
        new = new or ((det2.get("data") or {}).get("plan") or {}).get("plan_digest")
        code, ap = req("POST", f"/api/v1/deploy/deliveries/{did}/approve",
                       {"plan_digest": new, "comment": "用户批准（2026-12-14）：清单口径修复后重发布应用（plan_changed 重试）"})
        save(f"{tag}-approve-retry", ap)
        print(f"approve_retry_http={code} msg={ap.get('message','')[:200]}")

    # 4. apply
    code, ap2 = req("POST", f"/api/v1/deploy/deliveries/{did}/apply", {})
    print(f"apply_http={code} msg={ap2.get('message','')[:300]}")
    save(f"{tag}-apply", ap2)
    if code not in (200, 202):
        code3, det3 = req("GET", f"/api/v1/deploy/deliveries/{did}")
        save(f"{tag}-detail-after-fail", det3)
        return 3
    run_hint = (ap2.get("data") or {}).get("run_id") or (ap2.get("data") or {}).get("run")
    print(f"apply_run_hint={run_hint}")

    # 5. 轮询 runs 终态（以列表为准）
    final = None
    for _ in range(40):
        time.sleep(5)
        c, rs = req("GET", "/api/v1/deploy/runs")
        runs = rs.get("data", {}).get("runs") or rs.get("data", {}).get("items") or []
        mine = [r for r in runs if (r.get("delivery_id") == did)] or \
               [r for r in runs if str(r.get("run_id")) == str(run_hint)]
        if mine:
            mine.sort(key=lambda r: r.get("started_at") or "", reverse=True)
            final = mine[0]
            if final.get("status") in ("done", "failed", "error", "rolled_back"):
                break
    save(f"{tag}-run-final", final or {})
    if not final:
        print("NO_RUN_FOUND")
        return 4
    print(f"run={final.get('run_id')} status={final.get('status')} steps=" +
          json.dumps([{k: s.get(k) for k in ("name", "status")} for s in final.get("steps", [])], ensure_ascii=False))
    return 0


sys.exit(main())
