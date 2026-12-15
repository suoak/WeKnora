"""Bind the two model IDs on the isolated Space A builtin smart-reasoning fixture.

Root-authorized fixture step for missing test configuration: via the verified
isolated fixture API (real authentication, real API), switch the subject actor
to isolated tenant A, GET the current builtin-smart-reasoning agent, then PUT
the exact same agent payload with ONLY config.model_id and
config.rerank_model_id set to the pinned Space A seeded models. Every other
config field, agent id, tenant, tools, scope, memberships, models, keys and
global/provider configuration remain untouched. No credentials are written to
the receipt.
"""

from __future__ import annotations

import argparse
import copy
import hashlib
import json
from pathlib import Path
import sys

SCRIPT_DIR = Path(__file__).resolve().parent
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))

from cross_workspace_live_common import connect, utc_now_iso  # noqa: E402

AGENT_ID = "builtin-smart-reasoning"
TARGET_TENANT = 10001
TARGET_CHAT_MODEL_ID = "8ed4f860-c38e-43e9-b106-06bf81d31d18"
TARGET_RERANK_MODEL_ID = "566ffbfd-b888-4d59-a868-2e691002c45d"
EXPECTED_APP_IMAGE_ID = "sha256:f8325610bda19a3731d553699927b6652c1689d3a603a79fa347d5db22e12aa0"


def canonical_sha256(value: object) -> str:
    encoded = json.dumps(value, sort_keys=True, separators=(",", ":"), ensure_ascii=False).encode("utf-8")
    return hashlib.sha256(encoded).hexdigest()


def import_root_helpers(repo_root: Path):
    root_ci = str((repo_root / "scripts" / "ci").resolve())
    if root_ci not in sys.path:
        sys.path.insert(0, root_ci)
    from web_workspace_http_fixtures import FixtureActor, open_verified_fixture_api  # type: ignore

    return FixtureActor, open_verified_fixture_api


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--manifest", type=Path, required=True)
    parser.add_argument("--root-repo", type=Path, default=Path(r"E:/AIData/orca/WeKnora/跨空间回答"))
    parser.add_argument("--output", type=Path, required=True)
    args = parser.parse_args()

    manifest = json.loads(args.manifest.read_text(encoding="utf-8"))
    FixtureActor, open_verified_fixture_api = import_root_helpers(args.root_repo)
    receipt = {
        "schema_version": "cross-workspace-browser-agent-model-binding.v1",
        "status": "FAIL",
        "started_at": utc_now_iso(),
        "source_sha": manifest.get("source_sha"),
        "frontend_source_sha": manifest.get("frontend_source_sha"),
        "project": manifest.get("project"),
        "tenant_id": TARGET_TENANT,
        "agent_id": AGENT_ID,
        "authorization": "Root msg_c8e3c753cdd6 / msg_3c9a3e913e01: bind only isolated A builtin-smart-reasoning model_id + rerank_model_id via real API",
        "target_fields": {
            "config.model_id": TARGET_CHAT_MODEL_ID,
            "config.rerank_model_id": TARGET_RERANK_MODEL_ID,
        },
        "http_exchanges": [],
        "actual_http": [],
    }
    try:
        with open_verified_fixture_api(manifest) as api:
            with connect() as remote:
                with remote.open_sftp() as sftp, sftp.file(manifest["remote_dir"] + "/root-fixture-private.json") as handle:
                    state = json.loads(handle.read())
            if state.get("source_sha") != manifest.get("source_sha"):
                raise ValueError("Fixture source_sha mismatch")
            original = FixtureActor(**state["actors"]["subject"])
            actor = api.login(original.email, original.password)
            receipt["http_exchanges"].append({"method": "POST", "path": "/api/v1/auth/login", "status": 200})
            if int(actor.tenant_id) != TARGET_TENANT:
                api.switch(actor, TARGET_TENANT)
                receipt["http_exchanges"].append({"method": "POST", "path": "/api/v1/auth/switch-tenant", "status": 200})
            if int(actor.tenant_id) != TARGET_TENANT:
                raise ValueError("Subject actor did not land in isolated tenant A")

            memberships_before = api.request("GET", "/api/v1/auth/me", actor=actor)["data"].get("memberships")
            receipt["http_exchanges"].append({"method": "GET", "path": "/api/v1/auth/me", "status": 200})

            before_resp = api.request("GET", f"/api/v1/agents/{AGENT_ID}", actor=actor)
            receipt["http_exchanges"].append({"method": "GET", "path": f"/api/v1/agents/{AGENT_ID}", "status": 200})
            before = before_resp["data"]
            if before.get("id") != AGENT_ID or int(before.get("tenant_id") or 0) != TARGET_TENANT:
                raise ValueError("Unexpected builtin agent identity/tenant")
            before_config = copy.deepcopy(before.get("config") or {})
            receipt["before"] = {
                "agent_id": before.get("id"),
                "tenant_id": before.get("tenant_id"),
                "name": before.get("name"),
                "is_builtin": before.get("is_builtin"),
                "config_keys_count": len(before_config),
                "config_sha256": canonical_sha256(before_config),
                "model_id": before_config.get("model_id"),
                "rerank_model_id": before_config.get("rerank_model_id"),
                "agent_mode": before_config.get("agent_mode"),
                "agent_type": before_config.get("agent_type"),
                "kb_selection_mode": before_config.get("kb_selection_mode"),
                "allowed_tools": before_config.get("allowed_tools"),
                "knowledge_bases": before_config.get("knowledge_bases"),
            }
            current_model = (before_config.get("model_id") or "").strip()
            current_rerank = (before_config.get("rerank_model_id") or "").strip()
            if (current_model, current_rerank) not in (("", ""), (TARGET_CHAT_MODEL_ID, TARGET_RERANK_MODEL_ID)):
                raise ValueError("Refusing to overwrite unexpected existing model bindings on builtin agent")

            if (current_model, current_rerank) == (TARGET_CHAT_MODEL_ID, TARGET_RERANK_MODEL_ID):
                receipt["mutation_performed"] = False
                after = before
                put_status = None
            else:
                desired_config = copy.deepcopy(before_config)
                desired_config["model_id"] = TARGET_CHAT_MODEL_ID
                desired_config["rerank_model_id"] = TARGET_RERANK_MODEL_ID
                payload = {
                    "name": before.get("name") or "",
                    "description": before.get("description") or "",
                    "config": desired_config,
                }
                put_resp = api.request("PUT", f"/api/v1/agents/{AGENT_ID}", payload, actor=actor)
                put_status = 200
                receipt["http_exchanges"].append({"method": "PUT", "path": f"/api/v1/agents/{AGENT_ID}", "status": put_status})
                receipt["mutation_performed"] = True
                after_resp = api.request("GET", f"/api/v1/agents/{AGENT_ID}", actor=actor)
                receipt["http_exchanges"].append({"method": "GET", "path": f"/api/v1/agents/{AGENT_ID}", "status": 200})
                after = after_resp["data"]
                if not put_resp.get("success") or not after_resp.get("success"):
                    raise ValueError("Agent update response was not successful")

            after_config = copy.deepcopy(after.get("config") or {})
            receipt["after"] = {
                "agent_id": after.get("id"),
                "tenant_id": after.get("tenant_id"),
                "name": after.get("name"),
                "is_builtin": after.get("is_builtin"),
                "config_keys_count": len(after_config),
                "config_sha256": canonical_sha256(after_config),
                "model_id": after_config.get("model_id"),
                "rerank_model_id": after_config.get("rerank_model_id"),
                "agent_mode": after_config.get("agent_mode"),
                "agent_type": after_config.get("agent_type"),
                "kb_selection_mode": after_config.get("kb_selection_mode"),
                "allowed_tools": after_config.get("allowed_tools"),
                "knowledge_bases": after_config.get("knowledge_bases"),
            }

            # Verify every field other than the two authorized model IDs matches
            # the exact pre-edit copy. `changed_config_fields` reports actual
            # before->after differences for the mutated case, or is empty when
            # this run was a read-only verification of an existing binding.
            expected_config = copy.deepcopy(before_config)
            expected_config["model_id"] = TARGET_CHAT_MODEL_ID
            expected_config["rerank_model_id"] = TARGET_RERANK_MODEL_ID
            unexpected_config_diff = sorted(
                key for key in set(expected_config) | set(after_config)
                if expected_config.get(key) != after_config.get(key)
            )
            actual_before_after_diff = sorted(
                key for key in set(before_config) | set(after_config)
                if before_config.get(key) != after_config.get(key)
            )
            all_keys = sorted(set(expected_config) | set(after_config))
            receipt["other_config_fields_compared"] = len(all_keys)
            receipt["unexpected_config_diff_fields"] = unexpected_config_diff
            receipt["changed_config_fields"] = actual_before_after_diff
            receipt["already_bound_read_only_verification"] = not receipt["mutation_performed"]
            receipt["identity_preserved"] = (
                after.get("id") == before.get("id")
                and after.get("is_builtin") == before.get("is_builtin")
                and int(after.get("tenant_id") or 0) == int(before.get("tenant_id") or 0)
                and after_config.get("agent_mode") == before_config.get("agent_mode")
                and after_config.get("agent_type") == before_config.get("agent_type")
                and after_config.get("kb_selection_mode") == before_config.get("kb_selection_mode")
                and after_config.get("allowed_tools") == before_config.get("allowed_tools")
                and after_config.get("knowledge_bases") == before_config.get("knowledge_bases")
            )
            if unexpected_config_diff:
                raise ValueError(f"Unexpected config diff after binding: {unexpected_config_diff}")
            if receipt["mutation_performed"] and actual_before_after_diff != ["model_id", "rerank_model_id"]:
                raise ValueError(f"Unexpected mutated config keys: {actual_before_after_diff}")
            if not receipt["identity_preserved"]:
                raise ValueError("Agent identity/scope/tools changed unexpectedly")
            if after_config.get("model_id") != TARGET_CHAT_MODEL_ID or after_config.get("rerank_model_id") != TARGET_RERANK_MODEL_ID:
                raise ValueError("Target model bindings not present after update")

            memberships_after = api.request("GET", "/api/v1/auth/me", actor=actor)["data"].get("memberships")
            receipt["http_exchanges"].append({"method": "GET", "path": "/api/v1/auth/me", "status": 200})
            receipt["memberships_unchanged"] = memberships_before == memberships_after
            if not receipt["memberships_unchanged"]:
                raise ValueError("Memberships changed during fixture binding")
            receipt["actual_http"] = list(receipt["http_exchanges"])
            receipt["status"] = "PASS"
    except Exception as exc:  # noqa: BLE001
        receipt["error"] = f"{type(exc).__name__}: {exc}"[:800]
    receipt["finished_at"] = utc_now_iso()
    args.output.parent.mkdir(parents=True, exist_ok=True)
    args.output.write_text(json.dumps(receipt, indent=2, ensure_ascii=False) + "\n", encoding="utf-8")
    safe_summary = {
        "status": receipt["status"],
        "mutation_performed": receipt.get("mutation_performed"),
        "changed_config_fields": receipt.get("changed_config_fields"),
        "before_model_id": (receipt.get("before") or {}).get("model_id"),
        "after_model_id": (receipt.get("after") or {}).get("model_id"),
        "after_rerank_model_id": (receipt.get("after") or {}).get("rerank_model_id"),
        "http_exchanges": receipt["http_exchanges"],
        "error": receipt.get("error"),
    }
    print(json.dumps(safe_summary, ensure_ascii=False))
    return 0 if receipt["status"] == "PASS" else 1


if __name__ == "__main__":
    raise SystemExit(main())
