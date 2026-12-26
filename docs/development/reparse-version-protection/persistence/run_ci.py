"""Linux gate: separate private streams, strict audit, allowlisted artifacts."""
import hashlib
import importlib.util
import json
import os
import platform
from pathlib import Path
import subprocess
import sys

BASE = "77a1a7db81bda9c289c26a091036623737f5a778"
DOC = "docs/development/reparse-version-protection/persistence"
WORKFLOW = ".github/workflows/reparseversion-persistence-validation.yml"
spec = importlib.util.spec_from_file_location("pg_audit", Path(__file__).with_name("audit-pg-log.py"))
audit = importlib.util.module_from_spec(spec)
spec.loader.exec_module(audit)


def write_json(path, value):
    path.write_bytes((json.dumps(value, indent=2) + "\n").encode())


def source_identity(root):
    def git(*args):
        return subprocess.check_output(["git", *args], cwd=root, stderr=subprocess.DEVNULL).decode().strip()
    commit = git("rev-parse", "HEAD")
    audit.require(len(commit) == 40 and git("show", "-s", "--format=%P", "HEAD") == BASE)
    audit.require(not git("status", "--porcelain", "--untracked-files=all"))
    names = git("diff", "--name-only", BASE, "HEAD").splitlines()
    audit.require(len(names) == 21)
    result = []
    for name in names:
        audit.require(name.startswith(("internal/reparseversion/", DOC + "/")) or name == WORKFLOW)
        audit.require(not name.endswith((".jsonl", ".log", ".exit", ".out")))
        mode, kind, rest = git("ls-tree", "HEAD", "--", name).split(" ", 2)
        blob = rest.split("\t", 1)[0]
        audit.require(mode == "100644" and kind == "blob")
        data = (root / name).read_bytes()
        audit.require(b"\r" not in data and not data.startswith(b"\xef\xbb\xbf"))
        expected = hashlib.sha1(b"blob " + str(len(data)).encode() + b"\0" + data).hexdigest()
        audit.require(blob == expected)
        result.append({"path": name, "blob": blob, "sha256": hashlib.sha256(data).hexdigest()})
    return {"commit": commit, "parent": BASE, "files": result}


def run_gate(root, evidence, execute=subprocess.run, identity=source_identity,
             host=platform.system, machine=platform.machine):
    private, artifact = evidence / "private", evidence / "artifact"
    private.mkdir(mode=0o700, parents=True, exist_ok=False)
    artifact.mkdir(parents=True, exist_ok=True)
    exits, events = {}, None
    summary = {"status": "failed", "code": 2, "exits": exits}

    def command(name, args):
        stdout, stderr = private / (name + ".stdout"), private / (name + ".stderr")
        with stdout.open("wb") as out, stderr.open("wb") as err:
            try:
                code = execute(args, cwd=root, stdout=out, stderr=err, timeout=900, check=False).returncode
            except subprocess.TimeoutExpired:
                code = 124
            except Exception:
                code = 125
        exits[name] = code
        (private / (name + ".exit")).write_bytes((str(code) + "\n").encode())
        return code, stdout.read_bytes()

    try:
        audit.require(host() == "Linux" and machine() in ("x86_64", "amd64"))
        source = identity(root)
        write_json(artifact / "source.json", source)
        code, version = command("version", ["go", "version"])
        if code != 0:
            summary["code"] = code if 0 < code < 256 else 2
            raise ValueError("nonzero version exit")
        audit.require(code == 0 and version.decode("ascii").strip() == audit.VERSION)
        code, stdout = command("test", ["go", "test", "-json", "-tags", "reparseversion_postgres",
                                       "-race", "-count=10", "-shuffle=on", "./internal/reparseversion"])
        error = False
        try:
            expected = json.loads((root / DOC / "expected-tests.json").read_text(encoding="utf-8"))
            counts, events = audit.audit_events(audit.parse_stdout(stdout), expected)
        except Exception:
            error = True
        if code != 0:
            summary["code"] = code if 0 < code < 256 else 2
            raise ValueError("nonzero test exit")
        audit.require(not error)
        summary["counts"] = counts
        for name, args in (("vet", ["go", "vet", "-tags", "reparseversion_postgres", "./internal/reparseversion"]),
                           ("build", ["go", "build", "./internal/reparseversion"])):
            code, _ = command(name, args)
            if code != 0:
                summary["code"] = code if 0 < code < 256 else 2
                raise ValueError("nonzero check exit")
        audit.require(identity(root) == source)
        summary.update(status="passed", code=0, toolchain="go1.26.0 linux/amd64")
    except Exception:
        summary["status"] = "failed"
    finally:
        summary["raw_sha256"] = {path.name: hashlib.sha256(path.read_bytes()).hexdigest()
                                 for path in private.iterdir() if path.is_file()}
        write_json(artifact / "summary.json", summary)
        if events is not None:
            (artifact / "events.jsonl").write_bytes(b"".join((json.dumps(event) + "\n").encode() for event in events))
    return summary["code"]


def main():
    if len(sys.argv) != 2:
        return 2
    try:
        evidence = Path(sys.argv[1]).resolve()
        approved = Path(os.environ["RUNNER_TEMP"]).resolve() / "reparseversion-ci"
        audit.require(evidence == approved)
        result = run_gate(Path(__file__).resolve().parents[4], evidence)
    except Exception:
        result = 2
    print("Validation passed." if result == 0 else "Validation failed; raw diagnostics withheld.")
    return result


if __name__ == "__main__":
    raise SystemExit(main())
