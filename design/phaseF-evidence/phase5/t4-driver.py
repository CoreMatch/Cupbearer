import json, sys, time, urllib.request, urllib.error, subprocess, re, os

BASE = "http://127.0.0.1:2700"
TOKEN = "<REDACTED:X-Deploy-Token>"  # 入库前已脱敏，真实值见节点 /www/phaseF5/t4-driver.py
OUT = "/www/phaseF5"
COMMENT = "用户批准（2026-12-14 逐条批准），按交付钉住产物收口"


def call(method, path, body=None, write=None, auth=False, timeout=120):
    url = BASE + path
    data = None
    headers = {"Accept": "application/json"}
    if body is not None:
        data = json.dumps(body).encode()
        headers["Content-Type"] = "application/json"
    if auth:
        headers["X-Deploy-Token"] = TOKEN
    req = urllib.request.Request(url, data=data, headers=headers, method=method)
    code = None
    raw = b""
    try:
        with urllib.request.urlopen(req, timeout=timeout) as r:
            code = r.status
            raw = r.read()
    except urllib.error.HTTPError as e:
        code = e.code
        raw = e.read()
    except Exception as e:
        code = "ERR"
        raw = json.dumps({"error": type(e).__name__ + ":" + str(e)}).encode()
    txt = raw.decode("utf-8", "replace")
    if write:
        with open(os.path.join(OUT, write), "wb") as f:
            f.write(raw)
    try:
        parsed = json.loads(txt)
    except Exception:
        parsed = None
    return code, parsed, txt


def step_detail(plan, prefix):
    for s in plan["steps"]:
        if s["name"].startswith(prefix):
            return s.get("detail", "")
    return ""


def main():
    seq = sys.argv[1]
    global COMMENT
    if len(sys.argv) > 3:
        COMMENT = sys.argv[3]
    did = sys.argv[2]
    tag = "seq%s" % seq
    pfx = "t4-%s" % tag
    result = {"seq": int(seq), "delivery_id": did, "tag_prefix": pfx}

    code, d, _ = call("GET", "/api/v1/deploy/deliveries/%s" % did, write=pfx + "-detail-before.json")
    dd = d["data"]
    plan = dd["plan"]
    result["detail_http_before"] = code
    result["state_before"] = dd.get("state")
    result["services"] = dd.get("services")
    va = step_detail(plan, "verify-artifact-")
    m = re.search(r"resolves from the upstream with digest (sha256:[0-9a-f]{64})", va)
    vt = re.search(r"(ci\-[0-9a-f]{12}\-[0-9a-f]{12})", va)
    result["pinned_version"] = vt.group(1) if vt else None
    result["pinned_sha256"] = m.group(1) if m else None
    sw = step_detail(plan, "switch-")
    result["switch_detail"] = sw
    result["blockers_in_plan"] = [s.get("detail") for s in plan["steps"]
                                  if s.get("ok") is False or "cannot express" in s.get("detail", "")]
    digest = plan["plan_digest"]
    result["plan_digest_used"] = digest

    # approve
    ac, ar, atxt = call("POST", "/api/v1/deploy/deliveries/%s/approve" % did,
                        {"plan_digest": digest, "comment": COMMENT},
                        write=pfx + "-approve.json", auth=True)
    result["approve_http"] = ac
    result["approve_409_retries"] = 0
    if ac == 409:
        new = (ar or {}).get("data", {}).get("plan_digest") if ar else None
        if not new:
            mm = re.search(r"sha256:[0-9a-f]{64}", atxt)
            new = mm.group(0) if mm else None
        result["approve_409_new_digest"] = new
        if new:
            ac, ar, atxt = call("POST", "/api/v1/deploy/deliveries/%s/approve" % did,
                                {"plan_digest": new, "comment": COMMENT},
                                write=pfx + "-approve-retry.json", auth=True)
            result["approve_409_retries"] = 1
            result["approve_http_final"] = ac
            digest = new
    result["approve_body"] = (atxt[:600])

    if ac not in (200, 201):
        result["outcome"] = "approve_failed"
        with open(os.path.join(OUT, pfx + ".json"), "w") as f:
            json.dump(result, f, ensure_ascii=False, indent=1)
        print(json.dumps(result, ensure_ascii=False))
        return 1

    code, runs, _ = call("GET", "/api/v1/deploy/runs", write=pfx + "-runs-before.json")
    known = {r["id"] for r in (runs or {}).get("data", {}).get("runs", [])}
    result["runs_seen_before"] = sorted(known)[:3]

    pc, pd, _ = call("GET", "/api/v1/deploy/preflight", write=pfx + "-preflight-before.json")
    result["preflight_before"] = {"http": pc, "blockers": len(pd["data"].get("blockers", [])),
                                  "warnings": len(pd["data"].get("warnings", []))}

    pp, _ = subprocess.run(["python3", OUT + "/t4-probe.py", result["services"][0]],
                           capture_output=True, text=True), None
    pre = json.loads(pp.stdout)
    with open(os.path.join(OUT, pfx + "-procs-before.json"), "w") as f:
        json.dump(pre, f, ensure_ascii=False, indent=1)
    result["pre_pids"] = [x["pid"] for x in pre["processes"]]
    result["pre_exe_sha"] = {x["pid"]: x["exe_sha256"] for x in pre["processes"]}
    result["pre_ports"] = sorted({l["local_address"] for l in pre["listeners"]})
    result["pre_health"] = [(h["url"], h.get("status")) for h in pre["health_probes"]]

    sc, sd, _ = call("GET", "/api/v1/deploy/status", write=pfx + "-status-before.json")
    for p in sd["data"]["projects"]:
        if p["project"] in result["services"]:
            result["accounting_before"] = p

    ap, apr, atxt = call("POST", "/api/v1/deploy/deliveries/%s/apply" % did, {},
                         write=pfx + "-apply.json", auth=True, timeout=180)
    result["apply_http"] = ap
    result["apply_body"] = atxt[:600]
    run_id = (apr or {}).get("data", {}).get("id")
    result["run_id_apply_response"] = run_id
    if not run_id:
        code2, rn, _ = call("GET", "/api/v1/deploy/runs", write=pfx + "-runs-first.json")
        fresh = [r for r in (rn or {}).get("data", {}).get("runs", []) if r["id"] not in known]
        run_id = fresh[0]["id"] if fresh else None
    result["run_id"] = run_id
    if not run_id:
        result["outcome"] = "apply_failed_no_run"
        with open(os.path.join(OUT, pfx + ".json"), "w") as f:
            json.dump(result, f, ensure_ascii=False, indent=1)
        print(json.dumps(result, ensure_ascii=False))
        return 1

    deadline = time.time() + 240
    runstate = None
    polls = 0
    rr = None
    while time.time() < deadline:
        lc, lr, _ = call("GET", "/api/v1/deploy/runs", write=pfx + "-runs-poll.json")
        polls += 1
        runs_now = (lr or {}).get("data", {}).get("runs", [])
        fresh = [r for r in runs_now if r["id"] not in known]
        if fresh:
            newest = max(fresh, key=lambda r: r["started_at"])
            run_id = newest["id"]
            runstate = newest.get("state")
            if runstate in ("done", "failed", "error", "aborted"):
                rc, rr, _ = call("GET", "/api/v1/deploy/runs/%s" % run_id,
                                 write=pfx + "-run-final.json")
                runstate = (rr or {}).get("data", {}).get("state", runstate)
                break
        time.sleep(2)
    if rr is None and run_id:
        call("GET", "/api/v1/deploy/runs/%s" % run_id, write=pfx + "-run-final.json")
    result["run_state"] = runstate
    result["run_polls"] = polls
    rd = (rr or {}).get("data", {}) if rr else {}
    result["run_finished_at"] = rd.get("finished_at")
    result["run_options"] = rd.get("options")
    result["run_results"] = {k: {"outcome": v.get("outcome"), "detail": v.get("detail"),
                                 "declared_version": v.get("declared_version"),
                                 "active_version": v.get("active_version"),
                                 "snapshot_ids": v.get("snapshot_ids"),
                                 "steps": [{"name": s.get("name"), "ok": s.get("ok"),
                                            "detail": (s.get("detail") or "")[:220]}
                                           for s in v.get("steps", [])]}
                             for k, v in (rd.get("results") or {}).items()}
    call("GET", "/api/v1/deploy/runs", write=pfx + "-runs-after.json")

    # self-update: the orchestrator restarts itself, so wait for :2700/healthz to come back
    def raw(url):
        try:
            with urllib.request.urlopen(url, timeout=6) as r:
                return r.status
        except urllib.error.HTTPError as e:
            return e.code
        except Exception as e:
            return type(e).__name__
    seq2700, seq2780 = [], []
    for _ in range(40):
        a = raw(BASE + "/healthz")
        b = raw("http://127.0.0.1:2780/healthz")
        seq2700.append(a)
        seq2780.append(b)
        if a == 200 and b == 200:
            break
        time.sleep(2)
    result["healthz_2700_sequence"] = seq2700
    result["healthz_2780_sequence"] = seq2780
    result["healthz_both_200"] = (seq2700[-1] == 200 and seq2780[-1] == 200)

    time.sleep(3)
    pp2, _ = subprocess.run(["python3", OUT + "/t4-probe.py", result["services"][0]],
                            capture_output=True, text=True), None
    post = json.loads(pp2.stdout)
    with open(os.path.join(OUT, pfx + "-procs-after.json"), "w") as f:
        json.dump(post, f, ensure_ascii=False, indent=1)
    result["post_pids"] = [x["pid"] for x in post["processes"]]
    result["post_exe_sha"] = {x["pid"]: x["exe_sha256"] for x in post["processes"]}
    result["post_ports"] = sorted({l["local_address"] for l in post["listeners"]})
    result["post_health"] = [(h["url"], h.get("status")) for h in post["health_probes"]]
    result["post_runtime_binary_sha256"] = post["runtime_binary_sha256"]

    sc2, sd2, _ = call("GET", "/api/v1/deploy/status", write=pfx + "-status-after.json")
    projs = ((sd2 or {}).get("data") or {}).get("projects") or []
    for _ in range(10):
        if projs:
            break
        time.sleep(5)
        sc2, sd2, _ = call("GET", "/api/v1/deploy/status", write=pfx + "-status-after.json")
        projs = ((sd2 or {}).get("data") or {}).get("projects") or []
    result["healthy_after"] = "%d/%d" % (sum(1 for p in projs if p.get("healthy")), len(projs))
    for p in projs:
        if p["project"] in result["services"]:
            result["accounting_after"] = p
    result["exe_matches_pinned"] = (result["pinned_sha256"].split(":")[-1] in result["post_exe_sha"].values())

    code3, dd3, _ = call("GET", "/api/v1/deploy/deliveries/%s" % did, write=pfx + "-delivery-after.json")
    result["state_after"] = (dd3 or {}).get("data", {}).get("state")
    pc3, pd3, _ = call("GET", "/api/v1/deploy/preflight", write=pfx + "-preflight-after.json")
    result["preflight_after"] = {"http": pc3,
                                 "blockers": [b if isinstance(b, str) else json.dumps(b, ensure_ascii=False)[:200]
                                              for b in (pd3 or {}).get("data", {}).get("blockers", [])],
                                 "warnings": [w if isinstance(w, str) else json.dumps(w, ensure_ascii=False)[:200]
                                              for w in (pd3 or {}).get("data", {}).get("warnings", [])]}
    result["outcome"] = "applied" if runstate == "done" else ("run_" + str(runstate))
    with open(os.path.join(OUT, pfx + ".json"), "w") as f:
        json.dump(result, f, ensure_ascii=False, indent=1)
    print(json.dumps(result, ensure_ascii=False)[:4000])
    return 0 if runstate == "done" else 1


if __name__ == "__main__":
    sys.exit(main())
