#!/usr/bin/env python3
"""Issue or update dedicated Armorial credentials for a Cupbearer deployment."""

import argparse
import base64
import fcntl
import json
import os
from pathlib import Path
import re
import shlex
import stat
import sys
import tempfile
import urllib.error
import urllib.parse
import urllib.request
import uuid


CLIENTS = {
    "YGG": ("HRPAuth-Yggdrasil-API", (
        "ops.token.verify", "ops.credentials.verify", "ops.users.read", "ops.users.claim",
        "ops.migrations.read", "ops.migrations.rollback", "ops.presence.key", "ops.sdk.write",
    )),
    "HASKINPROXY": ("HASkinProxy", ("ops.users.read", "ops.sdk.write")),
    "WINNERPROXY": ("WinnerProxy", ("ops.presence.key", "ops.sdk.write")),
    "SDKHANDLER": ("hrpauth-webui-sdkhandler", ("ops.sdk.read",)),
    "HASKINLIB": ("haskinlib", ("ops.token.verify", "ops.users.read")),
    "MCA": ("matchcore-arena", ("ops.token.verify", "ops.users.read")),
    "CASCADE": ("Cascade", (
        "ops.credentials.verify", "ops.users.claim", "ops.presence.key", "ops.sdk.write",
    )),
}
ASSIGNMENT = re.compile(r"^\s*(?:export\s+)?([A-Za-z_][A-Za-z0-9_]*)\s*=\s*(.*)$")
CLIENT_ID = re.compile(r"[A-Za-z0-9._-]{1,100}")
SERVICE_SECRET = re.compile(r"arcs_[A-Za-z0-9-]{1,64}_[a-f0-9]{64}")


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


def scalar_value(raw):
    if not raw.strip():
        return ""
    if raw.startswith(("'", '"')):
        return shlex.split(raw, comments=True)[0]
    return re.split(r"\s+#", raw, maxsplit=1)[0].strip()


def read_value(lines, key):
    for line in reversed(lines):
        match = ASSIGNMENT.fullmatch(line)
        if match and match[1] == key:
            return scalar_value(match[2])
    return ""


def write_credentials(path, lines, credentials):
    output = []
    for line in lines:
        match = ASSIGNMENT.fullmatch(line)
        if not match or match[1] not in credentials:
            output.append(line)
    output.extend(f"{key}={value}" for key, value in credentials.items())
    temp_path = None
    try:
        with tempfile.NamedTemporaryFile(mode="w", dir=path.parent, delete=False) as temp:
            temp_path = Path(temp.name)
            temp.write("\n".join(output) + "\n")
            temp.flush()
            os.fsync(temp.fileno())
        os.replace(temp_path, path)
    finally:
        if temp_path is not None:
            temp_path.unlink(missing_ok=True)
    return output


def request(opener, base, method, endpoint, credentials, payload):
    auth = base64.b64encode(":".join(credentials).encode()).decode()
    req = urllib.request.Request(
        base + endpoint,
        data=json.dumps(payload).encode(),
        headers={"Authorization": "Basic " + auth, "Content-Type": "application/json"},
        method=method,
    )
    try:
        response = opener.open(req, timeout=10)
    except urllib.error.HTTPError as error:
        response = error
    with response:
        try:
            body = json.loads(response.read(64 * 1024))
        except (ValueError, UnicodeError):
            body = {}
        return response.status, body.get("data", {}) if isinstance(body, dict) else {}


def provision(path, opener, base, lines, prefix, super_pair):
    default_id, required_scopes = CLIENTS[prefix]
    id_key, secret_key = prefix + "_CLIENT_ID", prefix + "_CLIENT_SECRET"
    current_id, current_secret = read_value(lines, id_key), read_value(lines, secret_key)
    target_id = current_id if current_id and current_id != super_pair[0] else default_id
    if not CLIENT_ID.fullmatch(target_id):
        raise ValueError(f"{prefix}: invalid client ID")

    if current_id and current_id != super_pair[0] and current_secret not in ("", "change-me", super_pair[1]):
        status, data = request(opener, base, "POST", "/oauth/token",
                               (current_id, current_secret), {"grant_type": "client_credentials"})
        if status == 200 and isinstance(data, dict) and isinstance(data.get("scope"), str):
            current_scopes = data["scope"].split()
            scopes = list(dict.fromkeys(current_scopes + list(required_scopes)))
            if scopes != current_scopes:
                status, _ = request(opener, base, "PUT", f"/internal/oauth/clients/{target_id}/scopes",
                                    super_pair, {"scopes": scopes})
                if status != 200:
                    raise ValueError(f"{prefix}: Core rejected the scope update (HTTP {status})")
            print(f"{prefix}: dedicated credential verified")
            return lines
        if status != 401:
            raise ValueError(f"{prefix}: could not verify current credential (HTTP {status})")

    credential_id = uuid.uuid4().hex
    status, data = request(opener, base, "POST", "/internal/oauth/clients", super_pair, {
        "client_id": target_id,
        "credential_id": credential_id,
        "scopes": required_scopes,
    })
    if status == 409:
        raise ValueError(f"{prefix}: client {target_id} already exists; supply its dedicated credential or rotate it explicitly")
    if status != 201 or not isinstance(data, dict):
        raise ValueError(f"{prefix}: Core did not issue a credential (HTTP {status})")
    secret = data.get("client_secret", "")
    if (data.get("client_id") != target_id or data.get("credential_id") != credential_id
            or data.get("scopes") != list(required_scopes) or not isinstance(secret, str)
            or not SERVICE_SECRET.fullmatch(secret)):
        raise ValueError(f"{prefix}: unexpected issuance result; check credential {credential_id}")
    try:
        output = write_credentials(path, lines, {id_key: target_id, secret_key: secret})
    except OSError:
        raise ValueError(f"{prefix}: could not persist issued credential {credential_id}; rotate explicitly") from None
    print(f"{prefix}: dedicated credential issued")
    return output


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--env-file", type=Path, default=Path(__file__).with_name(".env"))
    parser.add_argument("--core-url", default="http://127.0.0.1:2778")
    parser.add_argument("clients", nargs="*", metavar="CLIENT", help=", ".join(CLIENTS) + " (default: all)")
    args = parser.parse_args()
    for prefix in args.clients:
        if prefix not in CLIENTS:
            parser.error(f"unknown client {prefix!r}")
    base = args.core_url.rstrip("/")
    url = urllib.parse.urlsplit(base)
    if (url.username or url.password or url.query or url.fragment or not url.hostname
            or (url.scheme != "https" and not (
                url.scheme == "http" and url.hostname in {"localhost", "127.0.0.1", "::1"}
            ))):
        parser.error("Core URL must use HTTPS or HTTP on loopback")

    try:
        directory = os.open(args.env_file.parent, os.O_RDONLY)
        try:
            fcntl.flock(directory, fcntl.LOCK_EX)
            if not stat.S_ISREG(args.env_file.lstat().st_mode):
                raise ValueError("env file must be a regular file")
            lines = args.env_file.read_text().splitlines()
            super_pair = (read_value(lines, "HRPAUTH_SUPER_CLIENT_ID"),
                          read_value(lines, "HRPAUTH_SUPER_CLIENT_SECRET"))
            if not all(super_pair) or super_pair[1] == "change-me":
                raise ValueError("configure the built-in Super Client pair in the deployment env file")
            owners = {}
            for prefix, (default_id, _) in CLIENTS.items():
                current_id = read_value(lines, prefix + "_CLIENT_ID")
                target_id = current_id if current_id and current_id != super_pair[0] else default_id
                previous = owners.setdefault(target_id.casefold(), prefix)
                if previous != prefix:
                    raise ValueError(f"{previous} and {prefix} must have separate Armorial client IDs")
            opener = urllib.request.build_opener(NoRedirect())
            for prefix in args.clients or CLIENTS:
                lines = provision(args.env_file, opener, base, lines, prefix, super_pair)
        finally:
            os.close(directory)
    except (OSError, ValueError) as error:
        print(f"Armorial provisioning failed: {error}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
