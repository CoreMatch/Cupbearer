#!/usr/bin/env python3
"""Bootstrap a panel installation and deploy the selected releases."""

import argparse
import grp
import json
import os
from pathlib import Path
import stat
import subprocess
import sys
import time
from urllib.error import HTTPError
from urllib.parse import quote, urlsplit
from urllib.request import HTTPRedirectHandler, Request, build_opener


class NoRedirect(HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


def request(base, route, token="", body=None):
    headers = {"Accept": "application/json"}
    if token:
        headers["X-Deploy-Token"] = token
    if body is not None:
        headers["Content-Type"] = "application/json"
    req = Request(base + route, json.dumps(body).encode() if body is not None else None, headers)
    try:
        with build_opener(NoRedirect).open(req, timeout=120) as response:
            payload = json.load(response)
    except HTTPError as exc:
        try:
            reason = json.load(exc).get("message", exc.reason)
        except (ValueError, AttributeError):
            reason = exc.reason
        raise RuntimeError(f"{route}: HTTP {exc.code} {reason}") from exc
    if not payload.get("success"):
        raise RuntimeError(f"{route}: {payload.get('message', 'request failed')}")
    return payload["data"]


def run_and_wait(base, route, token, payload, timeout):
    run = request(base, route + "/run", token, payload)
    run_id = quote(run["id"], safe="")
    print(f"{route}: {run['id']}", flush=True)
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        run = request(base, route + "/runs/" + run_id)
        if run["state"] == "done":
            return run
        if run["state"] != "running":
            raise RuntimeError(f"{route}: run {run['id']} finished as {run['state']}")
        time.sleep(2)
    raise RuntimeError(f"{route}: timed out waiting for {run_id}")


def panel_config_access(settings, bootstrap):
    root = Path(settings["root"])
    if not root.is_absolute() or root == Path("/") or root != root.resolve():
        raise ValueError("Panel runtime files require a dedicated absolute root")
    group = grp.getgrnam(settings["group"]).gr_gid
    paths = bootstrap["paths"]
    configs = [Path(name) for name in paths["baremetal_outputs"].values()]
    configs.append(Path(paths["secrets_dir"]) / "private_key.pem")
    for path in configs:
        if not path.is_relative_to(root) or ".." in path.parts:
            raise ValueError(f"Runtime file falls outside the installation root: {path}")
    return group, configs


def open_runtime_file(path):
    directory_flags = os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW
    directory = os.open("/", directory_flags)
    try:
        for component in path.parts[1:-1]:
            child = os.open(component, directory_flags, dir_fd=directory)
            os.close(directory)
            directory = child
        return os.open(path.name, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK, dir_fd=directory)
    finally:
        os.close(directory)


def grant_panel_read_access(group, paths):
    for path in paths:
        fd = open_runtime_file(path)
        try:
            info = os.fstat(fd)
            if not stat.S_ISREG(info.st_mode) or info.st_nlink != 1:
                raise ValueError(f"Expected a regular deployment file: {path}")
            os.fchown(fd, -1, group)
            os.fchmod(fd, 0o640)
        finally:
            os.close(fd)


def panel_web(phase, plan):
    options = plan.get("panel_plugin", {})
    directory = Path(options.get("directory", "/www/server/panel/plugin/ha_service_guard"))
    config = options.get("config", str(directory / "config.json"))
    python = options.get("python", "/www/server/panel/pyenv/bin/python")
    payload = {key: plan[key] for key in ("static_sites", "certificates") if key in plan}
    result = subprocess.run(
        [python, str(directory / "cli.py"), "--config", config, "apply-web", "--phase", phase],
        input=json.dumps(payload), text=True, capture_output=True, timeout=300,
    )
    try:
        reply = json.loads(result.stdout)
    except ValueError:
        raise RuntimeError(f"Panel {phase}: no plugin response, verify that the plugin supports apply-web") from None
    if result.returncode != 0 or not reply.get("status"):
        raise RuntimeError(f"Panel {phase}: {reply.get('msg', 'operation failed')}")
    print(f"Panel {phase}: {json.dumps(reply['data'], ensure_ascii=False)}", flush=True)


def rollout(base, token, plan, timeout):
    base = base.rstrip("/")
    url = urlsplit(base)
    if url.scheme not in ("http", "https") or not url.hostname or url.username or url.password:
        raise ValueError("Cupbearer must be an HTTP(S) endpoint")
    if url.scheme == "http" and url.hostname not in ("localhost", "127.0.0.1", "::1"):
        raise ValueError("Use HTTPS when Cupbearer is remote")

    projects = plan["projects"]
    targets = plan["target_versions"]
    if not isinstance(projects, list) or not projects or len(set(projects)) != len(projects):
        raise ValueError("Specify a unique list of projects")
    if not isinstance(targets, dict) or set(projects) != set(targets):
        raise ValueError("Pin a version for each project")
    if any(not isinstance(version, str) or not version or version == "latest" for version in targets.values()):
        raise ValueError("All target versions must be exact")

    public_probes = plan.get("https_probes", [])
    for probe in public_probes:
        url = urlsplit(probe["url"])
        if url.scheme != "https" or not url.hostname or url.username or url.password:
            raise ValueError("Public probes must be HTTPS URLs without credentials")

    local = urlsplit(base).hostname in ("localhost", "127.0.0.1", "::1")
    web = bool(plan.get("static_sites") or plan.get("certificates"))
    if web:
        if not local:
            raise ValueError("Panel sites and certificate imports require a local Cupbearer")
        panel_web("check", plan)

    access = None
    if "panel_runtime_access" in plan:
        if not local:
            raise ValueError("Panel runtime file access requires a local Cupbearer")
        access = panel_config_access(plan["panel_runtime_access"], plan["bootstrap"])
    if "bootstrap" in plan:
        run_and_wait(base, "/api/v1/deploy/bootstrap", token, plan["bootstrap"], timeout)
    if access is not None:
        grant_panel_read_access(*access)
    if plan.get("static_sites"):
        panel_web("sites", plan)
    run = run_and_wait(base, "/api/v1/deploy", token, {
        "projects": projects, "target_versions": targets, "auto_rollback_on_fail": True,
    }, timeout)
    for project in projects:
        result = run.get("results", {}).get(project, {})
        if result.get("outcome") not in ("deployed", "up-to-date") or result.get("active_version") != targets[project]:
            raise RuntimeError(f"{project}: requested release is not active in run {run['id']}")
    if plan.get("certificates"):
        panel_web("certificates", plan)
    for probe in public_probes:
        expected = probe.get("status", 200)
        try:
            with build_opener(NoRedirect).open(probe["url"], timeout=30) as response:
                code = response.status
        except HTTPError as exc:
            code = exc.code
        if code != expected:
            raise RuntimeError(f"{probe['url']}: expected {expected}, received {code}")
        print(f"{probe['url']}: HTTPS {code}")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("plan", type=Path, help="deployment plan in JSON")
    parser.add_argument("--base-url", required=True, help="Cupbearer API URL")
    parser.add_argument("--timeout", type=int, default=900, help="seconds to wait per run")
    args = parser.parse_args()
    try:
        if args.timeout <= 0:
            raise ValueError("timeout must be positive")
        token = os.environ.get("CUPBEARER_DEPLOY_TOKEN")
        if not token:
            raise ValueError("CUPBEARER_DEPLOY_TOKEN is required")
        rollout(args.base_url, token, json.loads(args.plan.read_text()), args.timeout)
    except (KeyError, OSError, RuntimeError, ValueError, subprocess.TimeoutExpired) as exc:
        print(str(exc), file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
