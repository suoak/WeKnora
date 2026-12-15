"""Seed isolated cross-workspace QA model bindings via real authenticated HTTP APIs.

Invariants:
- Target host/container provenance is verified through Root's
  `web_workspace_http_fixtures.open_verified_fixture_api` before any mutation.
- Source DB (`feishu_reliability_main_retry1_20261211`) access is strictly
  `BEGIN READ ONLY` on the pinned remote host only.
- Source `SYSTEM_AES_KEY` and decrypted model `api_key` values stay strictly
  inside remote host memory, never copied into the target container env, local
  files, CLI args, logs, or receipts.
- Model bindings respect workspace ownership separation:
  - Space A: seeded by Subject owner (`tx-deepseek-v4-1-flash`, `text-embedding-v4` 1024d)
  - Space B: seeded by Admin owner (`tx-deepseek-v4-1-flash`, `text-embedding-v4` 1024d)
  - Space C: seeded by Admin owner (`tx-deepseek-v4-1-flash`, `text-embedding-3-small` 1536d)
  - Space D: seeded by Admin owner (`tx-deepseek-v4-1-flash`, `text-embedding-v4` 1024d)
- Runs at most 6 short synthetic `/api/v1/models/{id}/debug` probes total (zero
  knowledge QA or corpus ingestion).
"""

from __future__ import annotations

import argparse
import dataclasses
import datetime
import json
from pathlib import Path
import re
import shlex
import sys
import urllib.parse

DEFAULT_SOURCE_APP_CONTAINER = "knowhub-asset-p0-app-301a0aa1bb35"
DEFAULT_SOURCE_PG_CONTAINER = "knowhub-feishu-v2-d6e99d894d3a-postgres-1"
DEFAULT_SOURCE_DB = "feishu_reliability_main_retry1_20261211"
DEFAULT_EXPECTED_IMAGE_ID = (
    "sha256:f8325610bda19a3731d553699927b6652c1689d3a603a79fa347d5db22e12aa0"
)
DEFAULT_GATEWAY_BASE_URL = "https://uniapi.ruijie.com.cn/v1"
MAX_SYNTHETIC_PROBES = 6

FORBIDDEN_RECEIPT_KEYS = {
    "api_key",
    "app_secret",
    "password",
    "token",
    "refresh_token",
    "system_aes_key",
    "authorization",
    "extra_config",
    "custom_headers",
    "raw_response",
    "vectors",
}


def utc_now_iso() -> str:
    return datetime.datetime.now(datetime.timezone.utc).isoformat()


def _resolve_repo_root(explicit_root: Path | None) -> Path:
    local_root = Path(__file__).resolve().parents[2]
    candidates = [explicit_root] if explicit_root is not None else [local_root]
    for candidate in candidates:
        resolved = candidate.resolve()
        if (resolved / "scripts" / "ci" / "web_workspace_http_fixtures.py").is_file():
            return resolved
    raise FileNotFoundError(
        "Unable to locate scripts/ci/web_workspace_http_fixtures.py; pass --repo-root <path-to-Root>"
    )


def _import_root_helpers(repo_root: Path):
    root_ci = str((repo_root / "scripts" / "ci").resolve())
    local_ci = str(Path(__file__).resolve().parent)
    for path_item in (local_ci, root_ci):
        if path_item not in sys.path:
            sys.path.insert(0, path_item)
    from office_test_remote import connect  # type: ignore
    from web_workspace_http_fixtures import (  # type: ignore
        FixtureActor,
        FixtureHTTPError,
        FourSpaceFixture,
        open_verified_fixture_api,
    )

    return connect, FixtureActor, FixtureHTTPError, FourSpaceFixture, open_verified_fixture_api


def _sanitize_base_url(raw_url: str) -> str:
    if not raw_url:
        return ""
    parsed = urllib.parse.urlsplit(raw_url.strip())
    if not parsed.scheme or not parsed.hostname:
        return "<invalid-url>"
    port = f":{parsed.port}" if parsed.port else ""
    path = parsed.path.rstrip("/")
    return f"{parsed.scheme}://{parsed.hostname}{port}{path}"


def _assert_no_secrets_recursive(obj, forbidden_values: tuple[str, ...]) -> None:
    if isinstance(obj, dict):
        for k, v in obj.items():
            if str(k).lower() in FORBIDDEN_RECEIPT_KEYS:
                raise AssertionError(f"Forbidden key leaked into receipt: {k!r}")
            _assert_no_secrets_recursive(v, forbidden_values)
    elif isinstance(obj, list):
        for item in obj:
            _assert_no_secrets_recursive(item, forbidden_values)
    elif isinstance(obj, str):
        lower = obj.lower()
        if "enc:v1:" in lower or "bearer " in lower:
            raise AssertionError("Sensitive token/ciphertext marker leaked into receipt")
        for secret in forbidden_values:
            if secret and len(secret) >= 6 and secret in obj:
                raise AssertionError("Actor secret leaked into receipt")


def _ensure_authenticated_actor(api, actor, fixture_http_error, expected_tenant: int | None = None) -> tuple[object, bool]:
    refreshed = False
    try:
        api.request("GET", "/api/v1/auth/me", actor=actor)
    except fixture_http_error as err:
        if err.status != 401:
            raise
        fresh = api.login(actor.email, actor.password)
        actor = dataclasses.replace(
            actor,
            token=fresh.token,
            refresh_token=fresh.refresh_token,
            tenant_id=fresh.tenant_id,
        )
        refreshed = True
    if expected_tenant is not None and int(actor.tenant_id) != int(expected_tenant):
        api.switch(actor, int(expected_tenant))
        refreshed = True
    return actor, refreshed


def _build_seed_plan(spaces: dict[str, int], *, include_rerank: bool) -> list[dict]:
    plan: list[dict] = []
    specs = [
        ("A", "subject", "tx-deepseek-v4-1-flash", "KnowledgeQA", 0, "chat"),
        ("A", "subject", "text-embedding-v4", "Embedding", 1024, "embedding_compatible"),
        ("B", "admin", "tx-deepseek-v4-1-flash", "KnowledgeQA", 0, "chat"),
        ("B", "admin", "text-embedding-v4", "Embedding", 1024, "embedding_compatible"),
        ("C", "admin", "tx-deepseek-v4-1-flash", "KnowledgeQA", 0, "chat"),
        ("C", "admin", "text-embedding-3-small", "Embedding", 1536, "embedding_incompatible"),
        ("D", "admin", "tx-deepseek-v4-1-flash", "KnowledgeQA", 0, "chat"),
        ("D", "admin", "text-embedding-v4", "Embedding", 1024, "embedding_compatible"),
    ]
    if include_rerank:
        for space, owner in (("A", "subject"), ("B", "admin"), ("C", "admin"), ("D", "admin")):
            specs.append((space, owner, "qwen3-rerank", "Rerank", 0, "rerank"))

    for space, owner, model_name, model_type, dimension, role in specs:
        dim_suffix = f" ({dimension}d)" if dimension > 0 else ""
        plan.append(
            {
                "space": space,
                "tenant_id": int(spaces[space]),
                "owner_role": owner,
                "role": role,
                "name": model_name,
                "display_name": f"QA Space {space} {model_type} ({model_name})",
                "description": (
                    f"Cross-workspace isolated QA {model_type} binding for space {space}{dim_suffix}"
                ),
                "type": model_type,
                "source": "remote",
                "provider": "generic",
                "base_url": DEFAULT_GATEWAY_BASE_URL,
                "interface_type": "",
                "dimension": dimension,
            }
        )
    return plan


REMOTE_SEED_SCRIPT = r"""
import base64
import hashlib
import json
import os
import socket
import subprocess
import sys
import urllib.error
import urllib.parse
import urllib.request
import uuid

from cryptography.hazmat.primitives.ciphers.aead import AESGCM

assert socket.gethostname() == "aqyfzx10", "unexpected remote host"
assert os.geteuid() == 1000, "unexpected remote uid"

payload = json.load(sys.stdin)
app_port = int(payload["app_port"])
target_container = payload["target_app_container"]
source_app_container = payload["source_app_container"]
source_pg_container = payload["source_pg_container"]
source_db = payload["source_db"]
expected_project = payload["expected_project"]
expected_image_id = payload.get("expected_image_id") or ""
space_tokens = payload["space_tokens"]
plan = payload["bindings"]
dry_run = bool(payload.get("dry_run", False))
max_probes = int(payload.get("max_probes", 5))
if max_probes < 0 or max_probes > 6:
    raise ValueError("max_probes must be between 0 and 6")

# 1. Verify target container provenance and fresh 32-byte SYSTEM_AES_KEY.
tgt_inspect = json.loads(subprocess.check_output(["docker", "inspect", target_container], text=True))[0]
tgt_labels = tgt_inspect["Config"].get("Labels") or {}
assert tgt_labels.get("knowhub.task") == "cross-workspace-qa"
assert tgt_labels.get("com.docker.compose.project") == expected_project
assert tgt_inspect["State"]["Running"] is True
assert tgt_inspect["State"].get("Health", {}).get("Status") == "healthy"
if expected_image_id:
    assert tgt_inspect["Image"] == expected_image_id, "target image ID mismatch"

tgt_aes_key = ""
for item in tgt_inspect["Config"].get("Env") or []:
    if item.startswith("SYSTEM_AES_KEY="):
        tgt_aes_key = item.split("=", 1)[1]
        break
assert len(tgt_aes_key.encode("utf-8")) == 32, "target SYSTEM_AES_KEY must be 32 bytes"

# 2. Extract source SYSTEM_AES_KEY in remote memory only; never copy or log it.
src_inspect = json.loads(subprocess.check_output(["docker", "inspect", source_app_container], text=True))[0]
src_aes_key = ""
for item in src_inspect["Config"].get("Env") or []:
    if item.startswith("SYSTEM_AES_KEY="):
        src_aes_key = item.split("=", 1)[1]
        break
src_aes_bytes = src_aes_key.encode("utf-8")
assert len(src_aes_bytes) == 32, "source SYSTEM_AES_KEY must be 32 bytes"
assert src_aes_key != tgt_aes_key, "target stack must use its own fresh SYSTEM_AES_KEY"
del tgt_aes_key

# 3. Read-only query against authorized source DB to fetch encrypted gateway model row(s).
sql = (
    "BEGIN READ ONLY;\n"
    "SELECT COALESCE(json_agg(t)::jsonb, '[]'::jsonb)::text FROM (\n"
    "  SELECT id, name, type, parameters->>'base_url' AS base_url, parameters->>'api_key' AS api_key\n"
    "  FROM models\n"
    "  WHERE deleted_at IS NULL\n"
    "    AND parameters->>'base_url' LIKE 'https://uniapi.ruijie.com.cn%'\n"
    "    AND COALESCE(parameters->>'api_key', '') LIKE 'enc:v1:%'\n"
    "  ORDER BY created_at DESC\n"
    ") t;\n"
    "COMMIT;\n"
)
pg_out = subprocess.check_output(
    [
        "docker", "exec", "-i", source_pg_container,
        "psql", "-X", "-U", "postgres", "-d", source_db,
        "-qAt", "-v", "ON_ERROR_STOP=1",
    ],
    input=sql,
    text=True,
)
json_lines = [line.strip() for line in pg_out.splitlines() if line.strip().startswith("[")]
if not json_lines:
    raise RuntimeError("No encrypted gateway model rows returned from source DB")
src_rows = json.loads(json_lines[-1])
if not src_rows:
    raise RuntimeError("Source DB returned zero enc:v1 gateway rows")

def decrypt_enc_v1(enc_val: str, key_bytes: bytes) -> str:
    if not enc_val.startswith("enc:v1:"):
        raise ValueError("Expected enc:v1: ciphertext prefix")
    body = enc_val[len("enc:v1:"):]
    pad = "=" * (-len(body) % 4)
    raw = base64.urlsafe_b64decode(body + pad)
    if len(raw) < 12:
        raise ValueError("Invalid enc:v1 payload: too short")
    nonce, ct = raw[:12], raw[12:]
    return AESGCM(key_bytes).decrypt(nonce, ct, None).decode("utf-8")

decrypted_by_model = {}
source_metadata = []
for row in src_rows:
    plain_key = decrypt_enc_v1(row["api_key"], src_aes_bytes)
    if not plain_key:
        continue
    decrypted_by_model.setdefault(row["name"], plain_key)
    source_metadata.append({
        "source_model_id": row["id"],
        "name": row["name"],
        "type": row["type"],
        "key_fingerprint": hashlib.sha256(plain_key.encode("utf-8")).hexdigest()[:12],
    })
del src_aes_bytes
del src_aes_key

gateway_fallback_key = (
    decrypted_by_model.get("tx-deepseek-v4-1-flash")
    or decrypted_by_model.get("text-embedding-v4")
    or next(iter(decrypted_by_model.values()), "")
)
if not gateway_fallback_key:
    raise RuntimeError("No usable gateway API key decrypted from source DB")

def sanitize_base_url(raw_url: str) -> str:
    parsed = urllib.parse.urlsplit((raw_url or "").strip())
    if not parsed.scheme or not parsed.hostname:
        return ""
    port = f":{parsed.port}" if parsed.port else ""
    return f"{parsed.scheme}://{parsed.hostname}{port}{parsed.path.rstrip('/')}"

def sanitize_model(raw_model: dict) -> dict:
    params = raw_model.get("parameters") or {}
    emb = params.get("embedding_parameters") or {}
    return {
        "id": str(raw_model.get("id", "")),
        "tenant_id": int(raw_model.get("tenant_id") or 0),
        "name": str(raw_model.get("name", "")),
        "display_name": str(raw_model.get("display_name", "")),
        "type": str(raw_model.get("type", "")),
        "source": str(raw_model.get("source", "")),
        "status": str(raw_model.get("status", "")),
        "is_builtin": bool(raw_model.get("is_builtin", False)),
        "provider": str(params.get("provider", "")),
        "interface_type": str(params.get("interface_type", "")),
        "base_url": sanitize_base_url(str(params.get("base_url", ""))),
        "dimension": int(emb.get("dimension") or 0),
        "created_at": str(raw_model.get("created_at", "")),
    }

opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
base_api = f"http://127.0.0.1:{app_port}/api/v1"

def api_json(method: str, path: str, space: str, body=None, expected=(200, 201)):
    auth = space_tokens[space]
    headers = {
        "Accept": "application/json",
        "Authorization": "Bearer " + auth["token"],
        "X-Tenant-ID": str(auth["tenant_id"]),
    }
    data = None
    if body is not None:
        data = json.dumps(body).encode("utf-8")
        headers["Content-Type"] = "application/json"
    req = urllib.request.Request(base_api + path, data=data, headers=headers, method=method)
    try:
        with opener.open(req, timeout=45) as resp:
            status = resp.status
            raw = resp.read()
    except urllib.error.HTTPError as err:
        status = err.code
        raw = err.read()
    if status not in expected:
        raise RuntimeError(f"HTTP {method} {path} for space {space} failed with status {status}")
    return json.loads(raw) if raw else {}

def api_multipart_debug(model_id: str, space: str, fields: dict):
    auth = space_tokens[space]
    boundary = "----WeKnoraSeedProbe" + uuid.uuid4().hex
    chunks = []
    for k, v in fields.items():
        chunks.append(f"--{boundary}\r\n".encode("utf-8"))
        chunks.append(f'Content-Disposition: form-data; name="{k}"\r\n\r\n'.encode("utf-8"))
        chunks.append(f"{v}\r\n".encode("utf-8"))
    chunks.append(f"--{boundary}--\r\n".encode("utf-8"))
    body = b"".join(chunks)
    headers = {
        "Accept": "application/json",
        "Authorization": "Bearer " + auth["token"],
        "X-Tenant-ID": str(auth["tenant_id"]),
        "Content-Type": f"multipart/form-data; boundary={boundary}",
    }
    req = urllib.request.Request(base_api + f"/models/{model_id}/debug", data=body, headers=headers, method="POST")
    try:
        with opener.open(req, timeout=60) as resp:
            status = resp.status
            raw = resp.read()
    except urllib.error.HTTPError as err:
        status = err.code
        raw = err.read()
    if status != 200:
        raise RuntimeError(f"HTTP POST /models/{model_id}/debug for space {space} returned {status}")
    return json.loads(raw)

# 4. Inspect existing models per space and seed missing bindings via POST /api/v1/models.
existing_by_space = {}
for space in ("A", "B", "C", "D"):
    listed = api_json("GET", "/models", space, expected=(200,))
    rows = [sanitize_model(m) for m in (listed.get("data") or [])]
    existing_by_space[space] = [m for m in rows if not m["is_builtin"] and m["tenant_id"] == int(space_tokens[space]["tenant_id"])]

seeded = []
failed_attempts = []
for item in plan:
    space = item["space"]
    matches = [
        m for m in existing_by_space[space]
        if m["name"] == item["name"]
        and m["type"] == item["type"]
        and m["base_url"] == sanitize_base_url(item["base_url"])
        and (item["type"] != "Embedding" or m["dimension"] == item["dimension"])
    ]
    if matches:
        chosen = matches[0]
        seeded.append({
            **chosen,
            "space": space,
            "owner_role": item["owner_role"],
            "role": item["role"],
            "action": "existing_reused",
        })
        continue
    if dry_run:
        seeded.append({
            "id": "<dry-run>",
            "tenant_id": item["tenant_id"],
            "name": item["name"],
            "display_name": item["display_name"],
            "type": item["type"],
            "source": item["source"],
            "status": "dry_run",
            "is_builtin": False,
            "provider": item["provider"],
            "interface_type": item["interface_type"],
            "base_url": sanitize_base_url(item["base_url"]),
            "dimension": item["dimension"],
            "space": space,
            "owner_role": item["owner_role"],
            "role": item["role"],
            "action": "dry_run_planned",
        })
        continue

    api_key = decrypted_by_model.get(item["name"], gateway_fallback_key)
    create_body = {
        "name": item["name"],
        "display_name": item["display_name"],
        "type": item["type"],
        "source": item["source"],
        "description": item["description"],
        "parameters": {
            "base_url": item["base_url"],
            "api_key": api_key,
            "provider": item["provider"],
            "interface_type": item["interface_type"],
            "embedding_parameters": {
                "dimension": item["dimension"],
                "truncate_prompt_tokens": 0,
                "supports_dimension_override": False,
            },
        },
    }
    try:
        created = api_json("POST", "/models", space, body=create_body, expected=(201,))
        model_meta = sanitize_model(created.get("data") or {})
        seeded.append({
            **model_meta,
            "space": space,
            "owner_role": item["owner_role"],
            "role": item["role"],
            "action": "created",
        })
    except Exception as exc:
        failed_attempts.append({
            "stage": "create_model",
            "space": space,
            "name": item["name"],
            "type": item["type"],
            "error": str(exc).replace(api_key, "[REDACTED]"),
        })

# 5. Re-read GET /api/v1/models after seeding to verify tenant isolation and persistence.
post_seed_by_space = {}
for space in ("A", "B", "C", "D"):
    listed = api_json("GET", "/models", space, expected=(200,))
    rows = [sanitize_model(m) for m in (listed.get("data") or [])]
    post_seed_by_space[space] = [m for m in rows if not m["is_builtin"] and m["tenant_id"] == int(space_tokens[space]["tenant_id"])]

# 6. Bounded synthetic probes (<= 6 total).
probe_targets = []
if not dry_run and max_probes > 0:
    by_key = {(m["space"], m["role"]): m for m in seeded if m.get("id") and not str(m["id"]).startswith("<")}
    candidates = [
        ("A", "chat"),
        ("A", "embedding_compatible"),
        ("B", "embedding_compatible"),
        ("C", "embedding_incompatible"),
        ("D", "chat"),
        ("D", "embedding_compatible"),
    ]
    for space, role in candidates:
        if len(probe_targets) >= max_probes:
            break
        if (space, role) in by_key:
            probe_targets.append(by_key[(space, role)])

probes = []
for target in probe_targets:
    try:
        if target["type"] == "KnowledgeQA":
            resp = api_multipart_debug(
                target["id"],
                target["space"],
                {"input": "Reply with OK", "options": json.dumps({"max_tokens": 16})},
            )
            data = resp.get("data") or {}
            obs = data.get("observations") or {}
            ok = bool(data.get("ok")) and int(obs.get("answer_characters") or 0) > 0
            probes.append({
                "space": target["space"],
                "tenant_id": target["tenant_id"],
                "model_id": target["id"],
                "name": target["name"],
                "type": target["type"],
                "ok": ok,
                "elapsed_ms": int(data.get("elapsed_ms") or 0),
                "answer_characters": int(obs.get("answer_characters") or 0),
                "api": str(obs.get("api") or ""),
                "error": str(data.get("error") or "") if not ok else "",
            })
        elif target["type"] == "Embedding":
            resp = api_multipart_debug(
                target["id"],
                target["space"],
                {"input": "cross workspace isolated embedding verification"},
            )
            data = resp.get("data") or {}
            obs = data.get("observations") or {}
            observed_dim = int(obs.get("dimension") or 0)
            expected_dim = int(target.get("dimension") or 0)
            ok = bool(data.get("ok")) and observed_dim == expected_dim and observed_dim > 0
            probes.append({
                "space": target["space"],
                "tenant_id": target["tenant_id"],
                "model_id": target["id"],
                "name": target["name"],
                "type": target["type"],
                "ok": ok,
                "elapsed_ms": int(data.get("elapsed_ms") or 0),
                "expected_dimension": expected_dim,
                "observed_dimension": observed_dim,
                "error": str(data.get("error") or "") if not ok else "",
            })
    except Exception as exc:
        probes.append({
            "space": target["space"],
            "tenant_id": target["tenant_id"],
            "model_id": target["id"],
            "name": target["name"],
            "type": target["type"],
            "ok": False,
            "error": str(exc),
        })

decrypted_by_model.clear()
gateway_fallback_key = ""

print(json.dumps({
    "remote_host": socket.gethostname(),
    "remote_uid": os.geteuid(),
    "target_image_id": tgt_inspect["Image"],
    "source_metadata": source_metadata,
    "seeded": seeded,
    "post_seed_by_space": post_seed_by_space,
    "probes": probes,
    "probe_count": len(probes),
    "failed_attempts": failed_attempts,
}))
"""


def _render_markdown(receipt: dict) -> str:
    lines = [
        "# Cross-Workspace Isolated Model Seed Receipt",
        "",
        f"- Generated UTC: `{receipt['generated_at_utc']}`",
        f"- Status: `{receipt['status']}`",
        f"- Project: `{receipt['project']}`",
        f"- Source SHA: `{receipt['source_sha']}`",
        f"- Target App Image ID: `{receipt['target_app_image_id']}`",
        f"- Remote Host / UID: `{receipt['remote_host']}` / `{receipt['remote_uid']}`",
        f"- Synthetic Probes Run: `{receipt['probe_count']}` (limit <= {MAX_SYNTHETIC_PROBES})",
        "- Knowledge QA / Corpus Ingestion Verified: `false` (out of scope for model seeding)",
        "- Browser / Recall Acceptance Verified: `false` (out of scope for model seeding)",
        "",
        "## Workspace Model Mapping",
        "",
        "| Space | Tenant ID | Owner | Role | Model ID | Type | Model Name | Dimension | Base URL | Action |",
        "| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |",
    ]
    for space in ("A", "B", "C", "D"):
        for m in receipt["workspaces"].get(space, {}).get("models", []):
            dim = str(m["dimension"]) if m.get("dimension") else "-"
            lines.append(
                f"| {space} | {m['tenant_id']} | {m['owner_role']} | {m['role']} | "
                f"`{m['id']}` | `{m['type']}` | `{m['name']}` | {dim} | `{m['base_url']}` | `{m['action']}` |"
            )
    lines.extend([
        "",
        "## Bounded Synthetic Verification Probes",
        "",
        "| Space | Model ID | Type | Model Name | OK | Details | Elapsed (ms) |",
        "| --- | --- | --- | --- | --- | --- | --- |",
    ])
    for p in receipt.get("probes", []):
        if p["type"] == "Embedding":
            detail = f"dim={p.get('observed_dimension')}/{p.get('expected_dimension')}"
        else:
            detail = f"answer_chars={p.get('answer_characters')} api={p.get('api')}"
        if not p.get("ok") and p.get("error"):
            detail = f"{detail} err={p['error']}"
        lines.append(
            f"| {p['space']} | `{p['model_id']}` | `{p['type']}` | `{p['name']}` | `{p['ok']}` | {detail} | {p.get('elapsed_ms', 0)} |"
        )
    if receipt.get("failed_attempts"):
        lines.extend(["", "## Explicit Failed Attempts", ""])
        for failure in receipt["failed_attempts"]:
            lines.append(f"- `{json.dumps(failure, ensure_ascii=False)}`")
    lines.append("")
    return "\n".join(lines)


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--manifest", type=Path, required=True)
    parser.add_argument("--repo-root", type=Path, default=None)
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--markdown-output", type=Path, default=None)
    parser.add_argument("--source-app-container", default=DEFAULT_SOURCE_APP_CONTAINER)
    parser.add_argument("--source-pg-container", default=DEFAULT_SOURCE_PG_CONTAINER)
    parser.add_argument("--source-db", default=DEFAULT_SOURCE_DB)
    parser.add_argument("--expected-app-image-id", default=DEFAULT_EXPECTED_IMAGE_ID)
    parser.add_argument("--include-rerank", action="store_true")
    parser.add_argument("--max-probes", type=int, default=5)
    parser.add_argument("--dry-run", action="store_true")
    args = parser.parse_args()

    if not 0 <= args.max_probes <= MAX_SYNTHETIC_PROBES:
        raise ValueError(f"--max-probes must be between 0 and {MAX_SYNTHETIC_PROBES}")

    repo_root = _resolve_repo_root(args.repo_root)
    connect, FixtureActor, FixtureHTTPError, FourSpaceFixture, open_verified_fixture_api = (
        _import_root_helpers(repo_root)
    )

    manifest = json.loads(args.manifest.read_text(encoding="utf-8"))
    project = manifest.get("project", "")
    if not re.fullmatch(r"knowhub-cross-space-live-[a-z0-9-]{4,24}", project):
        raise ValueError(f"Unexpected project in manifest: {project!r}")
    private_path = manifest["remote_dir"].rstrip("/") + "/root-fixture-private.json"

    with open_verified_fixture_api(manifest) as api:
        if args.expected_app_image_id and api.provenance.get("image_id") != args.expected_app_image_id:
            raise AssertionError(
                f"Target image ID mismatch: got {api.provenance.get('image_id')!r}, "
                f"expected {args.expected_app_image_id!r}"
            )

        with connect() as client:
            with client.open_sftp() as sftp, sftp.file(private_path) as handle:
                state = json.loads(handle.read().decode("utf-8"))

        if not state.get("fixture_ready") or state.get("source_sha") != manifest["source_sha"]:
            raise ValueError("Remote fixture state is not ready or source_sha mismatch")

        spaces = {k: int(v) for k, v in state["spaces"].items()}
        for required_space in ("A", "B", "C", "D"):
            if spaces.get(required_space, 0) <= 0:
                raise ValueError(f"Missing space {required_space} in fixture state")

        subject = FixtureActor(**state["actors"]["subject"])
        admin = FixtureActor(**state["actors"]["admin"])
        admin_initial_tenant = int(admin.tenant_id)

        subject, subject_refreshed = _ensure_authenticated_actor(
            api, subject, FixtureHTTPError, expected_tenant=spaces["A"]
        )
        admin, admin_refreshed = _ensure_authenticated_actor(api, admin, FixtureHTTPError)

        fixture = FourSpaceFixture(api, admin, subject, spaces, state["prefix"])
        fixture.assert_catalog({"A", "B", "C"})

        admin_space_actors = {}
        for space in ("B", "C", "D"):
            actor_copy = dataclasses.replace(admin)
            api.switch(actor_copy, spaces[space])
            admin_space_actors[space] = actor_copy

        # Restore admin's landing tenant preference before persisting refreshed state.
        if admin_initial_tenant > 0:
            api.switch(admin, admin_initial_tenant)

        if subject_refreshed or admin_refreshed:
            state["actors"] = {
                "admin": dataclasses.asdict(admin),
                "subject": dataclasses.asdict(subject),
            }
            with connect() as client:
                with client.open_sftp() as sftp:
                    with sftp.file(private_path + ".new", "w") as handle:
                        handle.write(json.dumps(state))
                    sftp.chmod(private_path + ".new", 0o600)
                    sftp.posix_rename(private_path + ".new", private_path)

        plan = _build_seed_plan(spaces, include_rerank=args.include_rerank)
        stdin_payload = {
            "target_app_container": project + "-app",
            "app_port": int(manifest["app_loopback_port"]),
            "expected_project": project,
            "expected_image_id": args.expected_app_image_id,
            "source_app_container": args.source_app_container,
            "source_pg_container": args.source_pg_container,
            "source_db": args.source_db,
            "space_tokens": {
                "A": {"tenant_id": spaces["A"], "token": subject.token},
                "B": {"tenant_id": spaces["B"], "token": admin_space_actors["B"].token},
                "C": {"tenant_id": spaces["C"], "token": admin_space_actors["C"].token},
                "D": {"tenant_id": spaces["D"], "token": admin_space_actors["D"].token},
            },
            "bindings": plan,
            "dry_run": args.dry_run,
            "max_probes": args.max_probes,
        }

        with connect() as client:
            stdin, out, err = client.exec_command(
                "python3 -u -c " + shlex.quote(REMOTE_SEED_SCRIPT),
                timeout=180,
            )
            stdin.write(json.dumps(stdin_payload))
            stdin.channel.shutdown_write()
            stdout_bytes = out.read()
            stderr_bytes = err.read()
            exit_status = out.channel.recv_exit_status()
            if exit_status != 0:
                stderr_tail = stderr_bytes.decode("utf-8", "replace")[-1200:]
                raise RuntimeError(f"Remote seeding script failed (exit {exit_status}): {stderr_tail}")
            remote_lines = [line for line in stdout_bytes.decode("utf-8", "replace").splitlines() if line.strip()]
            if not remote_lines:
                raise RuntimeError("Remote seeding script produced empty output")
            remote_result = json.loads(remote_lines[-1])

        workspaces = {}
        for space in ("A", "B", "C", "D"):
            owner = "subject" if space == "A" else "admin"
            space_models = [m for m in remote_result["seeded"] if m["space"] == space]
            workspaces[space] = {
                "tenant_id": spaces[space],
                "owner_role": owner,
                "models": space_models,
                "model_ids_by_role": {m["role"]: m["id"] for m in space_models},
                "verified_tenant_models_count": len(remote_result["post_seed_by_space"].get(space, [])),
            }

        probes = remote_result.get("probes", [])
        failed_attempts = remote_result.get("failed_attempts", [])
        all_probes_ok = all(bool(p.get("ok")) for p in probes) if probes else (args.dry_run or args.max_probes == 0)
        status = "PASS" if (not failed_attempts and all_probes_ok and len(remote_result["seeded"]) == len(plan)) else "FAIL"

        receipt = {
            "schema_version": "cross-workspace-model-seed.v1",
            "generated_at_utc": utc_now_iso(),
            "status": status,
            "dry_run": args.dry_run,
            "project": project,
            "run_id": manifest.get("run_id"),
            "source_sha": manifest["source_sha"],
            "remote_host": remote_result["remote_host"],
            "remote_uid": remote_result["remote_uid"],
            "target_app_image_id": remote_result["target_image_id"],
            "app_loopback_port": int(manifest["app_loopback_port"]),
            "frontend_loopback_port": int(manifest["frontend_loopback_port"]),
            "fixture_prefix": state["prefix"],
            "subject_user_id": subject.user_id,
            "admin_user_id": admin.user_id,
            "source_reference": {
                "app_container": args.source_app_container,
                "pg_container": args.source_pg_container,
                "database": args.source_db,
                "read_only_transaction": True,
                "decryption_algorithm": "enc:v1 AES-256-GCM (raw-url base64 + 12B nonce)",
                "models_metadata": remote_result["source_metadata"],
            },
            "workspaces": workspaces,
            "probes": probes,
            "probe_count": len(probes),
            "failed_attempts": failed_attempts,
            "model_qa_verified": False,
            "corpus_ingestion_verified": False,
            "portal_public_knowledge_verified": False,
            "browser_acceptance_verified": False,
        }

        forbidden_secrets = tuple(
            s
            for s in (
                subject.password,
                subject.token,
                subject.refresh_token,
                admin.password,
                admin.token,
                admin.refresh_token,
                *(a.token for a in admin_space_actors.values()),
                *(a.refresh_token for a in admin_space_actors.values()),
            )
            if s
        )
        _assert_no_secrets_recursive(receipt, forbidden_secrets)

        args.output.parent.mkdir(parents=True, exist_ok=True)
        args.output.write_text(json.dumps(receipt, indent=2, ensure_ascii=False) + "\n", encoding="utf-8")
        if args.markdown_output is not None:
            args.markdown_output.parent.mkdir(parents=True, exist_ok=True)
            args.markdown_output.write_text(_render_markdown(receipt), encoding="utf-8")

        summary = {
            "status": status,
            "project": project,
            "target_app_image_id": receipt["target_app_image_id"],
            "probe_count": receipt["probe_count"],
            "failed_attempts_count": len(failed_attempts),
            "workspaces": {
                sp: {
                    "tenant_id": workspaces[sp]["tenant_id"],
                    "owner_role": workspaces[sp]["owner_role"],
                    "model_ids_by_role": workspaces[sp]["model_ids_by_role"],
                }
                for sp in ("A", "B", "C", "D")
            },
        }
        print(json.dumps(summary, indent=2, ensure_ascii=False))
        return 0 if status == "PASS" else 1


if __name__ == "__main__":
    raise SystemExit(main())
