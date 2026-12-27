"""Local non-race payload smoke; never reports Linux/race validation."""
import argparse
import json
import os
from pathlib import Path
import subprocess
import tempfile

import verify_ci as verifier


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--go", type=Path, required=True)
    parser.add_argument("--evidence", type=Path, required=True)
    args = parser.parse_args()
    verifier.clean_directory(args.evidence)
    env = dict(os.environ, GOTOOLCHAIN="local", GOPROXY="off", GOWORK="off", GOFLAGS="-buildvcs=false")
    manifest = Path(__file__).resolve().parent / "manifest.json"
    results = []
    with tempfile.TemporaryDirectory(prefix="validation-proof-smoke-") as temp:
        for commit in verifier.TARGETS:
            source = Path(temp).resolve() / commit
            source.mkdir()
            proof = verifier.materialize(manifest, commit, source)
            evidence = args.evidence / commit
            evidence.mkdir()
            verifier.preflight(source, commit, evidence)
            (evidence / "source.json").write_text(json.dumps(proof, sort_keys=True) + "\n", encoding="utf-8")
            item = {"label": commit, "linux_race": "NOT_RUN"}
            for name, command in (
                ("test", ["test", "-json", "-count=10", "-shuffle=on", "./internal/reparseversion"]),
                ("vet", ["vet", "./internal/reparseversion"]),
                ("build", ["build", "./internal/reparseversion"]),
            ):
                run = subprocess.run([str(args.go), *command], cwd=str(source), env=env,
                                     stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
                (evidence / (name + ".log")).write_bytes(run.stdout)
                (evidence / (name + ".exit")).write_text(str(run.returncode) + "\n", encoding="ascii")
                verifier.require(run.returncode == 0, "local payload smoke failed: " + name)
                item[name] = "PASS"
                if name == "test":
                    audit = verifier.audit(manifest, commit, evidence / "test.log")
                    (evidence / "named-audit.json").write_text(json.dumps(audit, sort_keys=True) + "\n", encoding="utf-8")
                    item["audit"] = audit
            verifier.require(verifier.source_check(source, commit) == proof, "test modified source/modules")
            results.append(item)
    print(json.dumps(results, indent=2))


if __name__ == "__main__":
    main()
