import os, shutil, subprocess, time, sys

TS = time.strftime("%Y%m%d%H%M%S")
BASE = "/www/backup/old-traces"
KEEP_SUFFIX = ()  # 配置/数据一律不动

PLAN = {
    "hrpauth": [
        "/www/wwwroot/ha/HRPAuth",
        "/www/wwwroot/ha/HRPAuth.bak-20261002-135550",
        "/www/wwwroot/ha/HRPAuth.bak-20261012-092152",
        "/www/wwwroot/ha/HRPAuth.bak-20261112",
        "/www/wwwroot/ha/HRPAuth.old",
        "/www/wwwroot/ha/HRPAuth.pre-finish-fix-20261002-140238",
        "/www/wwwroot/ha/HRPAuth.pre-finish-fix2-20261002-140548",
        "/www/wwwroot/ha/HRPAuth.pre-finish-fix3-20261002-140558",
        "/www/wwwroot/ha/HAygg",
    ],
    "hrpauth-yggdrasil-api": [
        "/www/wwwroot/hay/HAygg.bak-20261012-092152",
        "/www/wwwroot/hay/HAygg.bak-20261112",
        "/www/wwwroot/hay/HAygg.old",
    ],
    "haskinlib": ["/www/wwwroot/sl/hasl.bak-20261112"],
    "haskinproxy": [
        "/www/wwwroot/hasp/hasp.bak-20261012-092152",
        "/www/wwwroot/hasp/hasp.bak-20261112",
    ],
    "ha-webui-sdkhandler": [
        "/www/wwwroot/sdkh/sdkhandler.bak-20261112",
        "/www/wwwroot/sdkh/sdkhandler.old",
    ],
    "mca-server": ["/www/wwwroot/mca/mca.bak-20261112"],
    "grail-origin": ["/www/wwwroot/grail-origin/hacb"],
    "hasd-root": ["/www/wwwroot/hasd.2026.12.13-retention.fb60b9e.old-20261214004556"],
}

LIVE = set()
for entry in os.listdir("/proc"):
    if not entry.isdigit():
        continue
    try:
        exe = os.readlink("/proc/%s/exe" % entry)
    except OSError:
        continue
    LIVE.add(exe.replace(" (deleted)", ""))
print("live exes:", len(LIVE))

moved = []
for unit, paths in PLAN.items():
    for p in paths:
        if not os.path.exists(p):
            print("SKIP missing", p)
            continue
        if os.path.islink(p) or os.path.realpath(p) in LIVE:
            print("SKIP live", p)
            continue
        dst_dir = os.path.join(BASE, "%s.%s" % (unit, TS))
        os.makedirs(dst_dir, exist_ok=True)
        dst = os.path.join(dst_dir, os.path.basename(p))
        shutil.move(p, dst)
        moved.append((p, dst))
        print("MOVED", p, "->", dst)

print("total moved:", len(moved))
