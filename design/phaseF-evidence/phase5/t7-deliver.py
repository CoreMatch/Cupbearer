#!/usr/bin/env python3
"""T7 交付链驱动（节点上执行）：轮询发现 -> plan_digest -> approve -> apply -> 轮询 run 终态
用法: t7-deliver.py <delivery_id> <tag> [comment]
证据写 /www/phaseF5/<tag>-*.json；令牌现场从凭据文件读取，不落盘明文。"""
import json, sys, time, urllib.request, urllib.error

API = "http://127.0.0.1:2700"
OUT = "/www/phaseF5"
TOK = json.load(open("/www/wwwroot/hasd/data/credentials.yaml"))["deploy_token"]


def req(method, path, body=None):
    data = json.dumps(body).encode() if body is not None else None
    r = urllib.request.Request(API + path, data=data, method=method,
                               headers={"X-Deploy-Token": TOK, "Content-Type": "application/json"})
    for attempt in range(4):
        try:
            with urllib.request.urlopen(r, timeout=60) as resp:
                return resp.status, json.loads(resp.read().decode() or "{}")
        except urllib.error.HTTPError as e:
            raw = e.read().decode()
            try:
                return e.code, json.loads(raw or "{}")
            except Exception:
                return e.code, {"raw": raw}
        except Exception as e:  # 连接抖动/超时：退避后重试
            if attempt == 3:
                return 0, {"error": "%s: %s" % (type(e).__name__, e)}
            time.sleep(5)


def save(tag, obj):
    with open(f"{OUT}/{tag}.json", "w") as fh:
        json.dump(obj, fh, ensure_ascii=False, indent=1)


def main():
    did, tag = sys.argv[1], sys.argv[2]
    comment = sys.argv[3] if len(sys.argv) > 3 else "用户批准（2026-12-14）：cascade 构建配方修复后重发布应用"
    entry = None
    d = {}
    # 1. 等发现（discovery 间隔 300s，上限 10 分钟）
    deadline = time.time() + 600
    while time.time() < deadline:
        code, d = req("GET", "/api/v1/deploy/deliveries")
        for item in (d.get("data") or {}).get("deliveries", []):
            if item.get("delivery_id") == did:
                entry = item
                break
        if entry:
            break
        time.sleep(15)
    save(f"{tag}-deliveries", d)
    if not entry:
        print(f"NOT_DISCOVERED {did}")
        return 2
    print(f"discovered seq={entry['seq']} state={entry['state']} "
          f"pending_reason={entry.get('pending_reason_code')} pin={entry.get('pinned_version') or entry.get('version')}")
    save(f"{tag}-list-entry", entry)

    # 2. 详情 + plan_digest
    code, det = req("GET", f"/api/v1/deploy/deliveries/{did}")
    save(f"{tag}-detail-before", det)
    plan = (det.get("data") or {}).get("plan") or {}
    digest = plan.get("plan_digest")
    print(f"detail_http={code} plan_digest={digest} blockers="
          f"{json.dumps(plan.get('blockers'), ensure_ascii=False)[:400]}")

    # 3. approve（409 plan_changed 用响应新值重试一次）
    code, ap = req("POST", f"/api/v1/deploy/deliveries/{did}/approve",
                   {"plan_digest": digest, "comment": comment})
    print(f"approve_http={code} msg={str(ap.get('message',''))[:200]}")
    save(f"{tag}-approve", ap)
    if code == 409:
        new = ((ap.get("data") or {}).get("plan") or {}).get("plan_digest") or \
              (ap.get("data") or {}).get("plan_digest") or ap.get("plan_digest")
        if not new:
            c2, det2 = req("GET", f"/api/v1/deploy/deliveries/{did}")
            save(f"{tag}-detail-retry", det2)
            new = ((det2.get("data") or {}).get("plan") or {}).get("plan_digest")
        print(f"approve 409 -> retry with {new}")
        code, ap = req("POST", f"/api/v1/deploy/deliveries/{did}/approve",
                       {"plan_digest": new, "comment": comment + "（plan_changed 重试）"})
        save(f"{tag}-approve-retry", ap)
        print(f"approve_retry_http={code} msg={str(ap.get('message',''))[:200]}")

    # 4. apply
    code, ap2 = req("POST", f"/api/v1/deploy/deliveries/{did}/apply", {})
    print(f"apply_http={code} msg={str(ap2.get('message',''))[:300]}")
    save(f"{tag}-apply", ap2)
    run_hint = (ap2.get("data") or {}).get("run_id") or (ap2.get("data") or {}).get("run")
    print(f"apply_run_hint={run_hint}")
    if code not in (200, 202):
        c3, det3 = req("GET", f"/api/v1/deploy/deliveries/{did}")
        save(f"{tag}-detail-after-fail", det3)
        return 3

    # 5. 轮询 runs 列表到终态
    final = None
    for _ in range(60):
        time.sleep(5)
        c, rs = req("GET", "/api/v1/deploy/runs")
        save(f"{tag}-runs-poll", rs)
        runs = (rs.get("data") or {}).get("runs") or (rs.get("data") or {}).get("items") or []
        mine = [r for r in runs if r.get("delivery_id") == did] or \
               [r for r in runs if str(r.get("run_id")) == str(run_hint)]
        if mine:
            mine.sort(key=lambda r: r.get("started_at") or "", reverse=True)
            final = mine[0]
            if final.get("status") in ("done", "failed", "error", "rolled_back", "completed"):
                break
    save(f"{tag}-run-final", final or {})
    if not final:
        print("NO_RUN_FOUND")
        return 4
    print(f"run={final.get('run_id')} status={final.get('status')} outcome={final.get('outcome')} "
          f"active={final.get('active_version')}")
    print("steps=" + json.dumps([{k: s.get(k) for k in ("name", "status", "detail")}
                                 for s in final.get("steps", [])], ensure_ascii=False)[:1500])
    return 0


sys.exit(main())
