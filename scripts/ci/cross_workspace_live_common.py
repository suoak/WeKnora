"""Shared safe helpers for isolated cross-workspace Web QA live acceptance.

Strict safety invariants:
- Remote host access goes exclusively through the existing pinned
  CurrentUser-DPAPI connector (`scripts/ci/office_test_remote.py`).
- Every remote Docker container, network, and volume created by this harness
  carries label `knowhub.task=cross-workspace-qa` plus a unique run ID.
- Cleanup verifies both the exact generated name and `knowhub.task` label
  before removing any resource; no Docker prune or broad deletes exist.
- Secrets (API keys, passwords, JWTs, DSNs) are never written to receipts,
  stdout, or tracked repository files.
"""

from __future__ import annotations

import contextlib
import datetime
import hashlib
import http.client
import json
import os
from pathlib import Path
import re
import select
import shlex
import socketserver
import subprocess
import sys
import threading
import time
import urllib.error
import urllib.parse
import urllib.request
import uuid

SCRIPT_DIR = Path(__file__).resolve().parent
REPO_ROOT = SCRIPT_DIR.parents[1]
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))

from office_test_remote import connect  # noqa: E402

TASK_LABEL_KEY = "knowhub.task"
TASK_LABEL_VALUE = "cross-workspace-qa"
EXPECTED_REMOTE_HOST = "aqyfzx10"
EXPECTED_REMOTE_UID = 1000
REMOTE_BUILDS_ROOT = "/mnt/sata0/knowhub-feishu-v2-builds"
PRIOR_GO_CACHE_SNAPSHOT = "knowhub-cross-space-linux-d0a1a87328c6"
DEFAULT_TASK_IMAGE = "knowhub-cross-space-test:6c67ad5be33c"
PRIOR_TASK_IMAGE = "knowhub-cross-space-test:409edc59751f"
DEFAULT_BASE_GO_IMAGE = "knowhub-build/golang:1.26-bookworm-ustc"
DEFAULT_PG_IMAGE = "paradedb/paradedb:v0.22.2-pg17"
DEFAULT_REDIS_IMAGE = "redis:7.0-alpine"
DEFAULT_DOCREADER_IMAGE = "wechatopenai/weknora-docreader:latest"

# Remote Python snippet that verifies host identity before any operation.
REMOTE_HOST_ASSERT = (
    "import os, socket\n"
    f"assert socket.gethostname() == {EXPECTED_REMOTE_HOST!r}, 'unexpected remote hostname'\n"
    f"assert os.geteuid() == {EXPECTED_REMOTE_UID}, 'unexpected remote uid'\n"
)


def utc_now_iso() -> str:
    return datetime.datetime.now(datetime.timezone.utc).isoformat()


def redact_text(text: str, secret_values: list[str] | tuple[str, ...] = ()) -> str:
    out = text
    for secret in secret_values:
        if secret and len(secret) >= 4:
            out = out.replace(secret, "[REDACTED]")
    out = re.sub(r"(?i)(authorization:\s*bearer\s+)\S+", r"\1[REDACTED]", out)
    out = re.sub(r"(?i)(password=)[^\s&\"']+", r"\1[REDACTED]", out)
    out = re.sub(r"(?i)(api_key[\"']?\s*[:=]\s*[\"']?)[^\"'\s,}]+", r"\1[REDACTED]", out)
    return out


def sanitize_origin(raw_url: str) -> str:
    """Return only scheme://hostname[:port] with no userinfo, path, or query."""
    if not raw_url:
        return ""
    parsed = urllib.parse.urlsplit(raw_url.strip())
    if not parsed.scheme or not parsed.hostname:
        return "<non-url-redacted>"
    port = f":{parsed.port}" if parsed.port else ""
    return f"{parsed.scheme}://{parsed.hostname}{port}"


def remote_exec_json(
    client,
    remote_python: str,
    *,
    timeout: int = 120,
    secrets_to_redact: tuple[str, ...] = (),
) -> dict:
    """Execute bounded Python on the pinned remote host and decode JSON stdout."""
    _, out, err = client.exec_command(
        "python3 -u -c " + shlex.quote(remote_python),
        timeout=timeout,
    )
    stdout_bytes = out.read()
    stderr_bytes = err.read()
    status = out.channel.recv_exit_status()
    stdout_text = stdout_bytes.decode("utf-8", "replace")
    stderr_text = stderr_bytes.decode("utf-8", "replace")
    if status != 0:
        safe_err = redact_text(stderr_text[-1500:], secrets_to_redact)
        raise RuntimeError(f"Remote command failed (exit {status}): {safe_err}")
    lines = [line for line in stdout_text.splitlines() if line.strip()]
    if not lines:
        raise RuntimeError("Remote command produced empty output")
    return json.loads(lines[-1])


class LoopbackTunnel:
    """SSH direct-tcpip forward from local 127.0.0.1 to remote 127.0.0.1."""

    def __init__(self, client, remote_port: int, local_port: int = 0):
        self._client = client
        self._remote_port = int(remote_port)
        self._requested_local_port = int(local_port)
        self._server = None
        self._thread = None
        self.local_port: int | None = None

    def __enter__(self) -> "LoopbackTunnel":
        transport = self._client.get_transport()
        remote_port = self._remote_port

        class _ForwardHandler(socketserver.BaseRequestHandler):
            def handle(self):
                channel = transport.open_channel(
                    "direct-tcpip",
                    ("127.0.0.1", remote_port),
                    self.client_address,
                )
                if channel is None:
                    return
                try:
                    while True:
                        readable, _, _ = select.select([self.request, channel], [], [], 1.0)
                        if not readable:
                            continue
                        for src in readable:
                            data = src.recv(65536)
                            if not data:
                                return
                            (channel if src is self.request else self.request).sendall(data)
                finally:
                    channel.close()

        class _ThreadingServer(socketserver.ThreadingTCPServer):
            allow_reuse_address = True
            daemon_threads = True

        self._server = _ThreadingServer(("127.0.0.1", self._requested_local_port), _ForwardHandler)
        self.local_port = self._server.server_address[1]
        self._thread = threading.Thread(target=self._server.serve_forever, daemon=True)
        self._thread.start()
        return self

    def __exit__(self, exc_type, exc, tb) -> None:
        if self._server is not None:
            self._server.shutdown()
            self._server.server_close()
            self._server = None


def _embedding_route_signature(entry: dict) -> tuple:
    return (
        str(entry.get("source", "")).strip(),
        str(entry.get("provider", "")).strip(),
        str(entry.get("name", "")).strip(),
        str(entry.get("base_url", "")).strip().rstrip("/"),
        str(entry.get("interface_type", "")).strip(),
        int(entry.get("dimension") or 0),
    )


def load_and_validate_model_bindings(path: Path) -> tuple[dict, dict]:
    """Load private model binding JSON and return (raw_config, sanitized_summary).

    The raw config stays strictly in memory for real API registration and must
    never be logged or written into tracked QA artifacts.
    """
    raw = json.loads(path.read_text(encoding="utf-8"))
    if not isinstance(raw, dict):
        raise ValueError("Model binding config must be a JSON object")

    required_roles = ("chat", "embedding_compatible", "embedding_incompatible")
    for role in required_roles:
        entry = raw.get(role)
        if not isinstance(entry, dict):
            raise ValueError(f"Missing required model role object: {role}")
        for field in ("name", "source", "provider", "base_url"):
            val = str(entry.get(field, "")).strip()
            if not val or val.startswith("<REPLACE"):
                raise ValueError(f"Model role {role!r} missing non-placeholder field {field!r}")
        if role.startswith("embedding_"):
            dim = int(entry.get("dimension") or 0)
            if dim <= 0:
                raise ValueError(f"Embedding role {role!r} must specify positive integer dimension")

    sig_compat = _embedding_route_signature(raw["embedding_compatible"])
    sig_incompat = _embedding_route_signature(raw["embedding_incompatible"])
    if sig_compat == sig_incompat:
        raise ValueError(
            "embedding_compatible (Spaces A/B) and embedding_incompatible (Space C) "
            "must represent distinct real embedding routes/models/dimensions"
        )

    sanitized_roles = {}
    for role in ("chat", "embedding_compatible", "embedding_incompatible", "rerank", "vlm"):
        entry = raw.get(role)
        if not isinstance(entry, dict):
            sanitized_roles[role] = None
            continue
        sanitized_roles[role] = {
            "name": str(entry.get("name", "")).strip(),
            "source": str(entry.get("source", "")).strip(),
            "provider": str(entry.get("provider", "")).strip(),
            "interface_type": str(entry.get("interface_type", "")).strip(),
            "endpoint_origin": sanitize_origin(str(entry.get("base_url", ""))),
            "dimension": int(entry.get("dimension") or 0) if role.startswith("embedding_") else None,
            "api_key_present": bool(str(entry.get("api_key", "")).strip()),
            "is_real_model": bool(entry.get("is_real_model", True)),
        }

    summary = {
        "config_loaded": True,
        "compatible_vs_incompatible_distinct": True,
        "roles": sanitized_roles,
    }
    return raw, summary


def collect_secret_values(model_config: dict | None) -> list[str]:
    secrets_list: list[str] = []
    if not isinstance(model_config, dict):
        return secrets_list
    for role in ("chat", "embedding_compatible", "embedding_incompatible", "rerank", "vlm"):
        entry = model_config.get(role)
        if isinstance(entry, dict):
            key = str(entry.get("api_key", "")).strip()
            if key:
                secrets_list.append(key)
    return secrets_list


def inspect_source_root(source_root: Path) -> dict:
    """Inspect a local source checkout (read-only) for release gates and contract hashes."""
    root = source_root.resolve()
    info: dict = {
        "source_root": str(root),
        "exists": root.is_dir(),
        "git_head": None,
        "git_dirty": None,
        "scoped_retrieval_wired": None,
        "contract_sha256": {},
    }
    if not root.is_dir():
        return info

    try:
        head = subprocess.check_output(
            ["git", "rev-parse", "HEAD"], cwd=root, text=True, stderr=subprocess.DEVNULL
        ).strip()
        status = subprocess.check_output(
            ["git", "status", "--porcelain"], cwd=root, text=True, stderr=subprocess.DEVNULL
        ).strip()
        info["git_head"] = head
        info["git_dirty"] = bool(status)
    except Exception:
        pass

    ks_file = root / "internal/handler/session/knowledge_scope.go"
    routes_chat_file = root / "internal/router/routes_chat.go"
    fe_scope_file = root / "frontend/src/types/knowledgeScope.ts"
    info["backend_knowledge_scope_present"] = ks_file.is_file()
    info["frontend_knowledge_scope_present"] = fe_scope_file.is_file()
    catalog_present = False
    for fpath in (ks_file, routes_chat_file):
        if fpath.is_file() and "/knowledge-scope/catalog" in fpath.read_text(encoding="utf-8", errors="replace"):
            catalog_present = True
            break
    info["catalog_route_present"] = catalog_present

    if ks_file.is_file():
        text = ks_file.read_text(encoding="utf-8", errors="replace")
        m_const = re.search(r"const\s+scopedRetrievalWired\s*=\s*(true|false)\b", text)
        m_env = re.search(r'KNOWHUB_WEB_KNOWLEDGE_SCOPE_ENABLED', text)
        if m_env:
            info["scoped_retrieval_gate_mode"] = "startup_env_KNOWHUB_WEB_KNOWLEDGE_SCOPE_ENABLED_default_off"
            info["scoped_retrieval_wired"] = "env_gated_default_off"
        elif m_const:
            info["scoped_retrieval_gate_mode"] = "compile_const"
            info["scoped_retrieval_wired"] = m_const.group(1) == "true"

    contract_paths = (
        "internal/types/knowledge_scope.go",
        "internal/handler/session/knowledge_scope.go",
        "internal/handler/session/qa.go",
        "internal/application/service/session_web_knowledge.go",
        "internal/application/service/message_web_access.go",
        "internal/router/routes_chat.go",
        "internal/router/web_message_documents.go",
        "internal/router/files.go",
    )
    for rel in contract_paths:
        fp = root / rel
        if fp.is_file():
            info["contract_sha256"][rel] = hashlib.sha256(fp.read_bytes()).hexdigest()
    return info


class LiveHTTPClient:
    """Zero-proxy loopback HTTP + SSE + MCP client for isolated acceptance."""

    def __init__(self, base_url: str, secrets_to_redact: list[str] | None = None):
        parsed = urllib.parse.urlsplit(base_url)
        if parsed.scheme not in ("http", "https") or parsed.hostname not in ("127.0.0.1", "localhost"):
            raise ValueError("LiveHTTPClient only permits loopback base URLs (127.0.0.1 / localhost)")
        self.base_url = base_url.rstrip("/")
        self._parsed = parsed
        self._opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
        self._secrets = list(secrets_to_redact or [])

    def add_secret(self, value: str) -> None:
        if value and value not in self._secrets:
            self._secrets.append(value)

    def request_json(
        self,
        method: str,
        path: str,
        *,
        body: dict | list | None = None,
        token: str | None = None,
        headers: dict[str, str] | None = None,
        raw_bytes: bytes | None = None,
        timeout: int = 90,
    ) -> dict:
        hdrs = {"Accept": "application/json"}
        if raw_bytes is None and body is not None:
            hdrs["Content-Type"] = "application/json"
            payload = json.dumps(body).encode("utf-8")
        else:
            payload = raw_bytes
        if token:
            hdrs["Authorization"] = "Bearer " + token
        if headers:
            hdrs.update(headers)
        req = urllib.request.Request(self.base_url + path, data=payload, headers=hdrs, method=method)
        t0 = time.monotonic()
        try:
            with self._opener.open(req, timeout=timeout) as resp:
                status = resp.status
                data = resp.read(8 * 1024 * 1024)
                resp_headers = dict(resp.headers)
        except urllib.error.HTTPError as exc:
            status = exc.code
            data = exc.read(512 * 1024)
            resp_headers = dict(exc.headers)
        elapsed_ms = round((time.monotonic() - t0) * 1000, 2)
        try:
            parsed_body = json.loads(data.decode("utf-8", "replace")) if data else {}
        except ValueError:
            parsed_body = {"raw_text": redact_text(data.decode("utf-8", "replace")[:4096], self._secrets)}
        return {
            "status": status,
            "body": parsed_body,
            "headers": resp_headers,
            "elapsed_ms": elapsed_ms,
        }

    def request_raw(
        self,
        method: str,
        path: str,
        *,
        token: str | None = None,
        headers: dict[str, str] | None = None,
        timeout: int = 60,
    ) -> dict:
        hdrs = dict(headers or {})
        if token:
            hdrs["Authorization"] = "Bearer " + token
        req = urllib.request.Request(self.base_url + path, headers=hdrs, method=method)
        t0 = time.monotonic()
        try:
            with self._opener.open(req, timeout=timeout) as resp:
                status = resp.status
                data = resp.read(4 * 1024 * 1024)
                resp_headers = dict(resp.headers)
        except urllib.error.HTTPError as exc:
            status = exc.code
            data = exc.read(65536)
            resp_headers = dict(exc.headers)
        return {
            "status": status,
            "bytes_len": len(data),
            "sha256": hashlib.sha256(data).hexdigest(),
            "content_type": resp_headers.get("Content-Type", ""),
            "elapsed_ms": round((time.monotonic() - t0) * 1000, 2),
        }

    def upload_file(
        self,
        path: str,
        filename: str,
        content: bytes,
        *,
        token: str,
        content_type: str = "application/octet-stream",
        extras: dict[str, str] | None = None,
        timeout: int = 120,
    ) -> dict:
        boundary = "CrossWorkspaceLive" + uuid.uuid4().hex
        parts: list[bytes] = []
        for key, val in (extras or {}).items():
            parts.append(
                f"--{boundary}\r\nContent-Disposition: form-data; name=\"{key}\"\r\n\r\n{val}\r\n".encode("utf-8")
            )
        parts.append(
            (
                f"--{boundary}\r\n"
                f"Content-Disposition: form-data; name=\"file\"; filename=\"{filename}\"\r\n"
                f"Content-Type: {content_type}\r\n\r\n"
            ).encode("utf-8")
        )
        parts.append(content)
        parts.append(f"\r\n--{boundary}--\r\n".encode("utf-8"))
        return self.request_json(
            "POST",
            path,
            token=token,
            headers={"Content-Type": f"multipart/form-data; boundary={boundary}"},
            raw_bytes=b"".join(parts),
            timeout=timeout,
        )

    def stream_sse(
        self,
        method: str,
        path: str,
        *,
        body: dict | None = None,
        token: str | None = None,
        headers: dict[str, str] | None = None,
        timeout: int = 180,
    ) -> dict:
        """Send an HTTP request expecting text/event-stream (or JSON error) and collect events."""
        host = self._parsed.hostname or "127.0.0.1"
        port = self._parsed.port or (443 if self._parsed.scheme == "https" else 80)
        conn_cls = http.client.HTTPSConnection if self._parsed.scheme == "https" else http.client.HTTPConnection
        conn = conn_cls(host, port, timeout=timeout)
        hdrs = {
            "Accept": "text/event-stream, application/json",
            "Cache-Control": "no-cache",
        }
        payload = None
        if body is not None:
            hdrs["Content-Type"] = "application/json"
            payload = json.dumps(body).encode("utf-8")
        if token:
            hdrs["Authorization"] = "Bearer " + token
        if headers:
            hdrs.update(headers)
        t0 = time.monotonic()
        ttfb_ms = None
        events = []
        answer_chunks = []
        references = []
        message_id = None
        error_events = []
        try:
            conn.request(method, path, body=payload, headers=hdrs)
            resp = conn.getresponse()
            status = resp.status
            ctype = resp.getheader("Content-Type", "")
            if status != 200 or "text/event-stream" not in ctype.lower():
                raw = resp.read(512 * 1024)
                elapsed_ms = round((time.monotonic() - t0) * 1000, 2)
                try:
                    parsed_err = json.loads(raw.decode("utf-8", "replace")) if raw else {}
                except ValueError:
                    parsed_err = {"raw_text": redact_text(raw.decode("utf-8", "replace")[:2048], self._secrets)}
                return {
                    "status": status,
                    "content_type": ctype,
                    "body": parsed_err,
                    "events": [],
                    "answer_text": "",
                    "references": [],
                    "message_id": None,
                    "error_events": [],
                    "ttfb_ms": elapsed_ms,
                    "total_ms": elapsed_ms,
                }

            cur_event = None
            cur_data: list[str] = []
            while True:
                raw_line = resp.readline()
                if not raw_line:
                    break
                if ttfb_ms is None:
                    ttfb_ms = round((time.monotonic() - t0) * 1000, 2)
                line = raw_line.decode("utf-8", "replace").rstrip("\r\n")
                if line == "":
                    if cur_data:
                        data_str = "\n".join(cur_data)
                        parsed_data = data_str
                        try:
                            parsed_data = json.loads(data_str)
                        except ValueError:
                            pass
                        evt_obj = {"event": cur_event or "message", "data": parsed_data}
                        events.append(evt_obj)
                        if isinstance(parsed_data, dict):
                            rtype = parsed_data.get("response_type") or cur_event
                            if parsed_data.get("id") and not message_id:
                                message_id = parsed_data.get("id")
                            if parsed_data.get("assistant_message_id") and not message_id:
                                message_id = parsed_data.get("assistant_message_id")
                            if rtype in ("answer", "agent_final_answer") and isinstance(parsed_data.get("content"), str):
                                answer_chunks.append(parsed_data["content"])
                            if isinstance(parsed_data.get("knowledge_references"), list):
                                references.extend(parsed_data["knowledge_references"])
                            if isinstance(parsed_data.get("references"), list):
                                references.extend(parsed_data["references"])
                            if rtype == "error" or parsed_data.get("error"):
                                error_events.append(parsed_data)
                    cur_event = None
                    cur_data = []
                    continue
                if line.startswith("event:"):
                    cur_event = line[6:].strip()
                elif line.startswith("data:"):
                    cur_data.append(line[5:].lstrip())
            total_ms = round((time.monotonic() - t0) * 1000, 2)
            return {
                "status": status,
                "content_type": ctype,
                "events_count": len(events),
                "answer_text": "".join(answer_chunks),
                "references": references,
                "message_id": message_id,
                "error_events": error_events,
                "ttfb_ms": ttfb_ms if ttfb_ms is not None else total_ms,
                "total_ms": total_ms,
            }
        finally:
            conn.close()

    def _parse_mcp_payload(self, resp: dict) -> dict:
        """Extract a JSON-RPC object from JSON or Streamable-HTTP SSE bodies."""
        body = resp.get("body")
        if isinstance(body, dict) and "raw_text" in body and body.get("raw_text"):
            raw = body["raw_text"]
            decoded = []
            for line in raw.splitlines():
                line = line.strip()
                if not line.startswith("data:"):
                    continue
                payload = line[5:].strip()
                if not payload or payload == "[DONE]":
                    continue
                try:
                    decoded.append(json.loads(payload))
                except ValueError:
                    continue
            if len(decoded) == 1:
                body = decoded[0]
            elif decoded:
                # Prefer the final object carrying a JSON-RPC result/error/id.
                body = next(
                    (d for d in reversed(decoded) if isinstance(d, dict) and ("result" in d or "error" in d)),
                    decoded[-1],
                )
        if not isinstance(body, dict):
            body = {}
        out = {
            "status": resp.get("status"),
            "elapsed_ms": resp.get("elapsed_ms"),
            "body": body,
            "error": None,
            "result": None,
        }
        if isinstance(body.get("error"), dict):
            err = body["error"]
            out["error"] = {
                "code": err.get("code"),
                "message": str(err.get("message", ""))[:500],
            }
        if "result" in body:
            out["result"] = body["result"]
        return out

    def mcp_call(
        self,
        path: str,
        *,
        api_key: str,
        tool_name: str | None = None,
        arguments: dict | None = None,
        method: str = "tools/call",
        tenant_id: int | None = None,
    ) -> dict:
        """Call the isolated Personal MCP endpoint through loopback.

        Personal MCP authenticates the API key as a Bearer token on initialize
        and on every JSON-RPC request; the server itself moves it to the
        internal X-API-Key slot. Responses may be JSON or text/event-stream.
        """
        headers = {
            "Accept": "application/json, text/event-stream",
            "MCP-Protocol-Version": "2024-11-05",
            "Authorization": "Bearer " + api_key,
        }
        if tenant_id:
            headers["X-Tenant-ID"] = str(tenant_id)
        init_resp = self.request_json(
            "POST",
            path,
            body={
                "jsonrpc": "2.0",
                "id": 1,
                "method": "initialize",
                "params": {
                    "protocolVersion": "2024-11-05",
                    "capabilities": {},
                    "clientInfo": {"name": "cross-workspace-live-qa", "version": "1.0"},
                },
            },
            headers=headers,
        )
        if init_resp["status"] != 200:
            return {"stage": "initialize", **self._parse_mcp_payload(init_resp)}
        mcp_sid = next(
            (v for k, v in init_resp["headers"].items() if k.lower() == "mcp-session-id"),
            None,
        )
        if mcp_sid:
            headers["Mcp-Session-Id"] = mcp_sid
        notif = self.request_json(
            "POST",
            path,
            body={"jsonrpc": "2.0", "method": "notifications/initialized"},
            headers=headers,
        )
        if notif["status"] not in (200, 202, 204):
            return {"stage": "initialized", **self._parse_mcp_payload(notif)}
        rpc_params: dict = {}
        if method == "tools/call":
            rpc_params = {"name": tool_name, "arguments": arguments or {}}
        elif method == "tools/list":
            rpc_params = {}
        elif method == "ping":
            rpc_params = {}
        final = self.request_json(
            "POST",
            path,
            body={"jsonrpc": "2.0", "id": 2, "method": method, "params": rpc_params},
            headers=headers,
        )
        parsed = self._parse_mcp_payload(final)
        parsed["stage"] = method
        parsed["initialize_result"] = self._parse_mcp_payload(init_resp).get("result")
        return parsed
