from pathlib import Path
import hashlib
import runpy
import tempfile
import unittest

api = runpy.run_path(str(Path(__file__).with_name("release_material.py")))
verify = api["verify"]
SHA = "a" * 40


class Material(unittest.TestCase):
    def build(self, kind="app"):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        root = Path(tmp.name)
        lines = []
        for name in sorted(api["CONTENTS"][kind] | {"source-sha.txt"}):
            data = (SHA + "\n").encode() if name == "source-sha.txt" else name.encode()
            (root / name).write_bytes(data)
            lines.append(hashlib.sha256(data).hexdigest() + "  " + name + "\n")
        (root / "SHA256SUMS").write_bytes("".join(lines).encode())
        return root

    def test_all_outputs(self):
        for kind in api["CONTENTS"]:
            self.assertEqual(verify(kind, self.build(kind), SHA)["revision"], SHA)

    def test_wrong_revision(self):
        for value in ("b" * 40, "HEAD", SHA + "\n"):
            with self.assertRaises(ValueError):
                verify("app", self.build(), value)

    def test_tampering(self):
        for name in ("WeKnora", "extra", "source-sha.txt", "libanydoc_go.a"):
            root = self.build()
            (root / name).write_bytes(b"changed")
            with self.assertRaises(ValueError):
                verify("app", root, SHA)

    def test_checksums(self):
        root = self.build()
        manifest = root / "SHA256SUMS"
        lines = manifest.read_bytes().splitlines(keepends=True)
        for data in (lines[0], b"".join(lines + lines[:1]), b"0" * 64 + b"  ../outside\n"):
            manifest.write_bytes(data)
            with self.assertRaises(ValueError):
                verify("app", root, SHA)


if __name__ == "__main__":
    unittest.main(verbosity=2)
