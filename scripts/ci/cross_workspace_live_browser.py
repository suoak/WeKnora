"""Drive a real headless browser against the verified isolated stack.

Owns only the local browser process and loopback SSH tunnels. It verifies the
isolated stack manifest and frontend/app containers (labels, image, loopback
port) before exposing the frontend, loads fixture credentials from the remote
0600 private state into memory only (passed to the Node driver over stdin), and
writes sanitized receipts. No mocks, no page.route, no deployment mutations.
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
    return c['Id']
app_id = inspect(project + '-app', {app_image!r}, {app_port}, True)
frontend_id = inspect(project + '-frontend', {frontend_image!r}, {frontend_port}, False)
print(json.dumps({{'verified': True, 'project': project, 'source_sha': {manifest.get("source_sha")!r},
 'app_image_id': app_id, 'frontend_image_id': frontend_id}}))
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
    parser.add_argument("--timeout", type=int, default=300)
    args = parser.parse_args()

    manifest = json.loads(args.manifest.read_text(encoding="utf-8"))
    started_at = utc_now_iso()
    args.output_dir.mkdir(parents=True, exist_ok=True)
    wrapper_receipt = {
        "schema_version": "cross-workspace-live-browser-wrapper.v1",
        "status": "FAIL",
        "started_at": started_at,
        "source_sha": manifest.get("source_sha"),
        "project": manifest.get("project"),
        "selector_only": not bool(args.query),
        "mock_routes_used": False,
    }
    try:
        provenance = verify_stack_and_get_provenance(manifest)
        wrapper_receipt["provenance"] = provenance
        state = load_private_fixture(manifest)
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
            "output_dir": str(args.output_dir.resolve()),
            "workspace_names": workspace_names,
            "spaces": spaces,
            "query": args.query,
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
        "selector_only": wrapper_receipt["selector_only"],
        "wrapper_receipt": str(args.output_dir / "wrapper-receipt.json"),
        "browser_receipt": str(args.output_dir / "browser-receipt.json"),
        "failure": wrapper_receipt.get("error") or (wrapper_receipt.get("driver_summary") or {}).get("failure"),
    }))
    return 0 if wrapper_receipt["status"] == "PASS" else 1


if __name__ == "__main__":
    raise SystemExit(main())
