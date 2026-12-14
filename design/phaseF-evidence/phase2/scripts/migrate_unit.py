import json, os, subprocess, sys, time, hashlib, urllib.request
MANIFEST=sys.argv[1]; NAME=sys.argv[2]
LOG="/tmp/phaseF2/mig-%s.log"%MANIFEST
out=open(LOG,"w")
def say(*a):
    s=" ".join(str(x) for x in a)
    out.write(s+"\n"); print(s)
def dump(tag,obj):
    say("----",tag,"----"); say(json.dumps(obj,ensure_ascii=False,indent=1)[:3000])

TK=json.load(open("/www/wwwroot/hasd/data/credentials.yaml"))["deploy_token"]
def api(path,payload):
    req=urllib.request.Request("http://127.0.0.1:2700/api/v1/deploy"+path,
        data=json.dumps(payload).encode(),
        headers={"X-Deploy-Token":TK,"Content-Type":"application/json"})
    try:
        r=urllib.request.urlopen(req,timeout=240); return json.loads(r.read().decode())
    except urllib.error.HTTPError as e:
        return json.loads(e.read().decode())

def status():
    r=urllib.request.urlopen("http://127.0.0.1:2700/api/v1/deploy/status",timeout=30)
    d=json.loads(r.read().decode())["data"]
    for p in d["projects"]:
        if p.get("project")==MANIFEST: return p
    return None

sys.path.insert(0,"/tmp/phaseF2")
say("=== unit",MANIFEST,"panel="+NAME,time.strftime("%F %T"))
st=status(); dump("status-before",st)

# panel cfg via goModel (read)
os.chdir("/www/server/panel")
sys.path[1:1]=["/www/server/panel/class","/www/server/panel","/www/server/panel/class_v2"]
import public
from projectModelV2.goModel import main as gom
g=gom()
pf=g.get_project_find(NAME)
if not pf: say("FATAL: panel project not found"); sys.exit(2)
cfg=pf["project_config"]
exe=cfg["project_exe"]; cmd=cfg["project_cmd"]; root=cfg["project_path"]
pidfile="/var/tmp/gopids/%s.pid"%NAME
def pid():
    try: return int(open(pidfile).read().strip())
    except Exception: return None
def readlink(p):
    try: return os.readlink("/proc/%d/exe"%p)
    except Exception: return None
say("panel cfg:",exe,"|",cmd,"| path",root,"| pid",pid())

# Phase A: dry
dry=api("/migrate",{"project":MANIFEST,"dry_run":True}); dump("dry-run",dry)
if not dry.get("success"): say("STOP: dry-run blocked"); sys.exit(3)
# Phase A: real (expect restart fail OR direct verified)
ma=api("/migrate",{"project":MANIFEST}); dump("migrate-A",ma)
state=(ma.get("data") or {}).get("state")
if state=="verified":
    say("NOTE: A already verified (unexpected but good)"); b_done=True
else:
    b_done=False
if not b_done:
    new_exe=exe.replace("/current/","/") if "/current/" in exe else exe
    if new_exe==exe and "./current/" in cmd:
        new_exe=os.path.join(root,os.path.basename(cmd.split()[0].replace("./current/","")))
    new_cmd=cmd.replace("./current/","./")
    if root+"/current/" in new_cmd: new_cmd=new_cmd.replace(root+"/current/",root+"/")
    if not os.path.exists(new_exe):
        say("STOP: flat exe missing (flatten did not run?)",new_exe); sys.exit(4)
    get=public.dict_obj()
    get.project_name=NAME; get.project_exe=new_exe; get.project_cmd=new_cmd
    get.project_ps=pf.get("ps") or ""
    get.port=int(cfg.get("port") or 0); get.run_user=cfg.get("run_user") or "root"
    get.is_power_on=cfg.get("is_power_on",1)
    get.project_log=cfg.get("project_log") or 1; get.web_log=cfg.get("web_log") if cfg.get("web_log") is not None else 1
    get.env_file=cfg.get("env_file","")
    ret=g.modify_project(get); dump("modify_project",ret)
    if ret.get("status")!=0: say("STOP: modify_project failed"); sys.exit(5)
    time.sleep(1)
    say("after-B pid:",pid(),"exe:",readlink(pid() or 0))
# Phase C: real again
mc=api("/migrate",{"project":MANIFEST}); dump("migrate-C",mc)
stc=(mc.get("data") or {})
ok = stc.get("state")=="verified"
say("=== RESULT",MANIFEST, "VERIFIED" if ok else "FAILED", "frozen:",stc.get("frozen"))
# final checks
p=pid(); say("final pid",p,"exe",readlink(p))
sha=""
if p and readlink(p):
    sha=hashlib.sha256(open(readlink(p),"rb").read()).hexdigest()
say("final exe sha256",sha,"source sha",stc.get("source_sha256"))
say("status-after:", json.dumps(status(),ensure_ascii=False)[:800])
out.close()
sys.exit(0 if ok else 6)
