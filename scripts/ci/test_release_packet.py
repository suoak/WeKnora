"""Release packet regression tests using only synthetic temporary files."""
import copy
import hashlib
import json
from pathlib import Path
import runpy
import tempfile
from types import SimpleNamespace
import unittest


audit = runpy.run_path(str(Path(__file__).with_name("audit_release.py")))["audit"]
REVISION = "a" * 40
DIGEST = "b" * 64


def encoded(value):
    return json.dumps(value, sort_keys=True, separators=(",", ":")).encode()


def sha(value):
    return hashlib.sha256(value).hexdigest()


class Packet(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory(prefix="synthetic-release-packet-")
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name).resolve()
        self.creation = dict(
            source_sha=REVISION, current_id="synthetic-old-container",
            candidate_id="synthetic-new-container", current_image="synthetic-old-image",
            candidate_image="synthetic-new-image", server_sha256="c" * 64,
        )
        self.binding = {key: self.creation[key] for key in
                        ("candidate_id", "candidate_image", "server_sha256")}
        self.binding["creation_receipt_sha256"] = sha(encoded(self.creation))
        reference = encoded(dict(configuration_sha256=DIGEST)).decode()
        self.queue = dict(
            request=dict(candidate_id=self.creation["candidate_id"],
                         candidate_image=self.creation["candidate_image"],
                         configuration_sha256=DIGEST),
            profile=dict(configuration_sha256=DIGEST), reference=reference,
            reference_sha=sha(reference.encode()),
        )
        self.queue["v3"] = self.reader()
        self.projection = dict(
            configuration_sha256=DIGEST, fixed_roles_match=True,
            states_unchanged=True, mount_metadata_equal=True,
            source_revision_matches=True,
        )

    def reader(self, old=None):
        values = dict(OLD=self.creation["current_id"] if old is None else old,
                      NEW=self.creation["candidate_id"], BASE=self.creation["current_image"],
                      IMAGE=self.creation["candidate_image"], EXPECTED=DIGEST)
        return "".join(f"{key} = {value!r}\n" for key, value in values.items())

    def packet(self, *, history=False):
        # Re-seal synthetic outer hashes so negative tests reach the intended
        # semantic check rather than stopping at an unrelated file hash.
        queue = copy.deepcopy(self.queue)
        queue["sources"] = {
            "redis_inprocess_auth.py": f"V3_PIN = {sha(queue['v3'].encode())!r}\n"
        }
        loaded = {name: sha(code.encode()) for name, code in queue["sources"].items()}
        bootstrap = f"PINS = {loaded!r}\n"
        base = b"# Synthetic base, never executed.\n"
        entry = (
            "PINS = 'packet-pins.json'\n"
            f"EXPECTED_BINDING = {self.binding!r}\n"
            f"BASE_PIN = {sha(base)!r}\n"
            "ONCE = 'synthetic.once'\n"
        ).encode()
        files = {
            "replace-synthetic-entry.py": entry,
            "replace-synthetic-creation.json": encoded(self.creation),
            "replace-synthetic-binding.json": encoded(self.binding),
            "minimal1_root.py": base,
            "reader-synthetic-queue.json": encoded(dict(
                queue_template=queue, queue_code=bootstrap,
                queue_pin=sha(bootstrap.encode()))),
            "config-projection-synthetic-result.json": encoded(
                dict(observation=self.projection)),
        }
        for name, data in files.items():
            (self.root / name).write_bytes(data)
        manifest = encoded({name: sha(data) for name, data in files.items()})
        (self.root / "packet-pins.json").write_bytes(manifest)
        if history:
            (self.root / "synthetic.once").write_bytes(b"synthetic prior attempt\n")
        return SimpleNamespace(entry=self.root / "replace-synthetic-entry.py",
                               manifest_sha=sha(manifest), commit=REVISION,
                               history=history)

    def test_historical_success(self):
        result = audit(self.packet(history=True))
        self.assertEqual(result, dict(mode="historical", checked_files=6,
                                     revision=REVISION, static_checks="pass",
                                     live_state="not_checked", release_authorized=False))

    def test_default_unused_success(self):
        args = self.packet()
        self.assertFalse(args.history)
        result = audit(args)
        self.assertEqual(result["mode"], "offline")
        self.assertEqual(result["static_checks"], "pass")
        self.assertEqual(result["live_state"], "not_checked")
        self.assertIs(result["release_authorized"], False)
        self.assertFalse((self.root / "synthetic.once").exists())

    def test_reuse(self):
        args = self.packet(history=True)
        args.history = False
        with self.assertRaisesRegex(ValueError, "^attempt_already_used$"):
            audit(args)

    def test_manifest(self):
        args = self.packet()
        args.manifest_sha = "0" * 64
        with self.assertRaisesRegex(ValueError, "^manifest_hash$"):
            audit(args)

    def test_revision(self):
        args = self.packet()
        args.commit = "0" * 40
        with self.assertRaisesRegex(ValueError, "^revision$"):
            audit(args)

    def test_stale_reader(self):
        self.queue["v3"] = self.reader(old="synthetic-stale-container")
        with self.assertRaisesRegex(ValueError, "^reader_OLD$"):
            audit(self.packet())

    def test_projection(self):
        self.projection["configuration_sha256"] = "0" * 64
        with self.assertRaisesRegex(ValueError, "^configuration$"):
            audit(self.packet())

    def test_substituted_candidate(self):
        self.binding["candidate_id"] = self.creation["current_id"]
        with self.assertRaisesRegex(ValueError, "^receipt_candidate_id$"):
            audit(self.packet())

    def test_reference_bytes(self):
        self.queue["reference"] += " "
        with self.assertRaisesRegex(ValueError, "^reference_bytes$"):
            audit(self.packet())

    def test_duplicate_keys(self):
        args = self.packet()
        duplicate = b'{"synthetic-key":1,"synthetic-key":2}'
        (self.root / "packet-pins.json").write_bytes(duplicate)
        args.manifest_sha = sha(duplicate)
        with self.assertRaisesRegex(ValueError, "^duplicate_json_key$"):
            audit(args)


if __name__ == "__main__":
    unittest.main(verbosity=2)
