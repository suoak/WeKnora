import json
from pathlib import Path
import shutil
import tempfile
import unittest
from prepare_overlay import PACKAGE, prepare

ROOT = PACKAGE.parents[1]


class ExactOverlayTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.tree = self.root / "tree"
        self.packet = self.root / "packet"
        shutil.copytree(PACKAGE / "overlay", self.packet / "overlay")
        shutil.copyfile(PACKAGE / "source-inputs.json", self.packet / "source-inputs.json")
        for name in json.loads((PACKAGE / "source-inputs.json").read_text())["overlays"]:
            target = self.tree / name
            target.parent.mkdir(parents=True, exist_ok=True)
            target.write_bytes((ROOT / name).read_bytes())

    def test_exact_three_rebinding_originals_untouched(self):
        before = {str(p): p.read_bytes() for p in self.tree.rglob("*.go")}
        result = prepare(self.tree, self.root / "out", self.packet)
        self.assertEqual(result["overlay_file_count"], 3)
        self.assertEqual(before, {str(p): p.read_bytes() for p in self.tree.rglob("*.go")})
        mapping = json.loads((self.root / "out/overlay.json").read_text())["Replace"]
        self.assertEqual(len(mapping), 3)
        self.assertTrue(all(Path(v).is_file() for v in mapping.values()))

    def test_source_drift_rejected_before_output(self):
        target = next(self.tree.rglob("*.go"))
        target.write_bytes(target.read_bytes() + b"\n// drift\n")
        with self.assertRaises(ValueError):
            prepare(self.tree, self.root / "out", self.packet)
        self.assertFalse((self.root / "out").exists())

    def test_overlay_drift_rejected(self):
        target = next((self.packet / "overlay").glob("*.overlay"))
        target.write_bytes(target.read_bytes() + b"\n// drift\n")
        with self.assertRaises(ValueError):
            prepare(self.tree, self.root / "out", self.packet)

    def test_partial_map_rejected(self):
        path = self.packet / "source-inputs.json"
        data = json.loads(path.read_text())
        data["overlays"].pop(next(iter(data["overlays"])))
        path.write_text(json.dumps(data))
        with self.assertRaises(ValueError):
            prepare(self.tree, self.root / "out", self.packet)
