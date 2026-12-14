#!/usr/bin/env python3
"""第五段终采：交付台账、状态、前置检查、运行记录与关键进程现场。"""
import json
import subprocess
import urllib.request

B = "http://127.0.0.1:2700"
OUT = "/www/phaseF5"


def get(path):
    req = urllib.request.Request(B + path)
    with urllib.request.urlopen(req, timeout=60) as r:
        return json.load(r)


def dump(name, obj):
    with open(OUT + "/" + name, "w") as f:
        json.dump(obj, f, ensure_ascii=False, indent=1)


def sha(path):
    try:
        return subprocess.run(["sha256sum", path], capture_output=True, text=True,
                              timeout=120).stdout.split()[0]
    except Exception as e:  # noqa: BLE001
        return "ERR:" + str(e)


def main():
    names = ["hrpauth", "hrpauth-yggdrasil-api", "haskinproxy", "ha-webui-sdkhandler",
             "mca-server", "cupbearer-webui", "avalon", "cascade", "ha-cupbearer"]

    deliveries = get("/api/v1/deploy/deliveries")["data"]["deliveries"]
    details = {}
    for d in deliveries:
        dd = get("/api/v1/deploy/deliveries/" + d["delivery_id"])["data"]
        plan = dd.get("plan") or {}
        steps = plan.get("steps") or []
        arts, notok = [], []
        for st in steps:
            nm = st.get("name", "")
            if st.get("action") == "verify" and nm.startswith("verify-artifact-") \
                    and "dependency" not in nm:
                arts.append({"step": nm, "detail": st.get("detail")})
            if not st.get("ok", True):
                notok.append({"step": nm, "detail": st.get("detail")})
        details[d["delivery_id"]] = {
            "seq": dd.get("seq"),
            "delivery_id": dd.get("delivery_id"),
            "services": dd.get("services"),
            "state": dd.get("state"),
            "policy_decision": dd.get("policy_decision"),
            "pending_reason_code": dd.get("pending_reason_code"),
            "pending_reason": dd.get("pending_reason"),
            "plan_digest": plan.get("plan_digest"),
            "plan_baseline": plan.get("baseline"),
            "plan_blockers": plan.get("blockers"),
            "steps_not_ok": notok,
            "artifact_steps": arts,
            "approval": dd.get("approval"),
            "discovered_at": dd.get("discovered_at"),
        }
    dump("t4-final-deliveries-detail.json", {"deliveries": list(details.values())})

    status = get("/api/v1/deploy/status")["data"]
    preflight = get("/api/v1/deploy/preflight")["data"]
    runs = get("/api/v1/deploy/runs")["data"]
    discovery = get("/api/v1/deploy/discovery")["data"]
    with open("/www/wwwroot/grail-origin/data/keyring.env.json") as f:
        keys = json.load(f).get("payload") or {}
    if isinstance(keys, str):
        keys = json.loads(keys)
    dump("t4-final-status.json", status)
    dump("t4-final-preflight.json", preflight)
    dump("t4-final-runs.json", runs)
    dump("t4-final-discovery.json", discovery)
    dump("t4-final-keys.json", keys)
    run_list = runs if isinstance(runs, list) else (runs.get("runs") or runs.get("items") or [])

    # 关键进程现场（复用 t4-probe：运行版按 inode 哈希、磁盘哈希、监听端口、健康探测）
    from importlib.machinery import SourceFileLoader
    probe = SourceFileLoader("t4probe", OUT + "/t4-probe.py").load_module()
    procs = {}
    for n in names:
        try:
            procs[n] = {"project": n, "runtime_binary_path": probe.RUNTIMES[n],
                        "runtime_binary_sha256": probe.sha(probe.RUNTIMES[n]),
                        "processes": probe.procs(probe.NAMES[n]),
                        "listeners": probe.listeners(probe.NAMES[n]),
                        "health_probes": probe.http_probe(n)}
        except Exception as e:  # noqa: BLE001
            procs[n] = {"project": n, "error": type(e).__name__ + ":" + str(e)[:200]}
    dump("t4-final-procs.json", procs)

    proj = {}
    for p in status.get("projects", []):
        proj[p.get("project")] = {k: p.get(k) for k in
                                  ("layout", "healthy", "active_version", "declared_version",
                                   "binary_sha256", "latest_snapshot_id", "runtime_binary")}
    summary = {
        "captured_at_utc": subprocess.run("date -u +%FT%TZ", shell=True,
                                          capture_output=True, text=True).stdout.strip(),
        "healthy_projects": "%d/%d" % (sum(1 for v in proj.values() if v["healthy"]), len(proj)),
        "preflight_blockers": len(preflight.get("blockers") or []),
        "preflight_warnings": len(preflight.get("warnings") or []),
        "warning_names": [w.get("name") for w in (preflight.get("warnings") or [])],
        "blocker_names": [w.get("name") for w in (preflight.get("blockers") or [])],
        "keyring_projects": len((keys.get("projects") or {})),
        "runs_top": sorted({str(r.get("id")) for r in run_list}),
        "node_id": (status.get("node") or {}).get("node_id") or status.get("node_id"),
        "delivery_ledger": sorted(details.values(), key=lambda x: x["seq"] or 0),
        "project_accounting": proj,
        "processes": procs,
        "task2_self_update_proof": {
            "published_version": "ci-c822413bec9d-911664265f4d",
            "published_sha256": "81d1e835b9a1f2a799e4753fdb1090462c64cb30c6cb4e221841f744f0bbd723",
            "delivery_id": "ci-265e494906d52c2f6647efaf9a9704a71a2a80b0",
            "delivery_seq": 13,
            "disk_sha256": procs["ha-cupbearer"].get("runtime_binary_sha256"),
            "running_exe_sha256": {str(p["pid"]): p.get("exe_sha256")
                                   for p in procs["ha-cupbearer"].get("processes", [])},
            "running_exe_links": {str(p["pid"]): p.get("exe")
                                  for p in procs["ha-cupbearer"].get("processes", [])},
            "three_way_match": (
                procs["ha-cupbearer"].get("runtime_binary_sha256")
                == "81d1e835b9a1f2a799e4753fdb1090462c64cb30c6cb4e221841f744f0bbd723"
                and "81d1e835b9a1f2a799e4753fdb1090462c64cb30c6cb4e221841f744f0bbd723"
                in [p.get("exe_sha256") for p in procs["ha-cupbearer"].get("processes", [])]),
            "verdict": ("apply 被拒（400 plan blocked），未产生 run、未重启 hasd："
                        "磁盘版 != 新产物，运行版仍是自迁后的内存镜像（磁盘旧版）。"),
        },
        "labels_note": ("文件名 t4-seqN-* 的 N 取自该交付详情 API 的 seq 字段，"
                        "与任务书 seq→服务 映射逐条一致（见各 -detail-before.json 的 api_seq）。"),
    }
    dump("t4-final.json", summary)
    print("healthy=", summary["healthy_projects"], "blockers=", summary["preflight_blockers"],
          "warnings=", summary["preflight_warnings"], summary["warning_names"])
    for row in summary["delivery_ledger"]:
        print(" seq", row["seq"], row["delivery_id"][:16], row["services"], row["state"],
              row["pending_reason_code"])


if __name__ == "__main__":
    main()
