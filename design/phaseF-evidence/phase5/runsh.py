import json, sys
d = json.load(open(sys.argv[1]))
dd = d.get("data", d)
rs = dd if isinstance(dd, list) else (dd.get("runs") or dd.get("items") or [])
print("count:", len(rs))
if rs:
    print("keys:", list(rs[0].keys()))
for r in rs[:8]:
    print(" ", r.get("id"), "|state=", r.get("state"), "|proj=", r.get("project"),
          "|deliv=", str(r.get("delivery_id"))[:44], "|fin=", r.get("finished_at") or r.get("ended_at"))
