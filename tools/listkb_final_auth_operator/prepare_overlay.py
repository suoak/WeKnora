"""Rebind exactly three reviewed access overlays; never edit original sources or build."""
import argparse
import hashlib
import json
from pathlib import Path

PACKAGE = Path(__file__).resolve().parent


def lf(path):
    return path.read_bytes().replace(b"\r\n", b"\n")


def prepare(worktree, outdir, packet=PACKAGE):
    worktree, outdir, packet = worktree.resolve(), outdir.resolve(), packet.resolve()
    expected = json.loads((packet / "source-inputs.json").read_text(encoding="utf-8"))
    required = {"internal/application/access/" + name for name in
                ["portal_mcp.go", "enterprise_public.go", "portal_candidate_identity.go"]}
    if set(expected["overlays"]) != required:
        raise ValueError("exact three-file overlay map required")
    checked = {}
    for name, facts in expected["overlays"].items():
        original = lf(worktree / name)
        overlay = lf(packet / "overlay" / (Path(name).name + ".overlay"))
        if hashlib.sha256(original).hexdigest() != facts["original_lf_sha256"]:
            raise ValueError("source drift from exact de5")
        if hashlib.sha256(overlay).hexdigest() != facts["overlay_lf_sha256"]:
            raise ValueError("reviewed overlay differs")
        checked[name] = overlay
    outdir.mkdir(parents=True, exist_ok=False)
    replacements = {}
    for name, body in checked.items():
        target = outdir / Path(name).name
        target.write_bytes(body)
        replacements[str(worktree / name)] = str(target)
    (outdir / "overlay.json").write_text(json.dumps({"Replace": replacements}, indent=2) + "\n")
    value = {"compiled_baseline_sha": expected["base_sha"], "original_sources_modified": False,
             "overlay_file_count": 3, "files": expected["overlays"]}
    (outdir / "manifest.json").write_text(json.dumps(value, indent=2) + "\n")
    return value


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--worktree", required=True, type=Path)
    parser.add_argument("--outdir", required=True, type=Path)
    args = parser.parse_args()
    print(json.dumps(prepare(args.worktree, args.outdir)))
