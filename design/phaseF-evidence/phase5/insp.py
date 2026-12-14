import json, sys

mode = sys.argv[1]
path = sys.argv[2]
arg = sys.argv[3] if len(sys.argv) > 3 else ""
d = json.load(open(path))
data = d.get("data", d)

if mode == "status":
    print("generated_at:", data.get("generated_at"))
    projs = data.get("projects", [])
    hp = sum(1 for x in projs if x.get("healthy"))
    print("healthy: %d / %d" % (hp, len(projs)))
    want = set(arg.split(",")) if arg else None
    for x in projs:
        if want and x.get("project") not in want:
            continue
        keys = ("project", "layout", "healthy", "active_version", "binary_sha256",
                "binary_path", "runtime_dir", "rollback_available", "latest_snapshot_id",
                "declared_version")
        print(json.dumps({k: x.get(k) for k in keys}, ensure_ascii=False))

elif mode == "preflight":
    print("checked_at:", data.get("checked_at"))
    print("BLOCKERS:", len(data.get("blockers", [])))
    for b in data.get("blockers", []):
        print("  ", b.get("project"), b.get("name"), "->", str(b.get("detail"))[:160])
    print("WARNINGS:", len(data.get("warnings", [])))
    for w in data.get("warnings", []):
        print("  ", w.get("project"), w.get("name"), "->", str(w.get("detail"))[:160])

elif mode == "delivery":
    keys = ("delivery_id", "seq", "state", "policy_decision", "applied_at", "approved_at",
            "run_id", "pending_reason")
    print(json.dumps({k: data.get(k) for k in keys}, ensure_ascii=False))
    print("plan_digest:", data.get("plan", {}).get("plan_digest"))
    print("services:", data.get("services"))
    print("approval:", json.dumps(data.get("approval"), ensure_ascii=False)[:300])
    extra = [k for k in data if ("run" in k or "result" in k or "activat" in k) and k not in keys]
    for k in extra:
        print("  %s = %s" % (k, json.dumps(data[k], ensure_ascii=False)[:400]))

elif mode == "deliveries":
    dl = data if isinstance(data, list) else (data.get("deliveries") or data.get("items") or [])
    print("count:", len(dl))
    for x in sorted(dl, key=lambda y: y.get("seq") or 0):
        print("  seq=%-3s %-44s state=%-18s svc=%s" % (x.get("seq"), x.get("delivery_id"),
              x.get("state"), json.dumps(x.get("services"), ensure_ascii=False)))

elif mode == "run":
    print("id", data.get("id"), "type", data.get("type"), "state", data.get("state"),
          "started", data.get("started_at"), "finished", data.get("finished_at"))
    for s in data.get("outcomes", []) or data.get("steps", []):
        print("  ", json.dumps(s, ensure_ascii=False)[:280])

elif mode == "raw":
    print(json.dumps(data, ensure_ascii=False)[: int(arg or 1500)])
