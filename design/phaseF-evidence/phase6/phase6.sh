#!/bin/bash
set -u
OUT=/www/phaseF6
mkdir -p "$OUT"
API=http://127.0.0.1:2700
CREDF=/www/wwwroot/hasd/data/credentials.yaml
TOKEN=$(grep -o '"deploy_token"[[:space:]]*:[[:space:]]*"[^"]*"' "$CREDF" | sed 's/.*"deploy_token"[[:space:]]*:[[:space:]]*"//; s/"$//')
[ -n "$TOKEN" ] && echo "token loaded (len ${#TOKEN})" || echo "TOKEN LOAD FAILED"
H="X-Deploy-Token: $TOKEN"

# ---------- t8: ygg 终验 ----------
{
echo "=== t8 ygg final verification $(date -Is) ==="
echo "--- listener :2770 ---"
ss -ltnp | grep 2770 || echo "NO LISTENER"
echo "--- HAygg process ---"
ps -eo pid,etime,cmd | grep '[H]Aygg' || echo "NO PROC"
echo "--- binary sha256 ---"
sha256sum /www/wwwroot/hay/HAygg
echo "--- http probe :2770 ---"
curl -s -o /dev/null -w 'root http_code=%{http_code}\n' -m 5 http://127.0.0.1:2770/
echo "--- preflight ---"
curl -s -H "$H" $API/api/v1/preflight | python3 -c "import json,sys; r=json.load(sys.stdin); d=r.get('data') or r; print('blockers:',d.get('blockers')); print('warnings:',len(d.get('warnings') or []))"
echo "--- deploy/status projects ---"
curl -s -H "$H" $API/api/v1/deploy/status | python3 -c "
import json,sys
d=json.load(sys.stdin)['data']
ps=d['projects']
print('projects:',len(ps))
for p in ps:
    if 'ygg' in p.get('project',''):
        print(json.dumps(p,ensure_ascii=False))
"
echo "--- seq3 delivery detail ---"
curl -s -H "$H" $API/api/v1/deploy/deliveries/ci-c1716899c28469ec65b6cf4193ea03e49e97b93d > "$OUT/t8-ygg-delivery.json"
python3 - <<PYEOF
import json
d=json.load(open("$OUT/t8-ygg-delivery.json")); d=d.get('data') or d
print('seq',d.get('seq'),'state',d.get('state'))
for e in d.get('executions',[]):
    print(' exec',e.get('id'),e.get('state'))
PYEOF
} > "$OUT/t8-ygg-final.txt" 2>&1

# ---------- t9: 作废五条 pending ----------
RECDIR=/www/wwwroot/hasd/data/deploy/deliveries/records
cp -a "$RECDIR" "$RECDIR.bak-void-$(date +%s)"
{
echo "=== t9 void 5 pending deliveries $(date -Is) ==="
python3 - <<'PYEOF'
import json, os, time
ids = [
 "ci-a6515a75518c256a769897f19dcc65a9b867a7f9",  # seq1
 "ci-b5bdaef65255a164f85fc03d9bb5bdb497a522ee",  # seq9
 "ci-9931e90fbebc28f50a7d5d354a1c08fe21c8bd75",  # seq11
 "ci-3a574570a656a04feeed99d71e0ca83bbb88a21a",  # seq12
 "ci-265e494906d52c2f6647efaf9a9704a71a2a80b0",  # seq13
]
rec_dir = "/www/wwwroot/hasd/data/deploy/deliveries/records"
ts = time.strftime("%Y-%m-%dT%H:%M:%S+08:00")
for did in ids:
    p = os.path.join(rec_dir, did + ".json")
    with open(p) as f:
        rec = json.load(f)
    print(did, "seq", rec.get("seq"), "state_before", rec.get("state"))
    rec["state"] = "rejected"
    pol = rec.setdefault("policy", {})
    pol["decision"] = "reject"
    pol["pending_reason"] = "用户裁示作废（2026-12-14）：历史 pending 交付对应的现实已被后续交付取代，不再执行。"
    pol["pending_reason_code"] = "delivery_voided_by_operator"
    pol["pending_reason_params"] = {"voided_at": ts, "operator": "user"}
    apr = rec.setdefault("approval", {})
    apr["required"] = False
    apr["approved"] = False
    apr["plan_digest"] = ""
    apr["approved_at"] = None
    apr["approved_by"] = ""
    rec["requires_human_approval"] = False
    rec.setdefault("notes", []).append(ts + " 作废：用户指令，五条历史 pending 交付置为 rejected，不再批准与应用。")
    tmp = p + ".tmp"
    with open(tmp, "w") as f:
        json.dump(rec, f, ensure_ascii=False, indent=2)
    os.replace(tmp, p)
    print("  -> written rejected")
PYEOF

echo "--- wait 40s for discovery refresh to settle ---"
sleep 40
echo "--- recheck records after refresh ---"
python3 - <<'PYEOF'
import json, os
ids = [
 "ci-a6515a75518c256a769897f19dcc65a9b867a7f9",
 "ci-b5bdaef65255a164f85fc03d9bb5bdb497a522ee",
 "ci-9931e90fbebc28f50a7d5d354a1c08fe21c8bd75",
 "ci-3a574570a656a04feeed99d71e0ca83bbb88a21a",
 "ci-265e494906d52c2f6647efaf9a9704a71a2a80b0",
]
rec_dir = "/www/wwwroot/hasd/data/deploy/deliveries/records"
for did in ids:
    rec = json.load(open(os.path.join(rec_dir, did + ".json")))
    print(did[:16], "state", rec["state"], "decision", rec.get("policy", {}).get("decision"))
PYEOF
echo "--- live list state distribution ---"
curl -s -H "$H" $API/api/v1/deploy/deliveries | python3 -c "
import json,sys
d=json.load(sys.stdin)['data']['deliveries']
from collections import Counter
c=Counter(x['state'] for x in d)
print('total',len(d),dict(c))
for x in d:
    print(' seq',x['seq'],x['state'],x.get('delivery_id','')[:20])
"
} > "$OUT/t9-void.txt" 2>&1

echo DONE
