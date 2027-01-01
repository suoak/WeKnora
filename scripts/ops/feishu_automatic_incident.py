"""Offline approval issuer for two explicit automatic-service incident domains.

No HTTP, Redis, execute, environment-key fallback or key generation. A signed
approval admits a transition for at most 15 minutes; it does not reset or grant
the service's separate five-minute real-run deadline. Use on the managed Unix
signing host only. The service still rechecks current state and authority.
"""

import argparse
import hashlib
import importlib.util
import json
import os
from pathlib import Path
import re
import stat
import sys
import tempfile
import time
import uuid


TARGET = "44303960-c004-432d-9ec9-3d45d3a5d063"
ACK = "feishu_automatic_incident_ack_v1"
PROMOTE = "feishu_automatic_scoped_promote_v1"
MAX_INPUT = 64 * 1024
MAX_ARTIFACT = 16 * 1024 * 1024
WINDOW_MS = 900_000
CLOCK_SKEW_MS = 5_000
SHA = re.compile(r"[a-f0-9]{64}\Z")
REQUIRED = frozenset("""
version plan_id epoch actor_id approval_key_id namespace source_id config_sha256
source_facts_sha256 source_authority_sha256 runtime_sha worker_id worker_value
membership_revision consumer_server_id guard_fingerprint original_trip
original_trip_audit_id guard_audit_id control_audit_id evidence_sha256
prior_state_sha256 prior_receipt_sha256 legacy_state_sha256 accept_unknown_root_cause
hold_after_canary allowed_source_ids sync_deletions selected_resource_count
created_ms expires_ms prior_policy_receipt_sha256
""".split())
OPTIONAL = frozenset({"prior_policy_epoch", "superseded_prepared_epoch",
                      "prepared_commit_reference_sha256", "approved_document_retry"})
RETRY = frozenset({"source_resource_id_sha256", "external_id_sha256",
                   "expected_failure_code", "expected_source_version", "expected_attempts"})


class Rejected(ValueError):
    """Fixed errors only; never attach input, path, key bytes or provider text."""


def reject():
    raise Rejected("incident_approval_rejected")


def load_legacy():
    # Explicit sibling path: neither ambient CWD modules nor legacy main().
    path = Path(__file__).resolve().with_name("feishu_recovery.py")
    spec = importlib.util.spec_from_file_location("_feishu_incident_legacy_helpers", path)
    if spec is None or spec.loader is None:
        reject()
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


_legacy = load_legacy()


def unique_object(pairs):
    result = {}
    for key, value in pairs:
        if key in result:
            reject()
        result[key] = value
    return result


def bounded_value(value, depth=0, counter=None):
    if counter is None:
        counter = [0]
    counter[0] += 1
    if depth > 8 or counter[0] > 512:
        reject()
    if value is None or type(value) is bool:
        return
    if type(value) is int:
        if abs(value) > 9_007_199_254_740_991:
            reject()
        return
    if type(value) is str:
        if len(value.encode("utf-8")) > 4096:
            reject()
        return
    if type(value) is list and len(value) <= 16:
        for item in value:
            bounded_value(item, depth + 1, counter)
        return
    if type(value) is dict and len(value) <= 64:
        for key, item in value.items():
            if type(key) is not str:
                reject()
            bounded_value(key, depth + 1, counter)
            bounded_value(item, depth + 1, counter)
        return
    # Floats (finite or otherwise), tuples, custom objects and bool-as-int
    # coercions are not part of either typed Go plan schema.
    reject()


def strict_json(raw):
    if type(raw) is not bytes or not 0 < len(raw) <= MAX_INPUT:
        reject()
    try:
        value = json.loads(raw.decode("utf-8"), object_pairs_hook=unique_object,
                           parse_constant=lambda _value: reject(),
                           parse_float=lambda _value: reject())
        bounded_value(value)
        return value
    except (ValueError, UnicodeError, RecursionError, OverflowError):
        reject()


def canonical(value):
    bounded_value(value)
    return _legacy.canonical(value)


def digest(value):
    return hashlib.sha256(canonical(value)).hexdigest()


def path_snapshot(path):
    path = Path(path)
    if ".." in path.parts:
        reject()
    absolute = Path(os.path.abspath(path))  # No resolve(): do not hide symlink components.
    cursor = Path(absolute.anchor)
    result = []
    for index, component in enumerate(absolute.parts):
        if index:
            cursor /= component
        info = cursor.lstat()
        attributes = getattr(info, "st_file_attributes", 0)
        if attributes is None or stat.S_ISLNK(info.st_mode) or attributes & 0x400:
            reject()  # Includes Windows junctions/reparse points.
        final = index == len(absolute.parts) - 1
        if not (stat.S_ISREG(info.st_mode) if final else stat.S_ISDIR(info.st_mode)):
            reject()
        result.append((str(cursor), info.st_dev, info.st_ino, stat.S_IFMT(info.st_mode)))
    return absolute, result, info


def file_stamp(info):
    return (info.st_dev, info.st_ino, info.st_mode, info.st_size,
            info.st_mtime_ns, info.st_ctime_ns)


def read_regular(path, maximum=MAX_INPUT):
    absolute, ancestry, before = path_snapshot(path)
    if before.st_size > maximum:
        reject()
    flags = os.O_RDONLY | getattr(os, "O_BINARY", 0) | getattr(os, "O_NOFOLLOW", 0)
    flags |= getattr(os, "O_NONBLOCK", 0)  # A raced FIFO cannot block open on Unix.
    descriptor = os.open(absolute, flags)
    try:
        opened = os.fstat(descriptor)
        if not stat.S_ISREG(opened.st_mode) or file_stamp(opened) != file_stamp(before):
            reject()
        chunks, count = [], 0
        while count <= maximum:
            chunk = os.read(descriptor, min(65536, maximum + 1 - count))
            if not chunk:
                break
            chunks.append(chunk)
            count += len(chunk)
        if count > maximum or file_stamp(os.fstat(descriptor)) != file_stamp(opened):
            reject()
        _, after_ancestry, after = path_snapshot(absolute)
        if after_ancestry != ancestry or file_stamp(after) != file_stamp(opened):
            reject()
        return b"".join(chunks), (ancestry, file_stamp(after))
    finally:
        os.close(descriptor)


def read_bounded(path, maximum=MAX_INPUT):
    return read_regular(path, maximum)[0]


def text(value, maximum=256):
    if type(value) is not str or not value or len(value.encode("utf-8")) > maximum:
        reject()
    if any(ord(char) < 32 or ord(char) == 127 for char in value):
        reject()
    return value


def integer(value, minimum, maximum):
    if type(value) is not int or not minimum <= value <= maximum:
        reject()
    return value


def sha(value):
    if type(value) is not str or not SHA.fullmatch(value):
        reject()
    return value


def identifier(value):
    try:
        if type(value) is not str or str(uuid.UUID(value)) != value:
            reject()
    except (ValueError, AttributeError):
        reject()
    return value


def validate_plan(envelope, args, now_ms):
    if type(envelope) is not dict or set(envelope) != {"plan", "plan_sha256"}:
        reject()
    if args.domain not in (ACK, PROMOTE):
        reject()
    plan = envelope["plan"]
    fields = REQUIRED | ({"canary_state_json_sha256", "canary_witness_sha256"}
                         if args.domain == PROMOTE else set())
    if type(plan) is not dict or not fields <= set(plan) or set(plan) - fields - OPTIONAL:
        reject()
    bounded_value(plan)
    if type(plan["version"]) is not int or plan["version"] != 1:
        reject()
    for field in ("plan_id", "epoch", "source_id", "consumer_server_id"):
        identifier(plan[field])
    for field in ("prior_policy_epoch", "superseded_prepared_epoch"):
        if field in plan:
            identifier(plan[field])
    if ("superseded_prepared_epoch" in plan) != ("prepared_commit_reference_sha256" in plan):
        reject()
    for field in fields | (set(plan) & OPTIONAL):
        if field.endswith("sha256") or field in ("approval_key_id", "guard_fingerprint"):
            sha(plan[field])
    for field in ("actor_id", "namespace", "runtime_sha", "worker_id", "worker_value",
                  "membership_revision", "original_trip", "original_trip_audit_id",
                  "guard_audit_id", "control_audit_id"):
        text(plan[field])
    if not re.fullmatch(r"[a-f0-9]{40}", plan["runtime_sha"]):
        reject()
    namespace = plan["namespace"]
    prefix, suffix = "feishu:safety:{", "}:"
    if not namespace.startswith(prefix) or not namespace.endswith(suffix):
        reject()
    inner = namespace[len(prefix):-len(suffix)]
    # Go guard.New uses UTF-8 byte len <=100, not character count or \s.
    # The existing text() rejection of ASCII controls/DEL remains stricter.
    if not inner or len(inner.encode("utf-8")) > 100 or any(c in inner for c in "{} \t\r\n"):
        reject()
    if not re.fullmatch(r"[0-9]{1,20}", plan["membership_revision"]):
        reject()
    if not re.fullmatch(r"[a-z0-9_]{1,128}", plan["original_trip"]):
        reject()
    for field in ("original_trip_audit_id", "guard_audit_id", "control_audit_id"):
        if not re.fullmatch(r"[0-9]{1,20}-[0-9]{1,20}", plan[field]):
            reject()
    for field in ("accept_unknown_root_cause", "hold_after_canary", "sync_deletions"):
        if type(plan[field]) is not bool:
            reject()
    if plan["accept_unknown_root_cause"] is not True or plan["sync_deletions"] is not True:
        reject()
    if plan["source_id"] != TARGET or type(plan["allowed_source_ids"]) is not list or plan["allowed_source_ids"] != [TARGET]:
        reject()
    bindings = {"source_id": args.source, "actor_id": args.actor,
                "approval_key_id": args.key_id, "namespace": args.namespace,
                "runtime_sha": args.runtime_sha, "epoch": args.epoch}
    if any(type(expected) is not str or plan[field] != expected for field, expected in bindings.items()):
        reject()
    count = integer(plan["selected_resource_count"], 1, 64)
    if type(args.selected_resource_count) is not int or count != args.selected_resource_count:
        reject()
    created = integer(plan["created_ms"], 1, 9_007_199_254_740_991)
    expires = integer(plan["expires_ms"], 1, 9_007_199_254_740_991)
    if not 0 < expires - created <= WINDOW_MS or created > now_ms + CLOCK_SKEW_MS or expires <= now_ms:
        reject()
    if args.domain == ACK:
        if plan["hold_after_canary"] is not True or plan["original_trip"] in {
            "operator_incident_canary_active", "operator_scoped_service_active",
            "operator_canary_verified_hold", "operator_emergency_stop",
        }:
            reject()
    elif plan["hold_after_canary"] is not False or plan["original_trip"] != "operator_canary_verified_hold":
        reject()
    if args.domain == PROMOTE:
        if "prior_policy_epoch" not in plan:
            reject()
        identifier(plan["prior_policy_epoch"])
        if plan["prior_policy_receipt_sha256"] == hashlib.sha256(b"").hexdigest():
            reject()
    if "approved_document_retry" in plan:
        retry = plan["approved_document_retry"]
        if args.domain != ACK or type(retry) is not dict or set(retry) != RETRY:
            reject()
        sha(retry["source_resource_id_sha256"])
        sha(retry["external_id_sha256"])
        if retry["expected_failure_code"] != "feishu_document_permission_denied" or retry["expected_source_version"] != "1782353621":
            reject()
        integer(retry["expected_attempts"], 1, 1)
    claimed = sha(envelope["plan_sha256"])
    if claimed != sha(args.plan_sha256) or claimed != digest(plan):
        reject()
    return plan


def reviewed_digest(path):
    raw, manifest_stamp = read_regular(path)
    manifest = strict_json(raw)
    if type(manifest) is not dict or set(manifest) != {"review_outcome", "reviewer", "artifacts"}:
        reject()
    if manifest["review_outcome"] != "accepted":
        reject()
    text(manifest["reviewer"], 128)
    items = manifest["artifacts"]
    kinds = {"backup_restore", "isolation_safety", "source_authorization", "runtime_identity"}
    if type(items) is not list or len(items) != 4:
        reject()
    root = Path(os.path.abspath(path)).parent
    seen = set()
    snapshots = {}
    for item in items:
        if type(item) is not dict or set(item) != {"kind", "file", "sha256"}:
            reject()
        if type(item["kind"]) is not str or item["kind"] not in kinds or item["kind"] in seen:
            reject()
        seen.add(item["kind"])
        relative = text(item["file"], 240)
        if not re.fullmatch(r"[A-Za-z0-9._/-]+", relative) or any(part in ("", ".", "..") for part in relative.split("/")):
            reject()
        artifact = root / relative
        content, stamp = read_regular(artifact, MAX_ARTIFACT)
        if hashlib.sha256(content).hexdigest() != sha(item["sha256"]):
            reject()
        snapshots[relative] = (content, stamp)
    # Run the unchanged legacy validator only on bounded, private, immutable
    # copies. Its unbounded read_bytes() never sees the untrusted input paths.
    with tempfile.TemporaryDirectory(prefix="feishu-reviewed-evidence-") as directory:
        private = Path(directory)
        for relative, (content, _) in snapshots.items():
            destination = private / relative
            destination.parent.mkdir(parents=True, exist_ok=True)
            with destination.open("xb") as stream:
                stream.write(content)
        name = ".reviewed-manifest.json"
        while any(Path(relative).parts[0] == name for relative in snapshots):
            name = "." + name
        copied_manifest = private / name
        with copied_manifest.open("xb") as stream:
            stream.write(raw)
        result = _legacy.reviewed_evidence(copied_manifest)
    if result != hashlib.sha256(raw).hexdigest():
        reject()
    if read_regular(path) != (raw, manifest_stamp):
        reject()
    for relative, expected in snapshots.items():
        if read_regular(root / relative, MAX_ARTIFACT) != expected:
            reject()
    return result


def build_record(plan, args, evidence, signer, now_ms):
    from cryptography.hazmat.primitives.asymmetric.ed25519 import Ed25519PrivateKey
    from cryptography.hazmat.primitives.serialization import Encoding, PublicFormat

    validate_plan({"plan": plan, "plan_sha256": args.plan_sha256}, args, now_ms)
    if not isinstance(signer, Ed25519PrivateKey):
        reject()
    key_id = hashlib.sha256(signer.public_key().public_bytes(Encoding.Raw, PublicFormat.Raw)).hexdigest()
    if key_id != plan["approval_key_id"] or key_id != args.key_id:
        reject()
    seconds = integer(args.valid_seconds, 1, 900)
    if not re.fullmatch(r"[A-Za-z0-9:._/-]{1,180}", args.reference) or "://" in args.reference:
        reject()
    expires = min(plan["expires_ms"], now_ms + seconds * 1000)
    if expires <= now_ms or expires <= plan["created_ms"]:
        reject()
    record = {"version": 1, "domain": args.domain, "key_id": key_id,
              "plan_sha256": digest(plan), "actor_id": plan["actor_id"],
              "reference": args.reference, "evidence_sha256": sha(evidence),
              "expires_ms": expires, "signature": ""}
    record["signature"] = signer.sign(canonical(record)).hex()
    return record


def publish_new(path, record):
    # Serialize/flush into a private staging directory first. The hard-link
    # publication is one no-overwrite operation; failed signing/writing/linking
    # cannot leave a partial approval at the requested output path.
    output = Path(path)
    canonical(record)  # Ensure serialization is valid before any filesystem write.
    staging = tempfile.TemporaryDirectory(prefix=".feishu-approval-", dir=output.parent)
    published = False
    try:
        staged = Path(staging.name) / "approval.json"
        _legacy.write_new(staged, record)
        with staged.open("r+b") as stream:
            os.fsync(stream.fileno())
        os.link(staged, output)
        published = True  # Commit point: the complete new approval now exists.
    finally:
        try:
            staging.cleanup()
        except OSError:
            if not published:
                raise
            # A cleanup fault after commit is reported as committed, never as
            # a failed approval suggesting a blind second signing operation.
            return False
    return True


def approve(args):
    envelope = strict_json(read_bounded(args.plan_file))
    plan = validate_plan(envelope, args, int(time.time() * 1000))
    # Always use the original managed-Unix restriction, including on Windows.
    # No test/environment flag or alternate key reader is exposed by this CLI.
    key = _legacy.restricted_read(args.approval_key_file)
    from cryptography.hazmat.primitives.serialization import load_pem_private_key

    signer = load_pem_private_key(key, password=None)
    evidence = reviewed_digest(args.evidence_manifest)
    now = int(time.time() * 1000)
    validate_plan(envelope, args, now)  # Slow review/key IO cannot extend admission.
    record = build_record(plan, args, evidence, signer, now)
    return publish_new(args.output, record)


class FixedErrorParser(argparse.ArgumentParser):
    def error(self, message):
        self.exit(2, "incident_approval_arguments_rejected\n")


def parser():
    result = FixedErrorParser(description=__doc__)
    result.add_argument("action", choices=["approve"])
    for name in ("source", "actor", "key-id", "namespace", "runtime-sha", "epoch",
                 "plan-sha256", "plan-file", "approval-key-file", "evidence-manifest",
                 "reference", "output"):
        result.add_argument("--" + name, required=True)
    result.add_argument("--domain", choices=[ACK, PROMOTE], required=True)
    result.add_argument("--selected-resource-count", type=int, required=True)
    result.add_argument("--valid-seconds", type=int, default=300)
    return result


def main(argv=None):
    args = parser().parse_args(argv)
    try:
        cleaned = approve(args)
    except Exception:
        # No chained exception, paths, input JSON, key material or raw IO text.
        print("incident_approval_rejected; no execution was requested", file=sys.stderr)
        return 1
    status = "incident_approval_written" if cleaned else "incident_approval_written_cleanup_pending"
    print(status + "; admission_only; runtime_deadline_unchanged")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
