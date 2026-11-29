"""Offline structural checks, not a runtime or permission equivalence claim."""
import hashlib
import json
from pathlib import Path
import subprocess

ROOT = Path(__file__).resolve().parents[2]
BASE = "de5c031724e0b8679d28dd0af5993a30e8b2e900"


def content(name):
    return (ROOT / name).read_text(encoding="utf-8").replace("\r\n", "\n")


def baseline(name):
    return subprocess.check_output(["git", "-C", str(ROOT), "show", BASE + ":" + name]).decode().replace("\r\n", "\n")


def verify():
    subprocess.run(["git", "-C", str(ROOT), "diff", "--exit-code", BASE, "--",
                    "internal/application/access", "internal/mcpserver", "internal/types"], check=True)
    scope = "internal/application/repository/retriever/postgres/lexical_scope.go"
    branch = ('\tif option, enabled := ctx.Value(portalLexicalScalarKey{}).(portalLexicalScalarOption); enabled &&\n'
              '\t\tg.db.Name() == "postgres" {\n'
              '\t\treturn portalLexicalScalarScope(ctx, q, where, vars, params, option.observer)\n\t}\n')
    assert content(scope).count(branch) == 1
    assert content(scope).replace(branch, "") == baseline(scope)
    service = "internal/application/service/portal_mcp.go"
    assert content(service) == baseline(service)
    harness = content("internal/router/portal_lexical_scalar_operator_test.go")
    assert harness.startswith("//go:build portal_lexical_scalar_operator && linux\n")
    assert "input.CompiledBaselineSHA != controlledLexicalScalarBase" in harness
    assert 'input.Env["DB_MAX_OPEN_CONNS"] != "32"' in harness
    assert "unix.ST_RDONLY" in harness
    assert "WithPortalSetProof" not in harness and "FreshPortalFinalReadFacts" not in harness
    assert "WithPortalLexicalScalarTransport" in harness
    assert 'stackMode: "none"' in harness
    assert "driver.Statements = nil" in harness and "driver.Outstanding = nil" in harness
    assert '"limit": 10' in harness and '"mode": "hybrid"' in harness
    binding = content("internal/application/service/portal_lexical_scalar_readonly_binding.go")
    assert binding.startswith("//go:build portal_lexical_scalar_operator\n")
    assert "BindPersonalPublishedSnapshotReads(portal, personal)" in binding
    assert "SHOW default_transaction_read_only" in binding
    helper = content("internal/application/repository/retriever/postgres/portal_lexical_scalar.go")
    assert "os.Getenv" not in helper and "feishu_private_kbs" not in helper
    driver = "internal/router/personal_rank_controlled_sql_driver_test.go"
    assert hashlib.sha256(content(driver).encode()).hexdigest() == (
        "88ec0307339f9bbad9c1e47a0b90f5b5404111236186972afbeea55679fa1817"
    ), "measurement-v2 driver must match the reviewed common source exactly"
    files = [scope,
             "internal/application/repository/retriever/postgres/portal_lexical_scalar.go",
             "internal/router/portal_lexical_scalar_operator_test.go",
             "internal/router/portal_lexical_scalar_summary_test.go",
             "internal/router/portal_lexical_scalar_default_test.go",
             "internal/router/personal_rank_controlled_sql_driver_test.go",
             "internal/application/service/portal_lexical_scalar_readonly_binding.go"]
    return {"compiled_baseline_sha": BASE, "source_default_scalar_transport": False,
            "checks": "offline_only_not_runtime_equivalence",
            "lf_source_sha256": {name: hashlib.sha256(content(name).encode()).hexdigest() for name in files}}


if __name__ == "__main__":
    print(json.dumps(verify(), indent=2))
