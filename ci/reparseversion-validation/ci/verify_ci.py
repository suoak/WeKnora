"""Validate history-free source fixtures and exact named test results."""
import argparse
import collections
import hashlib
import json
import os
from pathlib import Path
import re
import stat
import subprocess
import sys

TARGETS = ("baseline", "revised")
PACKAGE = "example.invalid/versionmodel/internal/reparseversion"
PACKAGE_PATH = "internal/reparseversion"
DEFAULT_MANIFEST = Path(__file__).resolve().parent / "manifest.json"


def require(condition, reason):
    if not condition:
        raise ValueError(reason)


def write_json(path, value):
    path.write_bytes((json.dumps(value, sort_keys=True, indent=2) + "\n").encode("utf-8"))


def git(root, *args, data=None):
    env = {key: value for key, value in os.environ.items() if not key.startswith("GIT_")}
    env.update(GIT_CONFIG_GLOBAL=os.devnull, GIT_CONFIG_NOSYSTEM="1")
    if "commit-tree" in args:
        for role in ("AUTHOR", "COMMITTER"):
            env["GIT_" + role + "_NAME"] = "Source fixture"
            env["GIT_" + role + "_EMAIL"] = "fixture@example.invalid"
            env["GIT_" + role + "_DATE"] = "2000-01-01T00:00:00Z"
    return subprocess.run(["git", "-c", "core.fsmonitor=false", "-c", "core.autocrlf=false",
                           "-C", str(root), *args], input=data, stdout=subprocess.PIPE,
                          stderr=subprocess.PIPE, check=True, env=env).stdout


def sha(data):
    return hashlib.sha256(data).hexdigest()


def blob_oid(data):
    return hashlib.sha1(b"blob " + str(len(data)).encode("ascii") + b"\0" + data).hexdigest()


def load_manifest(path):
    raw = path.read_bytes()
    require(b"\r" not in raw and raw.endswith(b"\n") and not raw.startswith(b"\xef\xbb\xbf"), "manifest requires LF without BOM")
    manifest = json.loads(raw.decode("utf-8"))
    require(set(manifest) == {"schema", "targets"} and manifest["schema"] == 2, "invalid manifest schema")
    require(set(manifest["targets"]) == set(TARGETS), "invalid source labels")
    for label, count in zip(TARGETS, (40, 71)):
        target = manifest["targets"][label]
        require(set(target) == {"files", "tests"}, "unexpected source metadata")
        require(len(target["tests"]) == len(set(target["tests"])) == count, "invalid named inventory")
        require(all(name.startswith("Test") for name in target["tests"]), "invalid test name")
        require({"go.mod", "go.sum"}.issubset(target["files"]), "module files required")
        for name, spec in target["files"].items():
            require(name in ("go.mod", "go.sum") or re.fullmatch(r"internal/reparseversion/[a-z_]+\.go", name), "unsafe source path")
            require(set(spec) == {"blob_oid", "sha256", "origin_blob_oid"}, "unexpected file metadata")
            require(re.fullmatch(r"[a-f0-9]{40}", spec["blob_oid"]) and re.fullmatch(r"[a-f0-9]{64}", spec["sha256"]), "invalid source hashes")
            if name.endswith(".go"):
                require(spec["origin_blob_oid"] == spec["blob_oid"], "source differs from original blob")
            else:
                require(spec["origin_blob_oid"] is None, "minimal module must be generated")
    return manifest


def clean_directory(path):
    require(path.is_absolute(), "directory must be absolute")
    require(path.is_dir() and not path.is_symlink(), "real existing directory required")
    require(os.path.normcase(str(path.resolve())) == os.path.normcase(str(path)), "symlink or noncanonical directory")
    require(not list(path.iterdir()), "directory must be empty")


def materialize(manifest_path, label, root):
    target = load_manifest(manifest_path)["targets"][label]
    payload = manifest_path.parent / "sources" / label
    actual = {path.relative_to(payload).as_posix() for path in payload.rglob("*") if path.is_file()}
    require(actual == set(target["files"]), "unexpected payload files")
    for name, spec in target["files"].items():
        path = payload / name
        require(stat.S_ISREG(path.lstat().st_mode) and path.resolve() == path, "nonregular payload file")
        raw = path.read_bytes()
        require(sha(raw) == spec["sha256"] and blob_oid(raw) == spec["blob_oid"], "payload source hash mismatch")
    clean_directory(root)
    git(root, "init", "--quiet")
    for name in sorted(target["files"]):
        dest = root / name
        dest.parent.mkdir(parents=True, exist_ok=True)
        dest.write_bytes((payload / name).read_bytes())
        git(root, "add", "--", name)
    tree = git(root, "write-tree").decode().strip()
    commit = git(root, "commit-tree", tree, data=b"Source fixture\n").decode().strip()
    git(root, "update-ref", "refs/heads/fixture", commit)
    git(root, "symbolic-ref", "HEAD", "refs/heads/fixture")
    return source_check(root, label, manifest_path)


def source_check(root, label, manifest_path=DEFAULT_MANIFEST):
    require(label in TARGETS, "unsupported source label")
    expected = load_manifest(manifest_path)["targets"][label]["files"]
    require(root.is_absolute(), "source path must be absolute")
    require(os.path.normcase(str(root.resolve())) == os.path.normcase(str(root)), "noncanonical source root")
    require((root / ".git").is_dir() and not (root / ".git").is_symlink(), "independent Git directory required")
    require(Path(git(root, "rev-parse", "--show-toplevel").decode().strip()).resolve() == root.resolve(), "wrong Git root")
    require(git(root, "rev-list", "--count", "HEAD").strip() == b"1", "fixture history forbidden")
    head = {}
    for row in git(root, "ls-tree", "-rz", "HEAD").split(b"\0"):
        if row:
            meta, name = row.split(b"\t", 1)
            mode, kind, oid = meta.decode("ascii").split()
            require(mode == "100644" and kind == "blob", "source tree mode mismatch")
            head[name.decode("utf-8")] = oid
    wanted = {name: spec["blob_oid"] for name, spec in expected.items()}
    require(head == wanted, "source tree mismatch")
    require(not git(root, "ls-files", "--others", "-z"), "untracked source files")
    tracked = {}
    # Inspect the complete index, including staged files outside the package.
    for row in git(root, "ls-files", "--stage", "-z").split(b"\0"):
        if row:
            meta, name = row.split(b"\t", 1)
            mode, oid, stage = meta.decode("ascii").split()
            require(mode == "100644" and stage == "0", "index mode or conflict mismatch")
            tracked[name.decode("utf-8")] = oid
    require(tracked == wanted, "staged source/module mismatch")
    for name, spec in expected.items():
        path = root / name
        require(stat.S_ISREG(path.lstat().st_mode) and path.resolve() == path, "nonregular source file")
        require(sha(path.read_bytes()) == spec["sha256"], "worktree source/module mismatch")
    return {"label": label, "files": expected, "untracked": 0}


def preflight(root, label, evidence, manifest_path=DEFAULT_MANIFEST):
    clean_directory(evidence)
    require(root.resolve() not in evidence.resolve().parents and evidence.resolve() != root.resolve(), "evidence must be outside source checkout")
    return source_check(root, label, manifest_path)


def read_events(data):
    return [json.loads(line) for line in data.decode("utf-8-sig").splitlines() if line.strip()]


def audit(manifest_path, label, log):
    expected = set(load_manifest(manifest_path)["targets"][label]["tests"])
    runs, passes = collections.Counter(), collections.Counter()
    starts, completions, seeds = 0, 0, set()
    for event in read_events(log.read_bytes()):
        require(event.get("Package") == PACKAGE and "ImportPath" not in event, "unexpected or absent package")
        action = event.get("Action")
        require(action in ("start", "run", "pass", "output", "pause", "cont"), "unexpected/failed/skipped event")
        if "Test" in event:
            require(event["Test"] in expected, "unexpected test name")
            if action == "run":
                runs[event["Test"]] += 1
            if action == "pass":
                passes[event["Test"]] += 1
        elif action == "pass":
            completions += 1
        elif action == "start":
            starts += 1
        match = re.search(r"(?m)^-test\.shuffle ([0-9]+)\r?$", event.get("Output", ""))
        if match:
            seeds.add(match.group(1))
    require(starts == completions == 1 and len(seeds) == 1, "package completion or shuffle seed missing")
    require(runs == passes == collections.Counter({name: 10 for name in expected}), "named count10 inventory mismatch")
    return {"label": label, "named_tests": len(expected), "executions": sum(passes.values()),
            "skip": 0, "fail": 0, "shuffle_seed": sorted(seeds), "log_sha256": sha(log.read_bytes())}


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("command", choices=("materialize", "preflight", "source", "audit"))
    parser.add_argument("--source", type=Path)
    parser.add_argument("--manifest", type=Path, default=DEFAULT_MANIFEST)
    parser.add_argument("--label", choices=TARGETS, required=True)
    parser.add_argument("--evidence", type=Path)
    parser.add_argument("--log", type=Path)
    args = parser.parse_args()
    if args.command == "materialize":
        result = materialize(args.manifest, args.label, args.source)
    elif args.command == "preflight":
        result = preflight(args.source, args.label, args.evidence, args.manifest)
    elif args.command == "source":
        result = source_check(args.source, args.label, args.manifest)
    else:
        result = audit(args.manifest, args.label, args.log)
    print(json.dumps(result, sort_keys=True))


if __name__ == "__main__":
    try:
        main()
    except (ValueError, OSError, KeyError, subprocess.CalledProcessError) as exc:
        print("verification failed: " + str(exc), file=sys.stderr)
        sys.exit(1)
