"""Audit only the source-only review surface; keep raw evidence outside Git."""
import json
from pathlib import Path
import re
import sys

root = Path(sys.argv[1]).resolve()
scopes = (root / "internal/reparseversion", root / "docs/development/reparse-version-protection/persistence")
files = sorted(path for scope in scopes for path in scope.rglob("*") if path.is_file())
workflow = root / ".github/workflows/reparseversion-persistence-validation.yml"
if workflow.is_file():
    files.append(workflow)
errors = []
for path in files:
    relative = path.relative_to(root).as_posix()
    if path.is_symlink():
        errors.append(relative + ": symlink rejected")
        continue
    if "evidence" in path.relative_to(root).parts or path.suffix in (".jsonl", ".log", ".exit", ".out"):
        errors.append(relative + ": raw evidence")
        continue
    data = path.read_bytes()
    if b"\r" in data or data.startswith(b"\xef\xbb\xbf"):
        errors.append(relative + ": requires LF UTF-8 without BOM")
    text = data.decode("utf-8")
    if re.search(r"(?i)\b[a-z]:[/\\]", text):
        errors.append(relative + ": absolute workstation path")
    if re.search(r"/(?:home|Users)/[A-Za-z0-9._-]+", text):
        errors.append(relative + ": user directory path")
    if re.search(r"(?m)^\s*POSTGRES_PASSWORD:\s*(?!\$\{\{)[^\s]", text):
        errors.append(relative + ": credential literal")
    if re.search(r'"Time"\s*:\s*"', text):
        errors.append(relative + ": raw local timestamp")
if errors:
    print(json.dumps({"errors": errors}, indent=2))
    raise SystemExit(1)
print(json.dumps({"source_files": len(files), "raw_evidence": 0, "workstation_paths": 0, "credential_literals": 0}))
