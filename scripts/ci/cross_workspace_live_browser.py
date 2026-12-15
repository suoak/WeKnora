"""Drive a real headless browser against the verified isolated stack.

Owns only the local browser process and loopback SSH tunnels. It verifies the
isolated stack manifest and frontend/app containers (labels, image, loopback
port) before exposing the frontend, loads fixture credentials from the remote
0600 private state into memory only (passed to the Node driver over stdin), and
writes sanitized receipts. No mocks, no synthetic auth, no page.route, no deployment mutations.
"""

from __future__ import annotations

import argparse
import json
import os
from pathlib import Path
import re
import shlex
import subprocess
import sys

SCRIPT_DIR = Path(__file__).resolve().parent
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))

from cross_workspace_live_common import (  # noqa: E402
    REMOTE_HOST_ASSERT,
    LoopbackTunnel,
    connect,
    redact_text,
    utc_now_iso,
)


def verify_stack_and_get_provenance(manifest: dict) -> dict:
    project = manifest.get("project", "")
    if not re.fullmatch(r"knowhub-cross-space-live-[a-z0-9-]{4,24}", project):
        raise ValueError("Not an isolated cross-workspace deployment manifest")
    app_port = int(manifest["app_loopback_port"])
    frontend_port = int(manifest["frontend_loopback_port"])
    if not (39700 <= app_port <= 39999 and 39700 <= frontend_port <= 39999):
        raise ValueError("Isolated ports outside approved loopback range")
    if not manifest.get("started"):
        raise ValueError("Isolated fixture stack is not started")
    images = manifest.get("images") or {}
    app_image = images.get("app")
    frontend_image = images.get("frontend")
    if not app_image or not frontend_image:
        raise ValueError("Manifest missing app/frontend images")
    expected_app_image_id = manifest.get("app_image_id") or manifest.get("backend_image_id")
    expected_frontend_image_id = manifest.get("frontend_image_id")
    code = REMOTE_HOST_ASSERT + f'''
import json, subprocess
project = {project!r}
def inspect(name, expected_image, port, health_required):
    c = json.loads(subprocess.check_output(['docker', 'inspect', name], text=True))[0]
    labels = c['Config'].get('Labels') or {{}}
    assert labels.get('knowhub.task') == 'cross-workspace-qa', 'task label mismatch'
    assert labels.get('com.docker.compose.project') == project, 'compose project mismatch'
    assert c['State']['Running'] is True, 'container not running'
    if health_required:
        assert c['State'].get('Health', {{}}).get('Status') == 'healthy', 'app not healthy'
    assert c['Config']['Image'] == expected_image, 'image mismatch'
    ports = c['NetworkSettings']['Ports'].get('8080/tcp') or c['NetworkSettings']['Ports'].get('80/tcp') or []
    assert any(p.get('HostIp') == '127.0.0.1' and int(p.get('HostPort') or 0) == port for p in ports), 'loopback port mismatch'
    return {{
        'container_id': c['Id'],
        'image_id': c['Image'],
        'image_ref': c['Config']['Image'],
        'image_revision_label': labels.get('org.opencontainers.image.revision'),
        'task_label': labels.get('knowhub.task'),
        'compose_project': labels.get('com.docker.compose.project'),
        'compose_config_hash': labels.get('com.docker.compose.config-hash'),
    }}
app_info = inspect(project + '-app', {app_image!r}, {app_port}, True)
frontend_info = inspect(project + '-frontend', {frontend_image!r}, {frontend_port}, False)
expected_app_image_id = {expected_app_image_id!r}
expected_frontend_image_id = {expected_frontend_image_id!r}
if expected_app_image_id:
    assert app_info['image_id'] == expected_app_image_id, 'app image ID mismatch'
if expected_frontend_image_id:
    assert frontend_info['image_id'] == expected_frontend_image_id, 'frontend image ID mismatch'
print(json.dumps({{'verified': True, 'project': project, 'source_sha': {manifest.get("source_sha")!r},
 'frontend_source_sha': {manifest.get("frontend_source_sha")!r},
 'app_image_id': app_info['image_id'], 'frontend_image_id': frontend_info['image_id'],
 'app_container_id': app_info['container_id'], 'frontend_container_id': frontend_info['container_id'],
 'app': app_info, 'frontend': frontend_info}}))
'''
    with connect() as client:
        _, out, err = client.exec_command("python3 -u -c " + shlex.quote(code), timeout=45)
        raw = out.read()
        err_raw = err.read()
        if out.channel.recv_exit_status() != 0:
            raise RuntimeError(
                "Isolated stack verification failed: "
                + redact_text(err_raw.decode("utf-8", "replace")[-800:])
            )
        return json.loads(raw)


def load_private_fixture(manifest: dict) -> dict:
    private_path = manifest["remote_dir"].rstrip("/") + "/root-fixture-private.json"
    with connect() as client:
        with client.open_sftp() as sftp, sftp.file(private_path) as handle:
            state = json.loads(handle.read())
    if not state.get("fixture_ready"):
        raise ValueError("Fixture is not marked ready")
    if state.get("source_sha") != manifest.get("source_sha"):
        raise ValueError("Fixture/source mismatch")
    if not state.get("prefix") or not state.get("spaces"):
        raise ValueError("Fixture missing prefix/spaces")
    return state


# Expected isolated-fixture facts for the controlled browser chat. Used only to
# verify the real UI answer; no fixture creation/mutation happens here. When
# --corpus is supplied, the read-only Root corpus manifest is validated against
# the stack source_sha and used instead.
BUILTIN_EXPECTED_SPACES = {
    "A": {
        "facts": {
            "project": "AURORA",
            "response_minutes": 17,
            "audit_cycle_days": 31,
            "incident_code": "KH-A-5263D2B9A9EBF8C9",
        },
        "knowledge_base_id": "c1c19088-d74d-4c89-9b13-8dd8695c4123",
        "knowledge_id": "827d2273-28b8-4ad1-99dd-8aa32623fb38",
        "knowledge_base_name": "scope-bc3361b2-business-A",
    },
    "B": {
        "facts": {
            "project": "BOREAL",
            "response_minutes": 29,
            "audit_cycle_days": 47,
            "incident_code": "KH-B-43C96BE1F1A77718",
        },
        "knowledge_base_id": "df1b5f67-5ad3-48fd-8f4e-33c9c5517b78",
        "knowledge_id": "37d34b2d-4934-4cb9-aca8-9f468add106c",
        "knowledge_base_name": "scope-bc3361b2-business-B",
    },
    "C": {
        "facts": {
            "project": "CYGNUS",
            "response_minutes": 43,
            "audit_cycle_days": 59,
            "incident_code": "KH-C-28F66F1C5B6E262A",
        },
        "knowledge_base_id": "73b57e34-f325-4d01-a102-51c7b916ea99",
        "knowledge_id": "0a7d9440-3cea-4c1e-96d2-4c22940fb28e",
        "knowledge_base_name": "scope-bc3361b2-business-C",
    },
    "D": {
        "facts": {
            "project": "DRACO",
            "response_minutes": 73,
            "audit_cycle_days": 79,
            "incident_code": "KH-D-7170F8F66CC12598",
        },
        "knowledge_base_id": "57fa710e-9c66-4274-8395-3fbd39a77976",
        "knowledge_id": "846f1842-b87a-4155-89b7-d0db4a866fa5",
        "knowledge_base_name": "scope-bc3361b2-business-D",
    },
}


def load_expected_spaces(manifest: dict, corpus_path: Path | None) -> tuple[dict, str]:
    if corpus_path is None:
        return BUILTIN_EXPECTED_SPACES, "builtin-isolated-fixture"
    raw = json.loads(corpus_path.read_text(encoding="utf-8"))
    if raw.get("status") != "PASS":
        raise ValueError("Corpus manifest is not PASS")
    if raw.get("source_sha") != manifest.get("source_sha"):
        raise ValueError("Corpus manifest source_sha mismatch")
    spaces = raw.get("spaces")
    if not isinstance(spaces, dict):
        raise ValueError("Corpus manifest missing spaces")
    out = {}
    for key in ("A", "B", "C", "D"):
        entry = spaces.get(key)
        if not isinstance(entry, dict) or not isinstance(entry.get("facts"), dict):
            raise ValueError(f"Corpus manifest missing space {key}")
        if entry.get("parse_status") != "completed" or entry.get("enable_status") != "enabled":
            raise ValueError(f"Corpus space {key} is not completed/enabled")
        out[key] = {
            "facts": {k: entry["facts"][k] for k in ("project", "response_minutes", "audit_cycle_days", "incident_code")},
            "knowledge_base_id": entry.get("knowledge_base_id"),
            "knowledge_id": entry.get("knowledge_id"),
            "knowledge_base_name": entry.get("knowledge_base_name"),
        }
    return out, str(corpus_path)


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--manifest", type=Path, required=True)
    parser.add_argument("--output-dir", type=Path, required=True)
    parser.add_argument(
        "--query",
        default="",
        help="Optional controlled query to send through the real browser UI (real model call). "
        "Omit for selector-only evidence (no model call).",
    )
    parser.add_argument(
        "--existing-session-id",
        default="",
        help="Open an existing completed chat session through the real UI without issuing a model call.",
    )
    parser.add_argument(
        "--expected-assistant-message-id",
        default="",
        help="Optional persisted assistant message id expected for the existing-session source checks.",
    )
    parser.add_argument(
        "--rag-timeline-trigger",
        action="store_true",
        help="Existing-session mode only: exercise RagPipelineProgress retrieval-step reference trigger "
        "via real sidebar navigation, and report NOT_RUN if no actual RAG timeline renders.",
    )
    parser.add_argument(
        "--corpus",
        type=Path,
        default=None,
        help="Optional read-only Root corpus.json to derive expected facts/KB IDs for chat verification.",
    )
    parser.add_argument("--timeout", type=int, default=420)
    args = parser.parse_args()

    manifest = json.loads(args.manifest.read_text(encoding="utf-8"))
    started_at = utc_now_iso()
    existing_session_id = (args.existing_session_id or "").strip()
    expected_assistant_message_id = (args.expected_assistant_message_id or "").strip()
    if existing_session_id and not re.fullmatch(r"[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}", existing_session_id):
        raise ValueError("existing-session-id must be a UUID")
    if expected_assistant_message_id and not re.fullmatch(r"[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}", expected_assistant_message_id):
        raise ValueError("expected-assistant-message-id must be a UUID")
    mode = "existing_session" if existing_session_id else ("chat" if args.query else "selector_only")
    selector_only = mode == "selector_only"
    args.output_dir.mkdir(parents=True, exist_ok=True)
    wrapper_receipt = {
        "schema_version": "cross-workspace-live-browser-wrapper.v2",
        "status": "FAIL",
        "started_at": started_at,
        "source_sha": manifest.get("source_sha"),
        "frontend_source_sha": manifest.get("frontend_source_sha"),
        "frontend_image": (manifest.get("images") or {}).get("frontend"),
        "frontend_image_id": manifest.get("frontend_image_id"),
        "project": manifest.get("project"),
        "mode": mode,
        "selector_only": selector_only,
        "existing_session_id": existing_session_id or None,
        "expected_assistant_message_id": expected_assistant_message_id or None,
        "rag_timeline_trigger_requested": bool(args.rag_timeline_trigger),
        "model_call_expected": mode == "chat",
        "mock_routes_used": False,
        "synthetic_auth_used": False,
        "expected_spaces_source": None,
    }
    try:
        provenance = verify_stack_and_get_provenance(manifest)
        if manifest.get("frontend_image_id") and provenance.get("frontend_image_id") != manifest["frontend_image_id"]:
            raise ValueError("Running frontend container image ID does not match refreshed manifest")
        wrapper_receipt["provenance"] = provenance
        state = load_private_fixture(manifest)
        expected_spaces, expected_source = load_expected_spaces(manifest, args.corpus)
        wrapper_receipt["expected_spaces_source"] = expected_source
        subject = state["actors"]["subject"]
        prefix = state["prefix"]
        spaces = state["spaces"]
        workspace_names = {key: f"{prefix}-{key}" for key in ("A", "B", "C", "D")}
        # Guard: names in the live fixture are derived from the prefix; do not
        # print passwords or tokens. Subject email is not written to receipts.
        driver_config = {
            "origin": "http://127.0.0.1:__PORT__",
            "email": subject["email"],
            "password": subject["password"],
            "source_sha": manifest.get("source_sha"),
            "frontend_source_sha": manifest.get("frontend_source_sha"),
            "output_dir": str(args.output_dir.resolve()),
            "workspace_names": workspace_names,
            "spaces": spaces,
            "expected_spaces": expected_spaces,
            "query": args.query,
            "mode": mode,
            "existing_session_id": existing_session_id,
            "expected_assistant_message_id": expected_assistant_message_id,
            "rag_timeline_trigger": bool(args.rag_timeline_trigger),
        }
        secret_values = [subject.get("password", ""), subject.get("token", ""), subject.get("refresh_token", "")]

        with connect() as client:
            app_tunnel = LoopbackTunnel(client, int(manifest["app_loopback_port"]))
            frontend_tunnel = LoopbackTunnel(client, int(manifest["frontend_loopback_port"]))
            with app_tunnel, frontend_tunnel:
                driver_config["origin"] = f"http://127.0.0.1:{frontend_tunnel.local_port}"
                wrapper_receipt["frontend_origin_kind"] = "loopback-verified-frontend"
                wrapper_receipt["app_tunnel_ready"] = bool(app_tunnel.local_port)
                node_script = SCRIPT_DIR / "cross_workspace_live_browser.mjs"
                if not node_script.is_file():
                    raise FileNotFoundError("browser driver script missing")
                env = dict(os.environ)
                env.setdefault("NO_PROXY", "127.0.0.1,localhost")
                # Child-process-only Playwright option: skip waiting indefinitely on
                # external web-font loads during screenshots while keeping the
                # product's real fonts/fallbacks/rendered UI untouched. No dependency
                # or global config changes.
                env["PW_TEST_SCREENSHOT_NO_FONTS_READY"] = "1"
                # Remove any accidental proxy settings so loopback connects directly.
                for proxy_key in ("HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"):
                    env.pop(proxy_key, None)
                proc = subprocess.run(
                    ["node", str(node_script)],
                    input=json.dumps(driver_config),
                    capture_output=True,
                    text=True,
                    encoding="utf-8",
                    errors="replace",
                    timeout=args.timeout,
                    env=env,
                )
                stdout = redact_text(proc.stdout, secret_values)
                stderr = redact_text(proc.stderr, secret_values)
                wrapper_receipt["driver_exit_code"] = proc.returncode
                lines = [line for line in stdout.splitlines() if line.strip()]
                if lines:
                    try:
                        wrapper_receipt["driver_summary"] = json.loads(lines[-1])
                    except ValueError:
                        wrapper_receipt["driver_stdout_excerpt"] = stdout[-1500:]
                if stderr.strip():
                    wrapper_receipt["driver_stderr_excerpt"] = stderr[-1500:]
                browser_receipt_path = args.output_dir / "browser-receipt.json"
                if browser_receipt_path.is_file():
                    wrapper_receipt["browser_receipt_present"] = True
                if proc.returncode == 0 and (wrapper_receipt.get("driver_summary") or {}).get("status") == "PASS":
                    wrapper_receipt["status"] = "PASS"
                else:
                    wrapper_receipt["status"] = "FAIL"
    except Exception as exc:  # noqa: BLE001
        wrapper_receipt["status"] = "FAIL"
        wrapper_receipt["error"] = redact_text(str(exc))[:1200]
    wrapper_receipt["finished_at"] = utc_now_iso()
    (args.output_dir / "wrapper-receipt.json").write_text(
        json.dumps(wrapper_receipt, indent=2) + "\n", encoding="utf-8"
    )
    print(json.dumps({
        "status": wrapper_receipt["status"],
        "mode": wrapper_receipt["mode"],
        "selector_only": wrapper_receipt["selector_only"],
        "existing_session_id": wrapper_receipt["existing_session_id"],
        "wrapper_receipt": str(args.output_dir / "wrapper-receipt.json"),
        "browser_receipt": str(args.output_dir / "browser-receipt.json"),
        "failure": wrapper_receipt.get("error") or (wrapper_receipt.get("driver_summary") or {}).get("failure"),
    }))
    return 0 if wrapper_receipt["status"] == "PASS" else 1


if __name__ == "__main__":
    raise SystemExit(main())
