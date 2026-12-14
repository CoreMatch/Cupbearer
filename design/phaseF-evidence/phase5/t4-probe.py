import json, os, subprocess, sys, glob, hashlib, re

RUNTIMES = {
    "hrpauth": "/www/wwwroot/ha/Armorial",
    "hrpauth-yggdrasil-api": "/www/wwwroot/hay/HAygg",
    "haskinproxy": "/www/wwwroot/hasp/hasp",
    "ha-webui-sdkhandler": "/www/wwwroot/sdkh/sdkhandler",
    "mca-server": "/www/wwwroot/mca/mca",
    "cupbearer-webui": "/www/wwwroot/cupbearer-webui/cupbearer-webui",
    "avalon": "/www/wwwroot/avl/avalon",
    "cascade": "/www/wwwroot/casc/cascade",
    "ha-cupbearer": "/www/wwwroot/hasd/hasd",
}
NAMES = {
    "hrpauth": ["Armorial"],
    "hrpauth-yggdrasil-api": ["HAygg"],
    "haskinproxy": ["hasp"],
    "ha-webui-sdkhandler": ["sdkhandler"],
    "mca-server": ["mca"],
    "cupbearer-webui": ["cupbearer-webui"],
    "avalon": ["avalon"],
    "cascade": ["cascade"],
    "ha-cupbearer": ["hasd"],
}


def sha(path):
    if path.endswith(" (deleted)"):
        path = path[: -len(" (deleted)")]
    try:
        h = hashlib.sha256()
        with open(path, "rb") as f:
            for b in iter(lambda: f.read(1 << 20), b""):
                h.update(b)
        return h.hexdigest()
    except Exception as e:
        return "ERR:" + str(e)


def procs(comms):
    out = []
    for d in glob.glob("/proc/[0-9]*"):
        pid = int(d.rsplit("/", 1)[-1])
        try:
            comm = open(d + "/comm").read().strip()
        except Exception:
            continue
        if comm not in comms:
            continue
        try:
            exe = os.readlink(d + "/exe")
        except Exception:
            exe = "?"
        # running binary: hash the inode the kernel points at (works for (deleted))
        try:
            run_sha = sha(d + "/exe")
        except Exception as e:
            run_sha = "ERR:" + str(e)
        try:
            cwd = os.readlink(d + "/cwd")
        except Exception:
            cwd = "?"
        out.append({"pid": pid, "comm": comm, "exe": exe, "cwd": cwd,
                    "exe_sha256": run_sha, "exe_path_sha256": sha(exe)})
    return sorted(out, key=lambda x: x["pid"])


def listeners(comms):
    res = subprocess.run(["ss", "-lntHp"], capture_output=True, text=True).stdout
    pid2comm = {}
    for p in procs(comms):
        pid2comm[p["pid"]] = p["comm"]
    mine = []
    for line in res.splitlines():
        for pr in re.findall(r"pid=(\d+)", line):
            ipid = int(pr)
            if ipid in pid2comm:
                cols = line.split()
                if len(cols) < 5:
                    continue
                mine.append({"proto": cols[0], "local_address": cols[3],
                             "proc": pid2comm[ipid], "pid": ipid})
    seen = set()
    uniq = []
    for x in sorted(mine, key=lambda y: (y["proc"], y["local_address"])):
        k = (x["proc"], x["pid"], x["local_address"])
        if k in seen:
            continue
        seen.add(k)
        uniq.append(x)
    return uniq


HTTP_PROBES = {
    "hrpauth": [2778],
    "hrpauth-yggdrasil-api": [2770],
    "haskinproxy": [2702],
    "ha-webui-sdkhandler": [2704, 2705],
    "mca-server": [9178],
    "cupbearer-webui": [2771],
    "avalon": [5125, 5124],
    "cascade": [8080, 5123],
    "ha-cupbearer": [2700, 2780],
}


# delivery plan verify-health endpoint (port, path) actually used by the pipeline
CANON_HEALTH = {
    "hrpauth": (2778, "/health"),
    "hrpauth-yggdrasil-api": (2770, "/health"),
    "haskinproxy": (2702, "/health"),
    "ha-webui-sdkhandler": (2704, "/health"),
    "mca-server": (9178, "/api/status"),
    "cupbearer-webui": (2771, "/healthz"),
    "avalon": (5125, "/v1/rooms"),
    "cascade": (8080, "/healthz"),
    "ha-cupbearer": (2700, "/healthz"),
}


def http_probe(proj):
    import urllib.request, urllib.error
    out = []
    ch = CANON_HEALTH.get(proj)
    urls = []
    if ch:
        urls.append(("http://127.0.0.1:%d%s" % ch, "delivery_plan_health"))
    for port in HTTP_PROBES.get(proj, []):
        for path in ("/health", "/healthz"):
            if (port, path) == ch:
                continue
            urls.append(("http://127.0.0.1:%d%s" % (port, path), "aux"))
    for url, kind in urls:
        rec = {"url": url, "kind": kind}
        try:
            req = urllib.request.Request(url, headers={"User-Agent": "t4-probe"})
            with urllib.request.urlopen(req, timeout=8) as r:
                body = r.read(200)
                rec["status"] = r.status
                rec["body_head"] = body.decode("utf-8", "replace")[:120]
        except urllib.error.HTTPError as e:
            rec["status"] = e.code
            rec["body_head"] = (e.read(120) or b"").decode("utf-8", "replace")[:120]
        except Exception as e:
            rec["status"] = None
            rec["error"] = type(e).__name__ + ":" + str(e)[:120]
        out.append(rec)
    return out


def main():
    proj = sys.argv[1]
    comms = NAMES[proj]
    rt = RUNTIMES[proj]
    return {"project": proj, "runtime_binary_path": rt,
            "runtime_binary_sha256": sha(rt),
            "processes": procs(comms), "listeners": listeners(comms),
            "health_probes": http_probe(proj)}


if __name__ == "__main__":
    print(json.dumps(main(), ensure_ascii=False))
