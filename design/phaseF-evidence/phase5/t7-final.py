#!/usr/bin/env python3
"""T7 终态取证（节点上执行）：四件套 + 交付台账统计
用法: t7-final.py <delivery_id> <expect_version> <expect_sha256>
写 /www/phaseF5/t7-final.json 并打印摘要。令牌经 t7-api.sh 现场读取。"""
import json
import subprocess
import sys
import time

did, ver, sha = sys.argv[1], sys.argv[2], sys.argv[3]


def api(path, method="GET", body=None):
    cmd = ["bash", "/www/phaseF5/t7-api.sh", method, path]
    if body is not None:
        cmd.append(json.dumps(body))
    out = subprocess.run(cmd, capture_output=True, text=True).stdout
    head, _, code = out.rpartition("HTTP=")
    try:
        return code.strip(), json.loads(head)
    except Exception:
        return code.strip(), {"raw": head[:4000]}


def sh(cmd):
    r = subprocess.run(cmd, shell=True, capture_output=True, text=True)
    return (r.stdout + r.stderr).strip()


final = {"captured_at_utc": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
         "delivery_id": did, "expect_version": ver, "expect_sha256": sha}
for key, path in (("deploy_status", "/deploy/status"),
                  ("deploy_preflight", "/deploy/preflight"),
                  ("deploy_deliveries", "/deploy/deliveries"),
                  ("deploy_runs", "/deploy/runs"),
                  ("deploy_snapshots", "/deploy/snapshots")):
    code, body = api(path)
    final[key] = {"http": code, "data": body.get("data", body)}

code, det = api(f"/deploy/deliveries/{did}")
final["delivery_detail"] = {"http": code, "data": det.get("data", det)}

procs = sh("pgrep -x cascade").split()
final["cascade_pids"] = procs
pid = procs[0] if procs else ""
final["cascade_proc"] = {
    "pid": pid,
    "started": sh("ps -o lstart=,cmd= -p %s" % pid) if pid else "",
    "exe_link": sh("readlink /proc/%s/exe" % pid) if pid else "",
    "exe_sha": sh("sha256sum /proc/%s/exe | cut -c1-64" % pid) if pid else "",
    "disk_sha": sh("sha256sum /www/wwwroot/casc/cascade | cut -c1-64"),
    "cwd": sh("readlink /proc/%s/cwd" % pid) if pid else "",
}
final["cascade_proc"]["exe_matches_pinned"] = final["cascade_proc"]["exe_sha"] == sha
final["cascade_proc"]["disk_matches_pinned"] = final["cascade_proc"]["disk_sha"] == sha
final["listen_ports"] = sh("ss -ltnp 2>/dev/null | grep -E ':(5123|8080)' | awk '{print $4, $6}'")
final["health"] = {
    "cascade_healthz": sh("curl -s -o /dev/null -w %{http_code} --max-time 8 http://127.0.0.1:8080/healthz"),
    "cascade_healthz_body": sh("curl -s --max-time 8 http://127.0.0.1:8080/healthz")[:400],
    "hasd_2700": sh("curl -s -o /dev/null -w %{http_code} --max-time 6 http://127.0.0.1:2700/healthz"),
}
final["cascade_log_tail"] = sh("tail -n 40 /www/wwwlogs/go/cascade.log")
final["cascade_log_db_lines"] = sh(
    "grep -nE 'connected to sqlite|migrations completed|CGO_ENABLED|stub|listen|started' "
    "/www/wwwlogs/go/cascade.log | tail -n 15")

ps = final["deploy_status"]["data"].get("projects") or []
casc = next((p for p in ps if p.get("project") == "cascade"), {})
final["cascade_accounting"] = {k: casc.get(k) for k in
                               ("project", "active_version", "declared_version", "binary_sha256",
                                "latest_snapshot_id", "healthy", "manager", "rollback_available")}
dls = final["deploy_deliveries"]["data"].get("deliveries") or []
stats = {}
for d in dls:
    stats[d.get("state")] = stats.get(d.get("state"), 0) + 1
final["ledger"] = {"count": len(dls), "by_state": stats,
                   "top": [{"seq": d.get("seq"), "delivery_id": d.get("delivery_id"),
                            "state": d.get("state"), "services": d.get("service_ids") or d.get("service_id")}
                           for d in sorted(dls, key=lambda x: x.get("seq", 0), reverse=True)[:6]]}
pf = final["deploy_preflight"]["data"]
final["preflight_summary"] = {
    "blockers": pf.get("blockers") or [],
    "warnings": [w.get("message") if isinstance(w, dict) else w for w in (pf.get("warnings") or [])],
    "checks_total": len(pf.get("checks") or []),
    "checks_failed": len([c for c in (pf.get("checks") or []) if not c.get("ok")]),
}

open("/www/phaseF5/t7-final.json", "w").write(json.dumps(final, ensure_ascii=False, indent=1))
print("wrote /www/phaseF5/t7-final.json projects=%d healthy=%d" %
      (len(ps), sum(1 for p in ps if p.get("healthy"))))
print("preflight blockers=%d warnings=%d checks=%d/%d ok" % (
    len(final["preflight_summary"]["blockers"]), len(final["preflight_summary"]["warnings"]),
    final["preflight_summary"]["checks_total"] - final["preflight_summary"]["checks_failed"],
    final["preflight_summary"]["checks_total"]))
print("cascade accounting:", json.dumps(final["cascade_accounting"], ensure_ascii=False))
print("pid=%s exe_sha=%s match_pinned=%s disk_match=%s" % (
    pid, final["cascade_proc"]["exe_sha"][:12],
    final["cascade_proc"]["exe_matches_pinned"], final["cascade_proc"]["disk_matches_pinned"]))
print("healthz=%s listen=%s" % (final["health"]["cascade_healthz"],
                                final["listen_ports"].replace("\n", " | ")))
print("ledger count=%d by_state=%s" % (final["ledger"]["count"], json.dumps(final["ledger"]["by_state"])))
print("seq18 state=%s" % (final["delivery_detail"]["data"].get("state")
                          if isinstance(final["delivery_detail"]["data"], dict) else "?"))
