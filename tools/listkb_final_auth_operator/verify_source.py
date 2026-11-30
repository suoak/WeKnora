"""Exact de5 production source, J binding/driver and three SID overlays; static only."""
import hashlib
import json
from pathlib import Path
import re
import subprocess

ROOT = Path(__file__).resolve().parents[2]
PACKET = Path(__file__).resolve().parent
EXPECTED = json.loads((PACKET / "source-inputs.json").read_text(encoding="utf-8"))
BASE = EXPECTED["base_sha"]


def lf(path):
    return path.read_bytes().replace(b"\r\n", b"\n")


def digest(path):
    return hashlib.sha256(lf(path)).hexdigest()


def main():
    allowed = set(EXPECTED["operator_sources"]) | {"tools/listkb_final_auth_operator/source-inputs.json"}
    changed = set(subprocess.check_output(["git", "-C", str(ROOT), "diff", "--name-only", BASE]).decode().splitlines())
    assert changed <= allowed, "unreviewed source changes: " + repr(sorted(changed - allowed))
    for name, sha in EXPECTED["operator_sources"].items():
        assert digest(ROOT / name) == sha, "operator source differs from frozen local review: " + name
    for name, facts in EXPECTED["overlays"].items():
        assert digest(ROOT / name) == facts["original_lf_sha256"]
        assert digest(PACKET / "overlay" / (Path(name).name + ".overlay")) == facts["overlay_lf_sha256"]
    for name, facts in EXPECTED["behavior"].items():
        assert digest(PACKET / "testdata/behavior" / name) == facts["lf_sha256"]
    binder = (ROOT / "internal/application/service/portal_final_auth_readonly_binding.go").read_text(encoding="utf-8")
    binder = binder.replace("portal_final_auth_operator", "portal_parallelism_operator")
    assert hashlib.sha256(binder.encode()).hexdigest() == EXPECTED["J_templates"]["internal/application/service/portal_parallelism_readonly_binding.go"]
    driver = "internal/router/personal_rank_controlled_sql_driver_test.go"
    assert digest(ROOT / driver) == EXPECTED["J_templates"][driver]
    harness = (ROOT / "internal/router/listkb_final_auth_operator_test.go").read_text(encoding="utf-8")
    assert harness.startswith("//go:build portal_final_auth_operator && linux\n")
    assert harness.count("listKBFinalAuthDispatch(engine, request)") == 1
    assert "RegisterPersonalMCPRoutes(engine, personal," in harness
    assert "engine.ContextWithFallback = true" in harness and "unix.ST_RDONLY" in harness
    assert 'stackMode: "none"' in harness and "gormlog.Silent" in harness
    assert "BindReadOnlyPublishedSnapshotReads" in harness and "ReleaseTimeout" in harness
    for forbidden in ["WithPrincipal", "WithCaller", "WithPortalSetProof", "WithPortalBatchParallelism", "WithPortalLexicalScalarTransport", "FreshPortalFinalReadFacts", "StartService(", ".Embed(", '"search_knowledge"', '"initialize"']:
        assert forbidden not in harness, "extra behavior in live operator: " + forbidden
    helper = (ROOT / "internal/router/listkb_final_auth_summary_test.go").read_text(encoding="utf-8")
    overlay = (PACKET / "overlay/portal_candidate_identity.go.overlay").read_text(encoding="utf-8")
    stages = re.findall(r'"([A-Z_]+)"', overlay.split("var phase3FinalStageNames =", 1)[1].split("\n", 1)[0])
    causes = re.findall(r'"([A-Z_]+)"', overlay.split("var phase3FinalCauseNames =", 1)[1].split("\n", 1)[0])
    for variable, values in [("stages", stages), ("causes", causes)]:
        found = re.search(variable + r' := strings.Fields\("([^"\n]+)"\)', helper)
        assert found and found.group(1).split() == values
    assert len(stages) == 36 and len(causes) == 10
    workflow = ".github/workflows/personal-rank-comparison.yml"
    modified_workflows = subprocess.check_output(["git", "-C", str(ROOT), "diff", "--name-only", BASE, "--", ".github/workflows"]).decode().splitlines()
    assert modified_workflows == [workflow]
    print(json.dumps({"compiled_baseline_sha": BASE, "production_default_sources_unchanged": True,
                      "test_only_registered_workflow_override": True, "workflow_unchanged": False,
                      "live_operator_executed": False, "source_sha": subprocess.check_output(["git", "-C", str(ROOT), "rev-parse", "HEAD"]).decode().strip(),
                      "scope_selector_override": False, "diagnostic_schema_max_keys": 360,
                      "operator_sources_lf_sha256": EXPECTED["operator_sources"],
                      "SID_exact_raw_and_lf_sources": EXPECTED["overlays"]}, indent=2))


if __name__ == "__main__":
    main()
