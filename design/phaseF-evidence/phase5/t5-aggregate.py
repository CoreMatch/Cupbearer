import json, datetime
D="/www/phaseF5/"
def L(f):
    d=json.load(open(D+f)); return d.get("data", d)
out={}
out["generated_at_utc"]=datetime.datetime.utcnow().isoformat()+"Z"
out["note"]="T5 终采：任务A apply 失败已自动回滚；任务B(seq15)已发布未应用；任务C 只读取证"
pf=L("t5-final--api-v1-deploy-preflight.json")
out["preflight"]={"http":200,"blockers":pf.get("blockers"),"warnings":len(pf.get("warnings") or []),
  "checks_total":len(pf.get("results") or []),"checks_ok":sum(1 for x in (pf.get("results") or []) if x.get("ok")),
  "mode":pf.get("mode"),"scope":pf.get("scope"),"checked_at":pf.get("checked_at")}
st=L("t5-final--api-v1-deploy-status.json")
pr=st.get("projects") or []
out["status"]={"http":200,"projects_total":len(pr),"projects_healthy":sum(1 for x in pr if x.get("healthy")),
  "tinyvisor_reachable":st.get("tinyvisor_reachable"),
  "units":{x["project"]:{k:x.get(k) for k in ("active_version","declared_version","binary_sha256","latest_snapshot_id","healthy","manager","rollback_available","foreign")} for x in pr if x["project"] in ("avalon","cascade","hrpauth-yggdrasil-api","ha-cupbearer")}}
dv=L("t5-final--api-v1-deploy-deliveries.json")
dv=dv if isinstance(dv,list) else (dv.get("deliveries") or [])
out["deliveries"]=[{"seq":x.get("seq"),"delivery_id":x.get("delivery_id"),"services":x.get("services"),
  "state":x.get("state"),"pending_reason_code":x.get("pending_reason_code"),
  "pinned_version":x.get("pinned_version"),"discovered_at":x.get("discovered_at")} for x in dv]
rn=L("t5-final--api-v1-deploy-runs.json")
rn=rn if isinstance(rn,list) else (rn.get("runs") or [])
out["runs_total"]=len(rn)
out["runs_last6"]=[{"id":x.get("id"),"type":x.get("type"),"state":x.get("state"),"started_at":x.get("started_at"),"finished_at":x.get("finished_at")} for x in rn[:6]]
for p in ("avalon","cascade"):
    d=json.load(open(D+"t5-final-probe-%s.json"%p))
    out.setdefault("probe",{})[p]={"runtime_binary_sha256":d.get("runtime_binary_sha256"),
      "processes":[{"pid":x.get("pid"),"comm":x.get("comm"),"exe":x.get("exe"),"exe_sha256":x.get("exe_sha256")} for x in d.get("processes",[])],
      "listeners":[{"local":x.get("local_address"),"pid":x.get("pid"),"proc":x.get("proc")} for x in d.get("listeners",[])],
      "health":[[h.get("url"),h.get("status"),(h.get("body_head") or "")[:90]] for h in d.get("health_probes",[])]}
jp=json.load(open(D+"t5-seq14.json"))
out["taskA"]={"delivery_id":jp.get("delivery_id"),"seq":jp.get("seq"),"approve_http":jp.get("approve_http"),
  "apply_http":jp.get("apply_http"),"plan_digest":jp.get("plan_digest_used"),"blockers_in_plan":jp.get("blockers_in_plan"),
  "pinned_version":jp.get("pinned_version"),"pinned_sha256":jp.get("pinned_sha256"),
  "run_id":"20261214-053629","run_state":"failed","run_outcome":"failed(auto-rolled-back to 90751f9)",
  "failing_step":"smoke no-helper-boundary: expect 503, got 200","snapshot_id":"snap-20261214T053629-23f2d21526"}
d15=json.load(open(D+"t5-seq15-detail-before.json"))
out["taskB"]={"delivery_id":d15["delivery_id"],"seq":d15["seq"],"state":d15["state"],
  "plan_digest":d15["plan"]["plan_digest"],"blockers":d15["plan"].get("blockers"),
  "pinned_version":"ci-f064f8feea58-7c10064851c6","switch":"74ac38d-cutover -> ci-f064f8feea58-7c10064851c6",
  "action":"NOT approved/applied (gated on task A success)"}
json.dump(out,open(D+"t5-final.json","w"),ensure_ascii=False,indent=1)
print("WROTE t5-final.json")
print(json.dumps({k:(v if not isinstance(v,(list,dict)) else "...") for k,v in out.items()},ensure_ascii=False))
print("preflight:",json.dumps(out["preflight"],ensure_ascii=False))
print("status:",json.dumps(out["status"],ensure_ascii=False)[:900])
print("deliveries:",json.dumps(out["deliveries"],ensure_ascii=False)[:900])
