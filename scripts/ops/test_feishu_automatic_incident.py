"""Pure offline fixtures only; no operational key files or network requests."""

import contextlib
import copy
import hashlib
import importlib.util
import io
import json
import os
import stat
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest
from unittest import mock


HERE = Path(__file__).resolve().parent
SPEC = importlib.util.spec_from_file_location("incident_adapter_under_test", HERE / "feishu_automatic_incident.py")
adapter = importlib.util.module_from_spec(SPEC)
with mock.patch("urllib.request.build_opener", side_effect=AssertionError("network forbidden")):
    SPEC.loader.exec_module(adapter)  # No __main__, legacy main or network operation.

NOW = 1_700_000_000_000
SEED = bytes.fromhex("9d61b19deffd5a60ba844af492ec2cc44449c5697b326919703bac031cae7f60")


def fixture(domain=adapter.ACK):
    from cryptography.hazmat.primitives.asymmetric.ed25519 import Ed25519PrivateKey
    from cryptography.hazmat.primitives.serialization import Encoding, PublicFormat

    signer = Ed25519PrivateKey.from_private_bytes(SEED)  # Public RFC8032 test seed, not an operational key.
    key_id = hashlib.sha256(signer.public_key().public_bytes(Encoding.Raw, PublicFormat.Raw)).hexdigest()
    plan = {name: "a" * 64 for name in adapter.REQUIRED if name.endswith("sha256")}
    plan.update(version=1, plan_id="00000000-0000-4000-8000-000000000001",
                epoch="00000000-0000-4000-8000-000000000002", actor_id="synthetic-review-actor",
                approval_key_id=key_id, namespace="feishu:safety:{isolated_incident}:",
                source_id=adapter.TARGET, runtime_sha="b" * 40, worker_id="synthetic-worker:1",
                worker_value="c" * 64 + ":00000000-0000-4000-8000-000000000003",
                membership_revision="3", consumer_server_id="00000000-0000-4000-8000-000000000004",
                guard_fingerprint="d" * 64, original_trip="feishu_request_permit_unconfirmed",
                original_trip_audit_id="1700000000000-0", guard_audit_id="1700000000000-1",
                control_audit_id="1700000000000-2", accept_unknown_root_cause=True,
                hold_after_canary=True, allowed_source_ids=[adapter.TARGET], sync_deletions=True,
                selected_resource_count=1, created_ms=NOW, expires_ms=NOW + adapter.WINDOW_MS)
    if domain == adapter.PROMOTE:
        plan.update(hold_after_canary=False, original_trip="operator_canary_verified_hold",
                    prior_policy_epoch="00000000-0000-4000-8000-000000000005",
                    canary_state_json_sha256="e" * 64, canary_witness_sha256="f" * 64)
    envelope = {"plan": plan, "plan_sha256": adapter.digest(plan)}
    args = SimpleNamespace(domain=domain, source=adapter.TARGET, actor=plan["actor_id"],
                           key_id=key_id, namespace=plan["namespace"], runtime_sha=plan["runtime_sha"],
                           epoch=plan["epoch"], plan_sha256=envelope["plan_sha256"],
                           selected_resource_count=1, valid_seconds=900, reference="TEST:offline-review")
    return envelope, args, signer


class OfflineIncidentTests(unittest.TestCase):
    def test_import_does_not_run_either_cli_or_open_network(self):
        self.assertNotEqual(adapter._legacy.__name__, "__main__")
        self.assertEqual(adapter._legacy.__file__, str(HERE / "feishu_recovery.py"))
        self.assertEqual(adapter.parser().get_default("valid_seconds"), 300)

    def test_duplicate_nonfinite_float_deep_overlong_and_surrogate_rejected(self):
        for raw in (b'{"a":1,"a":2}', b'{"a":{"b":1,"b":2}}', b'{"a":NaN}',
                    b'{"a":Infinity}', b'{"a":1.0}', b'{"a":1e999}', b'{"a":"\\ud800"}',
                    b'[' * 10 + b'0' + b']' * 10, b' ' * (adapter.MAX_INPUT + 1)):
            with self.subTest(raw=raw[:20]), self.assertRaises(adapter.Rejected):
                adapter.strict_json(raw)
        for value in (float("nan"), float("inf"), 1.0, {"a": float("nan")}):
            with self.assertRaises(adapter.Rejected):
                adapter.canonical(value)

    def test_existing_cross_language_fixed_vector_and_tamper(self):
        from cryptography.exceptions import InvalidSignature
        from cryptography.hazmat.primitives.asymmetric.ed25519 import Ed25519PublicKey

        path = HERE.parents[1] / "internal/feishusynccontrol/testdata/automatic_incident_python_vector.json"
        vector = adapter.strict_json(path.read_bytes())
        approval = vector["approval"]
        signature = bytes.fromhex(approval.pop("signature"))
        approval["signature"] = ""
        wire = adapter.canonical(approval)
        self.assertEqual(wire.hex(), vector["canonical_hex"])
        self.assertEqual(hashlib.sha256(wire).hexdigest(), vector["canonical_sha256"])
        public = Ed25519PublicKey.from_public_bytes(bytes.fromhex(vector["public_key_hex"]))
        public.verify(signature, wire)
        for field in ("domain", "actor_id", "plan_sha256", "evidence_sha256", "expires_ms"):
            changed = dict(approval)
            changed[field] = changed[field] + 1 if type(changed[field]) is int else changed[field] + "x"
            with self.assertRaises(InvalidSignature):
                public.verify(signature, adapter.canonical(changed))

    def test_both_domains_validate_and_sign_without_runtime_deadline_mutation(self):
        for domain in (adapter.ACK, adapter.PROMOTE):
            envelope, args, signer = fixture(domain)
            self.assertEqual(adapter.validate_plan(envelope, args, NOW), envelope["plan"])
            before = copy.deepcopy(envelope)
            record = adapter.build_record(envelope["plan"], args, "f" * 64, signer, NOW)
            self.assertEqual(record["version"], 1)
            self.assertEqual(record["domain"], domain)
            self.assertEqual(record["expires_ms"], NOW + 900_000)
            self.assertNotIn("canary_started_ms", record)
            self.assertNotIn("incarnation", record)
            self.assertNotIn("operation", record)
            self.assertEqual(before, envelope)
            signature = bytes.fromhex(record["signature"])
            record["signature"] = ""
            signer.public_key().verify(signature, adapter.canonical(record))

    def test_strict_bindings_fields_types_scope_and_window(self):
        mutations = {
            "unknown": lambda p: p.update(unreviewed=True),
            "version_bool": lambda p: p.update(version=True),
            "bool_int": lambda p: p.update(hold_after_canary=1),
            "count_bool": lambda p: p.update(selected_resource_count=True),
            "foreign": lambda p: p.update(source_id="00000000-0000-4000-8000-000000000009"),
            "expanded": lambda p: p.update(allowed_source_ids=[adapter.TARGET, adapter.TARGET]),
            "missing": lambda p: p.pop("worker_id"),
            "null_retry": lambda p: p.update(approved_document_retry=None),
            "trip": lambda p: p.update(original_trip="operator_canary_verified_hold"),
            "closed_hold": lambda p: p.update(hold_after_canary=False),
            "auto_cause": lambda p: p.update(accept_unknown_root_cause=False),
            "deletion": lambda p: p.update(sync_deletions=False),
            "long": lambda p: p.update(worker_id="x" * 257),
            "wide_window": lambda p: p.update(expires_ms=NOW + 900_001),
            "future": lambda p: p.update(created_ms=NOW + 5_001),
            "expired": lambda p: p.update(created_ms=NOW - 900_000, expires_ms=NOW),
            "unpaired": lambda p: p.update(superseded_prepared_epoch="00000000-0000-4000-8000-000000000008"),
        }
        for name, mutate in mutations.items():
            envelope, args, _ = fixture()
            mutate(envelope["plan"])
            envelope["plan_sha256"] = args.plan_sha256 = adapter.digest(envelope["plan"])
            with self.subTest(name=name), self.assertRaises(adapter.Rejected):
                adapter.validate_plan(envelope, args, NOW)
        for name in ("source", "actor", "key_id", "namespace", "runtime_sha", "epoch", "plan_sha256", "domain"):
            envelope, args, _ = fixture()
            setattr(args, name, "mismatch")
            with self.subTest(binding=name), self.assertRaises(adapter.Rejected):
                adapter.validate_plan(envelope, args, NOW)
        envelope, args, _ = fixture()
        envelope["plan"]["created_ms"] += 5_000
        envelope["plan_sha256"] = args.plan_sha256 = adapter.digest(envelope["plan"])
        adapter.validate_plan(envelope, args, NOW)

    def test_retry_exception_and_promote_are_not_interchangeable(self):
        envelope, args, _ = fixture()
        retry = {"source_resource_id_sha256": "a" * 64, "external_id_sha256": "b" * 64,
                 "expected_failure_code": "feishu_document_permission_denied",
                 "expected_source_version": "1782353621", "expected_attempts": 1}
        for changed in (retry, dict(retry, expected_attempts=2), dict(retry, unknown=True)):
            envelope["plan"]["approved_document_retry"] = changed
            envelope["plan_sha256"] = args.plan_sha256 = adapter.digest(envelope["plan"])
            if changed == retry:
                adapter.validate_plan(envelope, args, NOW)
            else:
                with self.assertRaises(adapter.Rejected):
                    adapter.validate_plan(envelope, args, NOW)
        envelope, args, _ = fixture(adapter.PROMOTE)
        envelope["plan"]["approved_document_retry"] = retry
        envelope["plan_sha256"] = args.plan_sha256 = adapter.digest(envelope["plan"])
        with self.assertRaises(adapter.Rejected):
            adapter.validate_plan(envelope, args, NOW)

    def test_review_manifest_reuses_original_rules_and_rejects_ambiguity(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            items = []
            for kind in ("backup_restore", "isolation_safety", "source_authorization", "runtime_identity"):
                body = ("synthetic " + kind).encode()
                name = kind + ".txt"
                (root / name).write_bytes(body)
                items.append({"kind": kind, "file": name, "sha256": hashlib.sha256(body).hexdigest()})
            value = {"review_outcome": "accepted", "reviewer": "synthetic-independent-reviewer", "artifacts": items}
            manifest = root / "manifest.json"
            raw = json.dumps(value).encode()
            manifest.write_bytes(raw)
            original_validator = adapter._legacy.reviewed_evidence
            def validate_copy(path):
                self.assertNotEqual(path, manifest)
                self.assertEqual(path.read_bytes(), raw)
                return original_validator(path)
            with mock.patch.object(adapter._legacy, "reviewed_evidence", side_effect=validate_copy) as original:
                self.assertEqual(adapter.reviewed_digest(manifest), hashlib.sha256(raw).hexdigest())
                original.assert_called_once()
            for mutation in ("unknown", "repeated_kind", "wrong_hash", "traversal", "not_accepted"):
                changed = copy.deepcopy(value)
                if mutation == "unknown":
                    changed["unreviewed"] = True
                elif mutation == "repeated_kind":
                    changed["artifacts"][1]["kind"] = changed["artifacts"][0]["kind"]
                elif mutation == "wrong_hash":
                    changed["artifacts"][0]["sha256"] = "0" * 64
                elif mutation == "traversal":
                    changed["artifacts"][0]["file"] = "../must-not-read"
                else:
                    changed["review_outcome"] = "pending"
                manifest.write_text(json.dumps(changed), encoding="utf8")
                with self.subTest(mutation=mutation), self.assertRaises(adapter.Rejected):
                    adapter.reviewed_digest(manifest)
            manifest.write_bytes(b'{"reviewer":"a","reviewer":"b"}')
            with self.assertRaises(adapter.Rejected):
                adapter.reviewed_digest(manifest)
            manifest.write_bytes(raw)
            with mock.patch.object(adapter._legacy, "reviewed_evidence", return_value="0" * 64):
                with self.assertRaises(adapter.Rejected):
                    adapter.reviewed_digest(manifest)

    def test_expiry_key_mismatch_and_invalid_reference_cannot_sign(self):
        envelope, args, signer = fixture()
        args.valid_seconds = 300
        record = adapter.build_record(envelope["plan"], args, "f" * 64, signer, NOW)
        self.assertEqual(record["expires_ms"], NOW + 300_000)
        for seconds in (0, 901, True, 1.0):
            args.valid_seconds = seconds
            with self.subTest(seconds=seconds), self.assertRaises(adapter.Rejected):
                adapter.build_record(envelope["plan"], args, "f" * 64, signer, NOW)
        args.valid_seconds = 300
        args.reference = "https://must-not-sign.invalid/"
        with self.assertRaises(adapter.Rejected):
            adapter.build_record(envelope["plan"], args, "f" * 64, signer, NOW)
        args.reference = "TEST:valid"
        args.key_id = "0" * 64
        with self.assertRaises(adapter.Rejected):
            adapter.build_record(envelope["plan"], args, "f" * 64, signer, NOW)

    def test_no_overwrite_and_failed_staging_or_link_leaves_no_output(self):
        with tempfile.TemporaryDirectory() as directory:
            target = Path(directory) / "approval.json"
            self.assertTrue(adapter.publish_new(target, {"synthetic": True}))
            original = target.read_bytes()
            with self.assertRaises(FileExistsError):
                adapter.publish_new(target, {"replacement": True})
            self.assertEqual(target.read_bytes(), original)
            target.unlink()  # Exact test-owned synthetic file only.
            original_writer = adapter._legacy.write_new
            def fail_after_write(path, value):
                original_writer(path, value)
                raise OSError("synthetic-secret-must-not-escape")
            with mock.patch.object(adapter._legacy, "write_new", side_effect=fail_after_write):
                with self.assertRaises(OSError):
                    adapter.publish_new(target, {"synthetic": True})
            self.assertEqual(list(Path(directory).iterdir()), [])
            with mock.patch.object(adapter.os, "link", side_effect=OSError("synthetic link failure")):
                with self.assertRaises(OSError):
                    adapter.publish_new(target, {"synthetic": True})
            self.assertEqual(list(Path(directory).iterdir()), [])

    def test_existing_restricted_reader_is_not_bypassed_on_windows(self):
        if os.name != "nt":
            self.skipTest("Windows refusal is specific to Windows; Unix operational signing not exercised")
        with self.assertRaisesRegex(ValueError, "managed Unix"):
            adapter._legacy.restricted_read("this-is-not-a-key-and-must-not-be-opened")

    def test_approve_entry_calls_real_windows_restriction_before_evidence_or_output(self):
        if os.name != "nt":
            self.skipTest("managed Unix private-key access intentionally not exercised")
        envelope, args, _ = fixture()
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            args.plan_file = root / "synthetic-plan.json"
            args.plan_file.write_text(json.dumps(envelope), encoding="utf8")
            args.approval_key_file = "not-an-operational-key-must-not-be-opened"
            args.evidence_manifest = root / "must-not-be-read.json"
            args.output = root / "must-not-be-created.json"
            with mock.patch.object(adapter.time, "time", return_value=NOW / 1000):
                with mock.patch.object(adapter._legacy, "restricted_read",
                                       wraps=adapter._legacy.restricted_read) as original:
                    with self.assertRaisesRegex(ValueError, "managed Unix"):
                        adapter.approve(args)
                    original.assert_called_once_with(args.approval_key_file)
            self.assertEqual(list(root.iterdir()), [args.plan_file])

    def test_errors_do_not_echo_inputs_or_key_material(self):
        argv = ["approve", "--domain", "sensitive-input-must-not-appear"]
        with contextlib.redirect_stderr(io.StringIO()) as error:
            with self.assertRaises(SystemExit):
                adapter.main(argv)
        self.assertNotIn("sensitive-input", error.getvalue())
        fake_args = SimpleNamespace()
        with mock.patch.object(adapter, "parser") as parser:
            parser.return_value.parse_args.return_value = fake_args
            with mock.patch.object(adapter, "approve", side_effect=ValueError("private-key-marker")):
                with contextlib.redirect_stderr(io.StringIO()) as error:
                    self.assertEqual(adapter.main([]), 1)
        self.assertNotIn("private-key-marker", error.getvalue())

    def test_namespace_matches_go_byte_bound_and_forbidden_ascii_set(self):
        for inner in ("knowhub.prod:blue", "n" * 100, "é" * 50, "name/path", "name\u00a0space"):
            envelope, args, _ = fixture()
            args.namespace = envelope["plan"]["namespace"] = "feishu:safety:{" + inner + "}:"
            envelope["plan_sha256"] = args.plan_sha256 = adapter.digest(envelope["plan"])
            adapter.validate_plan(envelope, args, NOW)
        for inner in ("", "n" * 101, "é" * 51, "bad name", "bad\tname", "bad{name", "bad}name"):
            envelope, args, _ = fixture()
            args.namespace = envelope["plan"]["namespace"] = "feishu:safety:{" + inner + "}:"
            envelope["plan_sha256"] = args.plan_sha256 = adapter.digest(envelope["plan"])
            with self.subTest(inner=inner[:10]), self.assertRaises(adapter.Rejected):
                adapter.validate_plan(envelope, args, NOW)

    def test_promote_requires_prior_policy_identity_and_nonempty_receipt(self):
        for fault in ("missing", "invalid", "empty_digest", "bad_digest"):
            envelope, args, _ = fixture(adapter.PROMOTE)
            plan = envelope["plan"]
            if fault == "missing":
                del plan["prior_policy_epoch"]
            elif fault == "invalid":
                plan["prior_policy_epoch"] = "bad"
            else:
                plan["prior_policy_receipt_sha256"] = hashlib.sha256(b"").hexdigest() if fault == "empty_digest" else ""
            envelope["plan_sha256"] = args.plan_sha256 = adapter.digest(plan)
            with self.subTest(fault=fault), self.assertRaises(adapter.Rejected):
                adapter.validate_plan(envelope, args, NOW)

    def test_cleanup_failure_distinguishes_committed_publish_and_failed_publish_in_main(self):
        real_temp = tempfile.TemporaryDirectory
        for through_main in (False, True):
            for committed in (False, True):
                with self.subTest(main=through_main, committed=committed), real_temp() as directory:
                    output = Path(directory) / "approval.json"
                    pending = []
                    def fail_cleanup(*args, **kwargs):
                        staging = real_temp(*args, **kwargs)
                        pending.append((staging, staging.cleanup))
                        def fail():
                            raise OSError("synthetic cleanup secret")
                        staging.cleanup = fail
                        return staging
                    def perform(_args=None):
                        return adapter.publish_new(output, {"synthetic": True})
                    try:
                        with contextlib.ExitStack() as stack:
                            stack.enter_context(mock.patch.object(adapter.tempfile, "TemporaryDirectory", side_effect=fail_cleanup))
                            if not committed:
                                stack.enter_context(mock.patch.object(adapter.os, "link", side_effect=OSError("synthetic precommit secret")))
                            if through_main:
                                stack.enter_context(mock.patch.object(adapter, "parser"))
                                stack.enter_context(mock.patch.object(adapter, "approve", side_effect=perform))
                                stdout, stderr = io.StringIO(), io.StringIO()
                                with contextlib.redirect_stdout(stdout), contextlib.redirect_stderr(stderr):
                                    status = adapter.main([])
                                self.assertEqual(status, 0 if committed else 1)
                                self.assertEqual("incident_approval_written_cleanup_pending" in stdout.getvalue(), committed)
                                self.assertNotIn("secret", stdout.getvalue() + stderr.getvalue())
                            elif committed:
                                self.assertFalse(perform())
                            else:
                                with self.assertRaises(OSError):
                                    perform()
                            self.assertEqual(output.exists(), committed)
                            if committed:
                                self.assertEqual(json.loads(output.read_bytes()), {"synthetic": True})
                    finally:
                        for staging, cleanup in pending:
                            cleanup()  # Only this test's still-owned private staging directory.

    def test_file_reader_rejects_special_files_and_intermediate_symlinks(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            ordinary = root / "ordinary"
            ordinary.write_bytes(b"synthetic")
            self.assertEqual(adapter.read_bounded(ordinary), b"synthetic")
            with self.assertRaises(adapter.Rejected):
                adapter.read_bounded(ordinary, maximum=4)
            with self.assertRaises(adapter.Rejected):
                adapter.read_bounded(root)
            real_lstat = Path.lstat
            def fake_fifo(path):
                info = real_lstat(path)
                if path == ordinary:
                    return SimpleNamespace(st_mode=stat.S_IFIFO | 0o600,
                                           st_file_attributes=getattr(info, "st_file_attributes", 0))
                return info
            with mock.patch.object(Path, "lstat", fake_fifo), mock.patch.object(adapter.os, "open") as opened:
                with self.assertRaises(adapter.Rejected):
                    adapter.read_bounded(ordinary)
                opened.assert_not_called()
            actual = root / "actual"
            actual.mkdir()
            (actual / "item").write_bytes(b"synthetic")
            for kind in ("symlink", "reparse"):
                def fake_ancestor(path):
                    info = real_lstat(path)
                    if path == actual:
                        return SimpleNamespace(st_mode=stat.S_IFLNK if kind == "symlink" else info.st_mode,
                                               st_file_attributes=0x400 if kind == "reparse" else 0)
                    return info
                with mock.patch.object(Path, "lstat", fake_ancestor), mock.patch.object(adapter.os, "open") as opened:
                    with self.subTest(kind=kind), self.assertRaises(adapter.Rejected):
                        adapter.read_bounded(actual / "item")
                    opened.assert_not_called()
            with mock.patch.object(adapter.os, "fstat", return_value=SimpleNamespace(st_mode=stat.S_IFIFO)), \
                    mock.patch.object(adapter.os, "read") as read:
                with self.assertRaises(adapter.Rejected):
                    adapter.read_bounded(ordinary)
                read.assert_not_called()

    def test_native_intermediate_symlink_when_os_permits(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            actual = root / "actual"
            actual.mkdir()
            (actual / "item").write_bytes(b"synthetic")
            link = root / "link"
            try:
                link.symlink_to(actual, target_is_directory=True)
            except OSError:
                self.skipTest("OS does not permit synthetic directory symlink creation")
            with self.assertRaises(adapter.Rejected):
                adapter.read_bounded(link / "item")

    def test_reviewed_sources_cannot_change_during_legacy_snapshot_validation(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            items = []
            for kind in ("backup_restore", "isolation_safety", "source_authorization", "runtime_identity"):
                (root / kind).write_bytes(kind.encode())
                items.append({"kind": kind, "file": kind, "sha256": hashlib.sha256(kind.encode()).hexdigest()})
            manifest = root / "manifest.json"
            raw = json.dumps({"review_outcome": "accepted", "reviewer": "synthetic", "artifacts": items}).encode()
            original_validator = adapter._legacy.reviewed_evidence
            for fault in ("manifest", "artifact"):
                manifest.write_bytes(raw)
                (root / "backup_restore").write_bytes(b"backup_restore")
                def change_after_copy(path):
                    result = original_validator(path)
                    if fault == "manifest":
                        manifest.write_bytes(raw + b" ")
                    else:
                        (root / "backup_restore").write_bytes(b"changed after bounded copy")
                    return result
                with mock.patch.object(adapter._legacy, "reviewed_evidence", side_effect=change_after_copy):
                    with self.subTest(fault=fault), self.assertRaises(adapter.Rejected):
                        adapter.reviewed_digest(manifest)


if __name__ == "__main__":
    unittest.main()
