"""Offline exact-base/source guard. Independent workflow addition is explicitly allowed/reported."""
import hashlib
import json
from pathlib import Path
import re
import subprocess

ROOT = Path(__file__).resolve().parents[2]
EXPECTED = json.loads(Path(__file__).with_name("expected.json").read_text(encoding="utf-8"))
BASE = EXPECTED["base_sha"]


def git(*args):
    return subprocess.check_output(["git", "-C", str(ROOT), *args])


def text(name):
    return (ROOT / name).read_text(encoding="utf-8").replace("\r\n", "\n")


def original(name):
    return git("show", BASE + ":" + name).decode("utf-8").replace("\r\n", "\n")


a = "internal/mcpserver/personal.go"
b = "internal/mcpserver/personal_content.go"
restored = text(a).replace("\tcancellations      *personalCancelRegistry\n", "")
restored = restored.replace("\ts.cancellations = newPersonalCancelRegistry(func() int {\n"
                            "\t\treturn s.admission.global + s.protocol.global + cap(s.writeSlots)\n\t})\n", "")
restored = restored.replace("s.handler = s.newCancellationTransport(m)",
                            "s.handler = server.NewStreamableHTTPServer(m, server.WithStateLess(true))")
assert restored == original(a), "existing auth/admission/final output loop changed"
assert text(b).replace("s.externalHandler = s.newCancellationTransport(m)",
                       "s.externalHandler = server.NewStreamableHTTPServer(m, server.WithStateLess(true))") == original(b)
control = "internal/mcpserver/personal_transport_matrix_probe_test.go"
assert hashlib.sha256(text(control).encode()).hexdigest() == EXPECTED["original_control_sha256"]
rank_workflow = ".github/workflows/personal-rank-comparison.yml"
assert text(rank_workflow) == original(rank_workflow), "existing rank workflow must remain exact base"
allowed = {a, b, control, ".github/workflows/personal-cancel-isolation.yml"}
allowed.update("internal/mcpserver/" + n for n in [
    "personal_cancel_id.go", "personal_cancel_registry.go", "personal_cancel_transport.go",
    "personal_cancel_registry_test.go", "personal_cancel_session_test.go", "personal_cancel_transport_test.go"])
allowed.update("tools/personal_cancel_isolation/" + n for n in [
    "expected.json", "test_verify_tests.py", "verify_source.py", "verify_tests.py", "README.md"])
changed = set(git("diff", "--name-only", BASE).decode().splitlines())
assert changed <= allowed, "unreviewed production/dependency/config/workflow change: " + repr(sorted(changed - allowed))
roots = []
for name in EXPECTED["selected_test_files"]:
    roots += re.findall(r"^func (Test\w+)\(", text("internal/mcpserver/" + name), re.M)
assert sorted(roots) == EXPECTED["root_tests"]
assert len(roots) == len(set(roots))
print(json.dumps({"source_sha": git("rev-parse", "HEAD").decode().strip(), "base_sha": BASE,
                  "rank_workflow_matches_exact_base": True, "new_cancellation_workflow_allowlisted": True,
                  "existing_public_auth_and_output_loops_recovered_exactly": True,
                  "go_mod_sum_config_service_repository_usage_timeout_protocol_unchanged": True,
                  "original_control_sha256": EXPECTED["original_control_sha256"],
                  "selected_root_tests": len(roots), "source_sha256": {
                      name: hashlib.sha256(text(name).encode()).hexdigest()
                      for name in sorted(allowed | {rank_workflow}) if (ROOT / name).is_file()}}, indent=2))
