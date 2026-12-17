#!/usr/bin/env python3
"""Archive signed Grail records and structured Cupbearer deployment results."""
import argparse
import base64
import hashlib
import json
from pathlib import Path
import re
import subprocess
import tempfile

# Match JSON strings first, so compacting an indented Go envelope preserves the
# signed payload's ordering, escaping, number spellings and string contents.
JSON_TOKEN = re.compile(rb'"(?:[^"\\]|\\.)*"|[ \t\r\n]+')
SAFE_PART = re.compile(r"[A-Za-z0-9][A-Za-z0-9._-]*\Z")
DELIVERY_ID = re.compile(r"[A-Za-z0-9._-]{1,128}\Z")
ED25519_SPKI = bytes.fromhex("302a300506032b6570032100")


def compact(data):
    return JSON_TOKEN.sub(lambda match: match[0] if match[0].startswith(b'"') else b"", data)


def encoded(value):
    return (json.dumps(value, ensure_ascii=True, indent=2, sort_keys=True) + "\n").encode()


def sha256(data):
    return hashlib.sha256(data).hexdigest()


def envelope(wrapper):
    obj = json.loads(wrapper)
    value = obj.get("envelope", obj)
    # Go indents persisted RawMessage values. Compact before parsing, then find
    # the payload's byte boundary with the decoder without serializing it again.
    data = compact(wrapper).decode()
    match = re.match(r'\{"payload":', data) or re.match(r'\{"envelope":\{"payload":', data)
    if not match:
        raise ValueError("unexpected Grail envelope layout")
    payload, end = json.JSONDecoder().raw_decode(data, match.end())
    raw = data[match.end():end].encode()
    signature = value["signature"]
    document = b'{"payload":' + raw + b',"signature":' + compact(encoded(signature)) + b"}\n"
    return document, raw, payload, signature


def verify(document, key):
    _, raw, _, signature = document
    if signature["alg"] != "ed25519" or signature["key_id"] != key["key_id"]:
        raise ValueError("unexpected signature algorithm or key ID")
    public = base64.b64decode(key["public_key"], validate=True)
    sig = base64.b64decode(signature["value"], validate=True)
    if len(public) != 32 or len(sig) != 64:
        raise ValueError("invalid Ed25519 key or signature length")
    with tempfile.TemporaryDirectory() as folder:
        directory = Path(folder)
        (directory / "key").write_bytes(ED25519_SPKI + public)
        (directory / "payload").write_bytes(raw)
        (directory / "sig").write_bytes(sig)
        subprocess.run(
            ["openssl", "pkeyutl", "-verify", "-pubin", "-keyform", "DER",
             "-inkey", directory / "key", "-rawin", "-in", directory / "payload",
             "-sigfile", directory / "sig"],
            stdout=subprocess.DEVNULL, check=True,
        )


def read(path):
    return json.loads(path.read_bytes())


def write(path, data, *, immutable=True):
    if path.exists():
        if path.read_bytes() == data:
            return
        if immutable:
            raise ValueError(f"immutable evidence conflicts with {path}")
    path.parent.mkdir(parents=True, exist_ok=True)
    with tempfile.NamedTemporaryFile(dir=path.parent, delete=False) as temp:
        temporary = Path(temp.name)
        try:
            temp.write(data)
            temp.close()
            temporary.replace(path)
        finally:
            temporary.unlink(missing_ok=True)


def part(value, pattern=SAFE_PART):
    if not pattern.fullmatch(value):
        raise ValueError(f"invalid archive path component {value!r}")
    return value


def pick(record, *keys):
    return {key: record[key] for key in keys if key in record}


def result(record):
    output = pick(record, "delivery_id", "seq", "environment", "issued_at", "discovered_at", "state")
    output["policy"] = pick(record.get("policy", {}), "decision", "matched_rule", "pending_reason_code")
    output["approval"] = pick(
        record.get("approval", {}), "required", "approved", "plan_digest", "approved_at", "approved_by",
    )
    output["executions"] = []
    for entry in record.get("executions", []) or []:
        attempt = pick(entry, "id", "plan_digest", "state", "started_at", "finished_at")
        attempt["steps"] = [
            pick(step, "id", "name", "ok", "detail_code") for step in entry.get("steps", []) or []
        ]
        output["executions"].append(attempt)
    return output


def run_result(record):
    output = pick(record, "id", "type", "state", "started_at", "finished_at")
    output["dry_run"] = bool((record.get("options") or {}).get("dry_run"))
    output["results"] = {}
    for project, entry in (record.get("results") or {}).items():
        entry = entry or {}
        item = pick(entry, "outcome", "declared_version", "active_version", "active_image_id",
                    "started_at", "finished_at", "detail_code")
        item["artifacts"] = [
            pick(artifact, "service", "unit", "source", "version", "channel", "platform", "digest")
            for artifact in entry.get("artifacts") or []
        ]
        output["results"][project] = item
    return output


def archive(origin, deployment, root_key, output, runs=None):
    if not (origin / "journal.jsonl").is_file() or not deployment.is_dir():
        raise ValueError("expected Grail journal and Cupbearer records directory")
    root = root_key.read_text().strip()
    keyring_paths = [origin / "keyring.env.json", *sorted((origin / "evidence/keyrings").glob("*.json"))]
    projects = {}
    roots = {}
    for path in keyring_paths:
        document = envelope(path.read_bytes())
        payload = document[2]
        if payload["root"]["public_key"] != root:
            raise ValueError(f"keyring root differs from the pinned trust anchor in {path}")
        verify(document, payload["root"])
        roots[payload["root"]["key_id"]] = payload["root"]
        for project, key in payload["projects"].items():
            projects[(project, key["key_id"])] = key
        write(output / "grail/keyrings" / f"{sha256(document[0])}.json", document[0])
    write(output / "grail/root-public-key.txt", (root + "\n").encode())

    versions = set()
    version_paths = sorted(origin.glob("meta/*/*/v/*.json"))
    version_paths.extend(sorted((origin / "evidence/versions").glob("*/*/*/*.json")))
    for path in version_paths:
        try:
            document = envelope(path.read_bytes())
        except FileNotFoundError:
            # A sweep can move a manifest between our two directory scans.
            # The next run also scans the durable pre-removal copy.
            continue
        payload = document[2]
        project, channel, version = (part(payload[key]) for key in ("project", "channel", "version"))
        verify(document, projects[(project, document[3]["key_id"])])
        leaf = f'{int(payload["seq"])}-{sha256(document[1])}.json'
        write(output / "grail/versions" / project / channel / version / leaf, document[0])
        versions.add((project, channel, version, leaf))

    deliveries = set()
    for path in sorted((origin / "deliveries").glob("*.json")):
        if path.name == "counter.json":
            continue
        document = envelope(path.read_bytes())
        verify(document, roots[document[3]["key_id"]])
        delivery = part(document[2]["delivery_id"], DELIVERY_ID)
        write(output / "grail/deliveries" / f"{delivery}.json", document[0])
        deliveries.add(delivery)

    # Archive journal entries individually. A partially written last line can
    # be retried next time, and any versions already gone remain discoverable.
    with (origin / "journal.jsonl").open("rb") as journal:
        for line in journal:
            if not line.endswith(b"\n"):
                break
            entry = json.loads(line)
            write(output / "grail/journal" / f'{int(entry["id"]):012}.json', encoded(entry))

    deployments = 0
    for path in sorted(deployment.glob("*.json")):
        record = result(read(path))
        delivery = part(record["delivery_id"], DELIVERY_ID)
        write(output / "cupbearer/deployments" / f"{delivery}.json", encoded(record), immutable=False)
        deployments += 1

    run_count = 0
    if runs is not None:
        if not runs.is_dir():
            raise ValueError("expected Cupbearer runs directory")
        for path in sorted(runs.glob("*.json")):
            record = run_result(read(path))
            run_id = part(record["id"])
            write(output / "cupbearer/runs" / f"{run_id}.json", encoded(record), immutable=False)
            run_count += 1
    print(f"Verified {len(versions)} versions and {len(deliveries)} deliveries, "
          f"collected {deployments} delivery outcomes and {run_count} runs")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("origin", type=Path)
    parser.add_argument("deployment", type=Path)
    parser.add_argument("root_key", type=Path)
    parser.add_argument("output", type=Path)
    parser.add_argument("--runs", type=Path, help="Cupbearer orchestration run history")
    archive(**vars(parser.parse_args()))


if __name__ == "__main__":
    main()
