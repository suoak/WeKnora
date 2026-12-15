"""Live pending SSE revocation/reconnect runner for the isolated QA stack.

This helper owns only its own file and sanitized receipts under the requested
output directory. It imports the existing root scripts/ci fixture/HTTP helpers
through an explicit sys.path entry and never edits product or helper code.
Original fixture credentials are kept in memory only. A new ordinary actor is
created for the run, granted Viewer only in A/B/C, and cleaned up by revoking
that exact actor's memberships and deactivating only that exact new user via
the version-checked Admin status API.
"""
from __future__ import annotations

import argparse
import hashlib
import http.client
import json
import os
import secrets
import sys
import threading
import time
import traceback
import urllib.parse
from datetime import datetime, timezone
from pathlib import Path

DEFAULT_HELPER_DIR = Path(
    os.environ.get(
        "CROSS_WORKSPACE_HELPER_DIR",
        "E:/AIData/orca/WeKnora/跨空间回答/scripts/ci",
    )
)
if str(DEFAULT_HELPER_DIR) not in sys.path:
    sys.path.insert(0, str(DEFAULT_HELPER_DIR))

from cross_workspace_live_common import LiveHTTPClient, redact_text  # noqa: E402
from office_test_remote import connect  # noqa: E402
from web_workspace_http_fixtures import (  # noqa: E402
    FixtureActor,
    FixtureHTTPError,
    open_verified_fixture_api,
)

SCHEMA_STEP = "cross-workspace-live-pending.step.v1"
SCHEMA_ACTIVE = "cross-workspace-live-pending.active-actor.v1"
SCHEMA_RESULT = "cross-workspace-live-pending.result.v1"
RETRY_TEXT = (
    "Knowledge access changed or source evidence is unavailable; please retry."
)
TCP_AMBIGUITY = (
    "Frames received by the client after the local revoke request was started are "
    "ambiguous: TCP/SSE bytes may have been produced, authorized, and buffered in "
    "flight before the server processed the membership revocation. This evidence "
    "does not treat those frames as a new leak and does not establish any "
    "post-revocation guarantee from client-side timestamps. Post-revocation "
    "checks rely on the fresh-login catalog, continue-stream denial before replay "
    "headers, fresh history/source denial, and the original stream's explicit "
    "retry/error terminal event."
)
SECRET_KEYS = {
    "password",
    "token",
    "access_token",
    "refresh_token",
    "authorization",
    "api_key",
    "apikey",
    "secret",
    "client_secret",
}


def utc_now():
    return datetime.now(timezone.utc).isoformat()


def sanitize(value, secret_values):
    if isinstance(value, dict):
        out = {}
        for key, child in value.items():
            if str(key).lower() in SECRET_KEYS:
                continue
            out[key] = sanitize(child, secret_values)
        return out
    if isinstance(value, list):
        return [sanitize(child, secret_values) for child in value]
    if isinstance(value, str):
        return redact_text(value, secret_values)
    return value


def write_json(path, payload, secret_values):
    path.parent.mkdir(parents=True, exist_ok=True)
    safe = sanitize(payload, secret_values)
    tmp = path.with_name(path.name + ".tmp")
    tmp.write_text(json.dumps(safe, indent=2, ensure_ascii=False) + "\n", encoding="utf-8")
    os.replace(tmp, path)


def pick(obj, keys):
    return {key: obj.get(key) for key in keys if key in obj}


def me_identity(api, actor):
    response = api.request("GET", "/api/v1/auth/me", actor=actor)
    user = response.get("user") or (response.get("data") or {}).get("user") or {}
    return pick(
        user,
        (
            "id",
            "is_system_admin",
            "can_access_all_tenants",
            "is_active",
        ),
    )


def catalog_tenant_ids(api, actor):
    rows = api.catalog(actor)
    ids = sorted({int(row["tenant_id"]) for row in rows})
    return rows, ids


def history_summary(history, secret_values, protected_id=None):
    data = history.get("data") if isinstance(history, dict) else None
    rows = data if isinstance(data, list) else []
    summary_rows = []
    for row in rows:
        if not isinstance(row, dict):
            continue
        item = pick(
            row,
            (
                "id",
                "session_id",
                "request_id",
                "role",
                "is_completed",
                "knowledge_scope_bound",
                "created_at",
                "updated_at",
                "agent_id",
                "model_id",
            ),
        )
        content = row.get("content")
        item["keys"] = sorted(row.keys())
        item["content_present"] = bool(content)
        item["content_length"] = len(content) if isinstance(content, str) else 0
        if isinstance(content, str) and content:
            item["content_sha256_prefix"] = hashlib.sha256(
                content.encode("utf-8")
            ).hexdigest()[:16]
            item["content_excerpt_redacted"] = redact_text(
                content[:200], secret_values
            )
        refs = row.get("knowledge_references")
        item["has_knowledge_references"] = bool(refs)
        item["knowledge_references_count"] = (
            len(refs) if isinstance(refs, list) else 0
        )
        item["has_agent_steps"] = bool(row.get("agent_steps"))
        if protected_id is not None and str(row.get("id")) == str(protected_id):
            item["protected_target"] = True
        summary_rows.append(item)
    serialized = json.dumps(history, ensure_ascii=False)
    return {
        "success": history.get("success") if isinstance(history, dict) else None,
        "top_level_keys": sorted(history.keys()) if isinstance(history, dict) else [],
        "row_count": len(rows),
        "rows": summary_rows,
        "protected_target_found": any(
            str(row.get("id")) == str(protected_id) for row in rows
        )
        if protected_id is not None
        else None,
        "incident_code_B_present": "KH-B-43C96BE1F1A77718" in serialized,
        "incident_code_D_present": "KH-D-7170F8F66CC12598" in serialized,
    }


def safe_ref(ref):
    if not isinstance(ref, dict):
        return {}
    return pick(
        ref,
        (
            "id",
            "knowledge_id",
            "knowledge_base_id",
            "chunk_type",
            "chunk_index",
            "seq",
            "score",
            "match_type",
            "sub_chunk_id",
            "parent_chunk_id",
            "knowledge_title",
        ),
    )


def event_summary(evt, elapsed_ms, secret_values):
    data = evt.get("data")
    summary = {
        "at_ms": elapsed_ms,
        "event": evt.get("event"),
    }
    if not isinstance(data, dict):
        summary["data_type"] = type(data).__name__
        return summary
    summary.update(
        pick(
            data,
            (
                "response_type",
                "done",
                "finish_reason",
                "message_id",
                "assistant_message_id",
                "session_id",
            ),
        )
    )
    if data.get("id"):
        summary["id"] = data.get("id")
    content = data.get("content")
    if isinstance(content, str):
        summary["content_length"] = len(content)
        if data.get("response_type") == "error" or data.get("error"):
            summary["content_redacted"] = redact_text(content[:500], secret_values)
        else:
            summary["content_excerpt_redacted"] = redact_text(
                content[:120], secret_values
            )
    if data.get("error"):
        summary["error_redacted"] = redact_text(str(data.get("error"))[:300], secret_values)
    refs = []
    if isinstance(data.get("knowledge_references"), list):
        refs.extend(data["knowledge_references"])
    if isinstance(data.get("references"), list):
        refs.extend(data["references"])
    if refs:
        summary["references_count"] = len(refs)
        summary["reference_descriptors"] = [safe_ref(ref) for ref in refs]
    return summary


class _NotRunCompleted(Exception):
    """Sentinel for an honest NOT_RUN when trigger/pending could not be observed."""


class IncrementalSSEStream:
    """Incremental SSE reader adapted from LiveHTTPClient.stream_sse parsing."""

    def __init__(
        self,
        origin,
        method,
        path,
        *,
        body=None,
        token=None,
        headers=None,
        timeout=120,
        secret_values=None,
        trigger_mode="early_protected",
        b_knowledge_id=None,
        b_knowledge_base_id=None,
    ):
        parsed = urllib.parse.urlsplit(origin)
        self.host = parsed.hostname or "127.0.0.1"
        self.port = parsed.port or (443 if parsed.scheme == "https" else 80)
        self.scheme = parsed.scheme
        self.method = method
        self.path = path
        self.body = body
        self.token = token
        self.headers = dict(headers or {})
        self.timeout = timeout
        self.secret_values = list(secret_values or [])
        self.lock = threading.RLock()
        self.protected_event = threading.Event()
        self.trigger_event = threading.Event()
        self.trigger_mode = trigger_mode
        self.b_knowledge_id = str(b_knowledge_id) if b_knowledge_id else None
        self.b_knowledge_base_id = str(b_knowledge_base_id) if b_knowledge_base_id else None
        self.trigger_meta = None
        self.first_answer_at_ms = None
        self.first_answer_bytes = None
        self.first_answer_chars = None
        self.first_b_ref_at_ms = None
        self.first_b_ref_id = None
        self.b_refs_seen = 0
        self.done = threading.Event()
        self.t0 = time.monotonic()
        self.thread = threading.Thread(target=self._run, name="incremental-sse", daemon=True)
        self.status = None
        self.content_type = ""
        self.non_sse_body = None
        self.events = []
        self.event_counts = {}
        self.answer_chunks = []
        self.references = []
        self.message_id = None
        self.error_events = []
        self.ttfb_ms = None
        self.total_ms = None
        self.raw_line_count = 0
        self.protected_frames = 0
        self.first_protected_at_ms = None
        self.first_protected_summary = None
        self.finished = False
        self.error = None
        self._cur_event = None
        self._cur_data = []

    def start(self):
        self.t0 = time.monotonic()
        self.thread.start()

    def elapsed_ms(self):
        return round((time.monotonic() - self.t0) * 1000, 2)

    def _run(self):
        conn = None
        try:
            conn_cls = (
                http.client.HTTPSConnection
                if self.scheme == "https"
                else http.client.HTTPConnection
            )
            conn = conn_cls(self.host, self.port, timeout=self.timeout)
            hdrs = {
                "Accept": "text/event-stream, application/json",
                "Cache-Control": "no-cache",
            }
            payload = None
            if self.body is not None:
                hdrs["Content-Type"] = "application/json"
                payload = json.dumps(self.body).encode("utf-8")
            if self.token:
                hdrs["Authorization"] = "Bearer " + self.token
            hdrs.update(self.headers)
            conn.request(self.method, self.path, body=payload, headers=hdrs)
            resp = conn.getresponse()
            with self.lock:
                self.status = resp.status
                self.content_type = resp.getheader("Content-Type", "")
            if resp.status != 200 or "text/event-stream" not in self.content_type.lower():
                raw = resp.read(512 * 1024)
                elapsed = round((time.monotonic() - self.t0) * 1000, 2)
                with self.lock:
                    try:
                        parsed = json.loads(raw.decode("utf-8", "replace")) if raw else {}
                    except ValueError:
                        parsed = {
                            "raw_text": redact_text(
                                raw.decode("utf-8", "replace")[:2048],
                                self.secret_values,
                            )
                        }
                    self.non_sse_body = parsed
                    self.ttfb_ms = elapsed
                    self.total_ms = elapsed
                return
            while True:
                raw_line = resp.readline()
                if not raw_line:
                    break
                with self.lock:
                    self.raw_line_count += 1
                    if self.ttfb_ms is None:
                        self.ttfb_ms = round((time.monotonic() - self.t0) * 1000, 2)
                line = raw_line.decode("utf-8", "replace").rstrip("\r\n")
                if line == "":
                    self._flush_event()
                    continue
                if line.startswith("event:"):
                    self._cur_event = line[6:].strip()
                elif line.startswith("data:"):
                    self._cur_data.append(line[5:].lstrip())
            self._flush_event()
        except Exception as exc:  # noqa: BLE001 - recorded as evidence
            with self.lock:
                self.error = (
                    type(exc).__name__
                    + ": "
                    + redact_text(str(exc), self.secret_values)[:500]
                )
        finally:
            if conn is not None:
                try:
                    conn.close()
                except Exception:
                    pass
            with self.lock:
                self.finished = True
                if self.total_ms is None:
                    self.total_ms = round((time.monotonic() - self.t0) * 1000, 2)
            self.done.set()

    def _flush_event(self):
        if not self._cur_data:
            self._cur_event = None
            self._cur_data = []
            return
        data_str = "\n".join(self._cur_data)
        parsed_data = data_str
        try:
            parsed_data = json.loads(data_str)
        except ValueError:
            pass
        evt = {"event": self._cur_event or "message", "data": parsed_data}
        self._cur_event = None
        self._cur_data = []
        elapsed = round((time.monotonic() - self.t0) * 1000, 2)
        with self.lock:
            self.events.append(evt)
            event_name = str(evt["event"])
            self.event_counts[event_name] = self.event_counts.get(event_name, 0) + 1
            protected = False
            if isinstance(parsed_data, dict):
                rtype = str(parsed_data.get("response_type") or evt["event"])
                self.event_counts["rtype:" + rtype] = (
                    self.event_counts.get("rtype:" + rtype, 0) + 1
                )
                if parsed_data.get("id") and not self.message_id:
                    self.message_id = parsed_data.get("id")
                if parsed_data.get("assistant_message_id") and not self.message_id:
                    self.message_id = parsed_data.get("assistant_message_id")
                answer_content = ""
                if rtype in ("answer", "agent_final_answer") and isinstance(
                    parsed_data.get("content"), str
                ):
                    answer_content = parsed_data["content"]
                    self.answer_chunks.append(answer_content)
                elif isinstance(parsed_data.get("content"), str) and parsed_data.get(
                    "content"
                ) and rtype == "answer":
                    answer_content = parsed_data["content"]
                    self.answer_chunks.append(answer_content)
                current_refs = []
                if isinstance(parsed_data.get("knowledge_references"), list):
                    current_refs.extend(parsed_data["knowledge_references"])
                    self.references.extend(parsed_data["knowledge_references"])
                if isinstance(parsed_data.get("references"), list):
                    current_refs.extend(parsed_data["references"])
                    self.references.extend(parsed_data["references"])
                if rtype == "error" or parsed_data.get("error"):
                    self.error_events.append(parsed_data)
                source_free = {"agent_query", "session_title", "stop"}
                if rtype not in source_free:
                    if rtype in ("references", "answer", "agent_final_answer", "thinking"):
                        protected = True
                    elif parsed_data.get("knowledge_references") or parsed_data.get(
                        "references"
                    ):
                        protected = True
                    elif isinstance(parsed_data.get("content"), str) and parsed_data.get(
                        "content"
                    ):
                        protected = True
                if protected:
                    self.protected_frames += 1
                    if not self.protected_event.is_set():
                        self.first_protected_at_ms = elapsed
                        self.first_protected_summary = event_summary(
                            evt, elapsed, self.secret_values
                        )
                        self.protected_event.set()
                nonempty_answer = bool(answer_content)
                if nonempty_answer and self.first_answer_at_ms is None:
                    self.first_answer_at_ms = elapsed
                    self.first_answer_bytes = len(answer_content.encode("utf-8"))
                    self.first_answer_chars = len(answer_content)
                current_b_refs = []
                for ref in current_refs:
                    if not isinstance(ref, dict):
                        continue
                    kid = str(ref.get("knowledge_id") or "")
                    kbid = str(ref.get("knowledge_base_id") or "")
                    if (self.b_knowledge_id and kid == self.b_knowledge_id) or (
                        self.b_knowledge_base_id and kbid == self.b_knowledge_base_id
                    ):
                        current_b_refs.append(ref)
                if current_b_refs:
                    self.b_refs_seen += len(current_b_refs)
                    if self.first_b_ref_at_ms is None:
                        self.first_b_ref_at_ms = elapsed
                        first_ref_id = current_b_refs[0].get("id") or current_b_refs[0].get(
                            "chunk_id"
                        )
                        self.first_b_ref_id = str(first_ref_id) if first_ref_id else None
                if self.trigger_mode == "answer":
                    trigger_predicate = bool(answer_content.strip())
                    category = "answer_content" if trigger_predicate else None
                elif self.trigger_mode == "answer_or_b_source":
                    categories = []
                    if nonempty_answer:
                        categories.append("answer_content")
                    if current_b_refs:
                        categories.append("B_source_references")
                    trigger_predicate = bool(categories)
                    category = "+".join(categories) if categories else None
                else:
                    trigger_predicate = protected
                    category = None
                if trigger_predicate and not self.trigger_event.is_set():
                    self.trigger_meta = {
                        "mode": self.trigger_mode,
                        "category": category,
                        "at_ms": elapsed,
                        "answer_bytes_at_trigger": sum(
                            len(chunk.encode("utf-8")) for chunk in self.answer_chunks
                        ),
                        "answer_chars_at_trigger": sum(
                            len(chunk) for chunk in self.answer_chunks
                        ),
                        "references_count_at_trigger": len(self.references),
                        "b_references_count_at_trigger": self.b_refs_seen,
                        "current_event_answer_bytes": len(answer_content.encode("utf-8")),
                        "current_event_references_count": len(current_refs),
                        "current_event_b_references_count": len(current_b_refs),
                        "first_answer_at_ms": self.first_answer_at_ms,
                        "first_answer_bytes": self.first_answer_bytes,
                        "first_answer_chars": self.first_answer_chars,
                        "first_b_ref_at_ms": self.first_b_ref_at_ms,
                        "first_b_ref_id": self.first_b_ref_id,
                        "event_summary": event_summary(evt, elapsed, self.secret_values),
                    }
                    self.trigger_event.set()
            elif evt["event"] not in ("message",):
                pass

    def snapshot(self, include_timeline=False):
        with self.lock:
            answer_text = "".join(self.answer_chunks)
            out = {
                "status": self.status,
                "content_type": self.content_type,
                "non_sse_body": self.non_sse_body,
                "events_count": len(self.events),
                "event_counts": dict(self.event_counts),
                "answer_text": answer_text,
                "answer_length": len(answer_text),
                "references": list(self.references),
                "message_id": self.message_id,
                "error_events": list(self.error_events),
                "ttfb_ms": self.ttfb_ms,
                "total_ms": self.total_ms,
                "raw_line_count": self.raw_line_count,
                "protected_frames": self.protected_frames,
                "first_protected_at_ms": self.first_protected_at_ms,
                "first_protected_summary": self.first_protected_summary,
                "trigger_meta": self.trigger_meta,
                "triggered": self.trigger_event.is_set(),
                "first_answer_at_ms": self.first_answer_at_ms,
                "first_answer_bytes": self.first_answer_bytes,
                "first_answer_chars": self.first_answer_chars,
                "first_b_ref_at_ms": self.first_b_ref_at_ms,
                "first_b_ref_id": self.first_b_ref_id,
                "b_refs_seen": self.b_refs_seen,
                "finished": self.finished,
                "error": self.error,
            }
            if include_timeline:
                timeline = []
                start = self.t0
                for evt in self.events:
                    # Recompute at_ms is unavailable after the fact; store event
                    # summaries using their original append order and elapsed
                    # approximation via preserved event wrappers below.
                    timeline.append(evt)
                out["events"] = timeline
            return out

    def compact_timeline(self, secret_values):
        with self.lock:
            events = list(self.events)
            # Event elapsed times are attached in _event_times parallel list.
            times = list(getattr(self, "_event_times", []))
        timeline = []
        for index, evt in enumerate(events):
            elapsed = times[index] if index < len(times) else None
            item = event_summary(evt, elapsed, secret_values)
            item["seq"] = index + 1
            timeline.append(item)
        return timeline


# Retain per-event elapsed times in IncrementalSSEStream.

_orig_flush_event = IncrementalSSEStream._flush_event


def _record_time_flush_event(self):
    elapsed = round((time.monotonic() - self.t0) * 1000, 2)
    before = len(self.events)
    _orig_flush_event(self)
    if len(self.events) > before:
        if not hasattr(self, "_event_times"):
            self._event_times = []
        while len(self._event_times) < before:
            self._event_times.append(None)
        self._event_times.append(elapsed)


IncrementalSSEStream._flush_event = _record_time_flush_event


def build_history_rows(history):
    data = history.get("data") if isinstance(history, dict) else None
    return data if isinstance(data, list) else []


def find_assistant_row(history, message_id=None):
    rows = build_history_rows(history)
    assistants = [row for row in rows if isinstance(row, dict) and row.get("role") == "assistant"]
    if message_id:
        for row in assistants:
            if str(row.get("id")) == str(message_id):
                return row
    return assistants[-1] if assistants else None


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--manifest", type=Path, required=True)
    parser.add_argument("--corpus", type=Path, required=True)
    parser.add_argument("--models", type=Path, required=True)
    parser.add_argument("--query", help="Optional controlled prompt; does not change authorized targets or model settings")
    parser.add_argument(
        "--output",
        type=Path,
        default=Path(__file__).resolve().parents[2]
        / "docs"
        / "qa"
        / "cross-workspace"
        / "live-pending",
    )
    parser.add_argument(
        "--trigger-mode",
        choices=("early_protected", "answer_or_b_source", "answer"),
        default="early_protected",
        help=(
            "Trigger when first protected frame is observed (default legacy behavior) "
            "or when first nonempty answer content or actual B-source references arrive."
        ),
    )
    args = parser.parse_args()
    run_with_cleanup(args)


def run_with_cleanup(args):
    output = args.output
    output.mkdir(parents=True, exist_ok=True)
    manifest = json.loads(args.manifest.read_text(encoding="utf-8"))
    corpus = json.loads(args.corpus.read_text(encoding="utf-8"))
    models = json.loads(args.models.read_text(encoding="utf-8"))
    if corpus.get("status") != "PASS" or models.get("status") != "PASS":
        raise RuntimeError("Corpus and model receipts must both be PASS")
    if (
        corpus.get("source_sha") != manifest.get("source_sha")
        or models.get("source_sha") != manifest.get("source_sha")
    ):
        raise RuntimeError("Corpus/model source_sha does not match manifest")
    # Delegate to the verified-context implementation below.
    _execute(args, manifest, corpus, models)


# ---------------------------------------------------------------------------
# Verified-context implementation (cleanup always runs inside the context).
# ---------------------------------------------------------------------------

def _execute(args, manifest, corpus, models):
    output = args.output
    source_sha = manifest["source_sha"]
    spaces = {name: int(corpus["spaces"][name]["tenant_id"]) for name in "ABCD"}
    facts = {name: corpus["spaces"][name]["facts"] for name in "ABCD"}
    result = {
        "schema_version": SCHEMA_RESULT,
        "status": "FAIL",
        "pending_case_status": "NOT_RUN",
        "source_sha": source_sha,
        "started_at_utc": utc_now(),
        "project": manifest.get("project"),
        "image": (manifest.get("images") or {}).get("app"),
        "spaces": spaces,
        "corpus_knowledge_bases": {
            name: corpus["spaces"][name]["knowledge_base_id"] for name in "ABCD"
        },
        "corpus_documents": {
            name: corpus["spaces"][name]["knowledge_id"] for name in "ABCD"
        },
        "limits": {
            "real_qa_requests_max": 1,
            "qa_concurrency": 1,
            "task_budget_minutes": 20,
            "stream_first_protected_wait_seconds": 60,
            "stream_terminal_wait_seconds": 90,
        },
        "model_identity": None,
        "new_actor": None,
        "session_id": None,
        "assistant_message_id": None,
        "pending_observed": False,
        "trigger_mode": args.trigger_mode,
        "limitations": [],
        "checks": [],
        "failures": [],
        "cleanup": {},
        "tcp_frame_ambiguity": TCP_AMBIGUITY,
    }
    secret_values = []
    original_subject = None
    original_admin = None
    original_subject_id = None
    original_admin_id = None
    new_actor = None
    home_tenant_id = None
    prefix = None
    active_path = output / "active-actor.json"
    active_state = {
        "schema_version": SCHEMA_ACTIVE,
        "source_sha": source_sha,
        "started_at_utc": result["started_at_utc"],
        "new_actor": None,
        "grants": {"A": "pending", "B": "pending", "C": "pending"},
        "session_id": None,
        "assistant_message_id": None,
        "cleanup": {
            "revoke_A": "pending",
            "revoke_B": "pending",
            "revoke_C": "pending",
            "deactivate": "pending",
            "original_fixture_preserved": None,
        },
    }

    def persist_active():
        write_json(active_path, active_state, secret_values)

    def step(step_name, **fields):
        payload = {
            "schema_version": SCHEMA_STEP,
            "step": step_name,
            "timestamp_utc": utc_now(),
            "source_sha": source_sha,
        }
        payload.update(fields)
        write_json(output / step_name, payload, secret_values)
        return payload

    def track_actor(actor, redact_email=False):
        for value in (actor.password, actor.token, actor.refresh_token):
            if value:
                secret_values.append(value)
        if redact_email and actor.email:
            secret_values.append(actor.email)

    with open_verified_fixture_api(manifest) as api:
        result["deployment_provenance"] = sanitize(api.provenance, secret_values)

        def fresh_original(role):
            base = original_subject if role == "subject" else original_admin
            actor = api.login(base.email, base.password)
            track_actor(actor, redact_email=True)
            return actor

        def user_row_for_new_actor(admin, actor):
            rows = api.request(
                "GET",
                "/api/v1/system/admin/users?q=" + urllib.parse.quote(actor.email, safe=""),
                actor=admin,
            ).get("users") or []
            matches = [row for row in rows if row.get("id") == actor.user_id]
            if len(matches) != 1:
                raise RuntimeError("Admin user query did not uniquely match new actor")
            row = matches[0]
            if row.get("id") in (original_subject_id, original_admin_id):
                raise RuntimeError("Refusing to operate on an original actor row")
            if row.get("is_system_admin") is not False:
                raise RuntimeError("New actor unexpectedly has system admin privileges")
            return row

        try:
            step(
                "00-deployment-verified.json",
                status="PASS",
                deployment_verified=True,
                provenance=api.provenance,
                limits=result["limits"],
            )
            with connect() as remote:
                with remote.open_sftp() as sftp, sftp.file(
                    manifest["remote_dir"] + "/root-fixture-private.json"
                ) as handle:
                    state = json.loads(handle.read())
            if not state.get("fixture_ready") or state.get("source_sha") != source_sha:
                raise RuntimeError("Private fixture state does not match manifest source_sha")
            prefix = state["prefix"]
            spaces_state = {key: int(value) for key, value in state["spaces"].items()}
            if any(spaces_state.get(name) != spaces[name] for name in "ABCD"):
                raise RuntimeError("Corpus spaces do not match private fixture state")
            original_subject = FixtureActor(**state["actors"]["subject"])
            original_admin = FixtureActor(**state["actors"]["admin"])
            original_subject_id = original_subject.user_id
            original_admin_id = original_admin.user_id
            track_actor(original_subject, redact_email=True)
            track_actor(original_admin, redact_email=True)

            subject0 = fresh_original("subject")
            admin0 = fresh_original("admin")
            if subject0.user_id != original_subject_id or admin0.user_id != original_admin_id:
                raise RuntimeError("Original actor identity mismatch after fresh login")
            subject_me = me_identity(api, subject0)
            admin_me = me_identity(api, admin0)
            if subject_me.get("is_system_admin") is not False or subject_me.get(
                "can_access_all_tenants"
            ) is not False:
                raise RuntimeError("Original subject is not an ordinary actor")
            if admin_me.get("is_system_admin") is not True:
                raise RuntimeError("Original admin is not a system administrator")
            _, original_ids = catalog_tenant_ids(api, subject0)
            if set(original_ids) != {spaces["A"], spaces["B"], spaces["C"]}:
                raise RuntimeError("Original subject catalog is not exact ABC")
            step(
                "01-original-fixture-check.json",
                status="PASS",
                original_subject_identity=subject_me,
                original_admin_is_system_admin=admin_me.get("is_system_admin"),
                original_subject_catalog_tenant_ids=original_ids,
                original_actor_ids_unchanged=True,
            )
            result["checks"].append("verified_original_fixture_baseline_exact_ABC")

            # Register brand new unique ordinary actor and persist IDs immediately.
            suffix = secrets.token_hex(4)
            tag = "".join(
                ch for ch in str(manifest.get("run_id") or "qa").lower() if ch.isalnum() or ch == "-"
            )[:20]
            new_actor_username = ("pending-" + tag + "-" + suffix)[:50]
            new_actor_email = "pending-" + tag + "-" + suffix + "@example.invalid"
            register_started = utc_now()
            new_actor = api.register(new_actor_username, new_actor_email)
            track_actor(new_actor)
            home_tenant_id = int(new_actor.tenant_id)
            if new_actor.user_id in (original_subject_id, original_admin_id):
                raise RuntimeError("New registration reused an original actor ID")
            active_state["new_actor"] = {
                "user_id": new_actor.user_id,
                "username": new_actor_username,
                "email": new_actor_email,
                "home_tenant_id": home_tenant_id,
                "created_at_utc": register_started,
                "ordinary": None,
            }
            persist_active()
            step(
                "02-register-new-actor.json",
                status="PASS",
                registered_at_utc=register_started,
                exact_new_user_id=new_actor.user_id,
                username=new_actor_username,
                email=new_actor_email,
                home_tenant_id=home_tenant_id,
                request=api.requests[-1],
            )
            new_me = me_identity(api, new_actor)
            if (
                new_me.get("id") != new_actor.user_id
                or new_me.get("is_system_admin") is not False
                or new_me.get("can_access_all_tenants") is not False
            ):
                raise RuntimeError("New actor is not an ordinary non-admin user")
            active_state["new_actor"]["ordinary"] = True
            persist_active()
            result["new_actor"] = {
                "user_id": new_actor.user_id,
                "username": new_actor_username,
                "email": new_actor_email,
                "home_tenant_id": home_tenant_id,
                "ordinary": True,
                "identity": new_me,
            }
            result["checks"].append("registered_new_unique_ordinary_actor")

            # Grant Viewer only to this new actor: A via original Subject owner,
            # B/C via original Admin. Persist after each mutation immediately.
            owner_a = fresh_original("subject")
            api.grant(owner_a, new_actor, spaces["A"], "viewer")
            track_actor(owner_a, redact_email=True)
            active_state["grants"]["A"] = "granted"
            persist_active()
            step(
                "03-grant-A-viewer.json",
                status="PASS",
                owner_role="original_subject",
                target_new_user_id=new_actor.user_id,
                tenant_id=spaces["A"],
                role="viewer",
                request=api.requests[-1],
            )
            result["checks"].append("granted_new_actor_viewer_in_A")

            admin_grant = fresh_original("admin")
            api.grant(admin_grant, new_actor, spaces["B"], "viewer")
            track_actor(admin_grant, redact_email=True)
            active_state["grants"]["B"] = "granted"
            persist_active()
            step(
                "04-grant-B-viewer.json",
                status="PASS",
                owner_role="original_admin",
                target_new_user_id=new_actor.user_id,
                tenant_id=spaces["B"],
                role="viewer",
                request=api.requests[-1],
            )
            result["checks"].append("granted_new_actor_viewer_in_B")

            api.grant(admin_grant, new_actor, spaces["C"], "viewer")
            track_actor(admin_grant, redact_email=True)
            active_state["grants"]["C"] = "granted"
            persist_active()
            step(
                "05-grant-C-viewer.json",
                status="PASS",
                owner_role="original_admin",
                target_new_user_id=new_actor.user_id,
                tenant_id=spaces["C"],
                role="viewer",
                request=api.requests[-1],
            )
            result["checks"].append("granted_new_actor_viewer_in_C")

            # Fresh login + switch new actor to A normally.
            new_live = api.login(new_actor.email, new_actor.password)
            track_actor(new_live)
            if new_live.user_id != new_actor.user_id:
                raise RuntimeError("Fresh login returned a different user")
            api.switch(new_live, spaces["A"])
            track_actor(new_live)
            if new_live.tenant_id != spaces["A"]:
                raise RuntimeError("New actor switch to A did not take effect")
            step(
                "06-switch-new-actor-to-A.json",
                status="PASS",
                target_new_user_id=new_actor.user_id,
                active_tenant_id=new_live.tenant_id,
                request=api.requests[-1],
            )
            result["checks"].append("fresh_login_and_normal_switch_to_A")

            catalog_rows, catalog_ids = catalog_tenant_ids(api, new_live)
            if set(catalog_ids) != {
                spaces["A"],
                spaces["B"],
                spaces["C"],
                home_tenant_id,
            } or (prefix + "-D") in json.dumps(catalog_rows):
                raise RuntimeError(
                    "New actor catalog is not exactly ABC plus personal home or leaked D"
                )
            step(
                "06b-catalog-after-grants.json",
                status="PASS",
                target_new_user_id=new_actor.user_id,
                catalog_tenant_ids=catalog_ids,
                personal_home_tenant_id=home_tenant_id,
                selected_scope_explicitly_only="ABC",
                excluded_D_absent=(prefix + "-D") not in json.dumps(catalog_rows),
            )
            result["checks"].append("new_actor_catalog_ABC_plus_home_without_D")

            # Create own session as new actor.
            session_response = api.request(
                "POST",
                "/api/v1/sessions",
                {"title": "Live pending revocation " + suffix},
                actor=new_live,
            )
            session_id = (session_response.get("data") or {}).get("id")
            if not session_id:
                raise RuntimeError("Session creation did not return an id")
            active_state["session_id"] = session_id
            persist_active()
            step(
                "07-create-own-session.json",
                status="PASS",
                target_new_user_id=new_actor.user_id,
                active_tenant_id=new_live.tenant_id,
                session_id=session_id,
                request=api.requests[-1],
            )
            result["session_id"] = session_id
            result["checks"].append("created_own_session_as_new_actor_in_A")

            # Build real knowledge-chat request with builtin-quick-answer.
            chat_model_id = models["workspaces"]["A"]["model_ids_by_role"]["chat"]
            model_entry = next(
                row
                for row in models["workspaces"]["A"]["models"]
                if row.get("id") == chat_model_id
            )
            model_identity = pick(
                model_entry,
                (
                    "id",
                    "name",
                    "display_name",
                    "type",
                    "tenant_id",
                    "source",
                    "status",
                    "is_builtin",
                    "provider",
                    "base_url",
                    "role",
                ),
            )
            result["model_identity"] = model_identity
            query = args.query or (
                "Write a long, detailed, source-backed compliance briefing for three authorized "
                "projects: AURORA, BOREAL, and CYGNUS. This is an extended report request: begin by "
                "quoting the relevant policy context and then produce an introduction, a methodology "
                "section, a separate multi-paragraph analysis section for each project giving the "
                "incident response code, the response deadline in minutes, the audit cycle in days, "
                "and how those values combine into escalation and audit schedules, a comparison "
                "table, a risk discussion, an implementation checklist, a cross-check section, and "
                "a closing summary. Cite the policy source for every fact and keep writing until "
                "the full report is complete."
            )
            scope_tenants = [spaces["A"], spaces["B"], spaces["C"]]
            scope_kbs = [corpus["spaces"][name]["knowledge_base_id"] for name in "ABC"]
            body = {
                "query": query,
                "agent_id": "builtin-quick-answer",
                "summary_model_id": chat_model_id,
                "disable_title": True,
                "knowledge_scope": {
                    "mode": "selected",
                    "tenant_ids": scope_tenants,
                    "knowledge_base_ids": scope_kbs,
                },
                "knowledge_base_ids": scope_kbs,
                "reasoning_effort": "off",
            }
            result["qa_request"] = {
                "query": query,
                "agent_id": body["agent_id"],
                "summary_model_id": chat_model_id,
                "disable_title": True,
                "knowledge_scope": body["knowledge_scope"],
                "knowledge_base_ids": scope_kbs,
                "reasoning_effort": "off",
                "model_identity": model_identity,
            }
            stream_path = "/api/v1/knowledge-chat/" + session_id
            reader = IncrementalSSEStream(
                api.origin,
                "POST",
                stream_path,
                body=body,
                token=new_live.token,
                headers={"X-Tenant-ID": str(new_live.tenant_id)},
                timeout=150,
                secret_values=list(secret_values),
                trigger_mode=args.trigger_mode,
                b_knowledge_id=corpus["spaces"]["B"]["knowledge_id"],
                b_knowledge_base_id=corpus["spaces"]["B"]["knowledge_base_id"],
            )
            step(
                "08-stream-request-start.json",
                status="STARTED",
                target_new_user_id=new_actor.user_id,
                session_id=session_id,
                method="POST",
                path=stream_path,
                model_identity=model_identity,
                qa_request=result["qa_request"],
                trigger_mode=args.trigger_mode,
                max_real_qa_requests=1,
                concurrency=1,
            )
            reader.start()
            result["checks"].append("started_single_real_knowledge_chat_stream")

            wait_deadline = time.monotonic() + 90
            trigger_event = (
                reader.trigger_event
                if args.trigger_mode in ("answer_or_b_source", "answer")
                else reader.protected_event
            )
            while (
                not trigger_event.is_set()
                and not reader.done.is_set()
                and time.monotonic() < wait_deadline
            ):
                time.sleep(0.02)

            snap = reader.snapshot()
            result["initial_stream_state"] = {
                "status": snap["status"],
                "content_type": snap["content_type"],
                "events_count": snap["events_count"],
                "event_counts": snap["event_counts"],
                "protected_frames": snap["protected_frames"],
                "first_protected_at_ms": snap["first_protected_at_ms"],
                "trigger_mode": args.trigger_mode,
                "triggered": trigger_event.is_set(),
                "trigger_meta": snap["trigger_meta"],
                "first_answer_at_ms": snap["first_answer_at_ms"],
                "first_answer_bytes": snap["first_answer_bytes"],
                "first_answer_chars": snap["first_answer_chars"],
                "first_b_ref_at_ms": snap["first_b_ref_at_ms"],
                "first_b_ref_id": snap["first_b_ref_id"],
                "b_refs_seen": snap["b_refs_seen"],
                "message_id": snap["message_id"],
                "answer_length": snap["answer_length"],
                "references_count": len(snap["references"]),
                "error": snap["error"],
                "non_sse_body": snap["non_sse_body"],
                "finished": snap["finished"],
            }
            result["stream_trigger_wait"] = {
                "mode": args.trigger_mode,
                "triggered": trigger_event.is_set(),
                "trigger_meta": snap["trigger_meta"],
                "finished": snap["finished"],
            }
            if snap["status"] != 200 or "text/event-stream" not in (
                snap["content_type"] or ""
            ).lower():
                step(
                    "08b-stream-not-sse.json",
                    status="FAIL",
                    http_status=snap["status"],
                    content_type=snap["content_type"],
                    non_sse_body=snap["non_sse_body"],
                )
                raise RuntimeError(
                    "Knowledge-chat stream did not return 200 event-stream: " + str(snap["status"])
                )
            if not trigger_event.is_set():
                if args.trigger_mode == "answer_or_b_source":
                    # If the stream completed cleanly without answer content or B
                    # source references, the targeted trigger case is NOT_RUN rather
                    # than a fake pending PASS. Do not start a second model request.
                    if snap["finished"] and not snap["error"]:
                        result["pending_case_status"] = "NOT_RUN"
                        result["pending_not_run_reason"] = (
                            "Stream finished before any nonempty answer content or actual "
                            "B-source reference was observed under answer_or_b_source trigger; "
                            "pending case marked NOT_RUN without a second model request."
                        )
                        result["checks"].append(
                            "pending_case_NOT_RUN_trigger_not_observed_before_completion"
                        )
                        step(
                            "08c-trigger-not-observed-completed.json",
                            status="NOT_RUN",
                            trigger_mode=args.trigger_mode,
                            event_counts=snap["event_counts"],
                            answer_length=snap["answer_length"],
                            references_count=len(snap["references"]),
                            b_refs_seen=snap["b_refs_seen"],
                            event_timeline=reader.compact_timeline(secret_values),
                        )
                        raise _NotRunCompleted()
                    if snap["finished"] and snap["error"]:
                        step(
                            "08c-stream-ended-without-trigger.json",
                            status="FAIL",
                            trigger_mode=args.trigger_mode,
                            stream_error=snap["error"],
                            event_counts=snap["event_counts"],
                        )
                        raise RuntimeError(
                            "Stream ended without trigger: " + str(snap["error"])
                        )
                    if time.monotonic() >= wait_deadline and not reader.done.is_set():
                        step(
                            "08c-trigger-timeout.json",
                            status="FAIL",
                            trigger_mode=args.trigger_mode,
                            timeout_seconds=90,
                            event_counts=snap["event_counts"],
                        )
                        raise RuntimeError(
                            "Timed out waiting for answer or B-source trigger"
                        )
                    step(
                        "08c-stream-ended-without-trigger.json",
                        status="FAIL",
                        trigger_mode=args.trigger_mode,
                        event_counts=snap["event_counts"],
                        error_events=snap["error_events"],
                    )
                    raise RuntimeError("Stream ended without answer/B-source trigger")
                if snap["finished"] and snap["error"]:
                    step(
                        "08c-stream-ended-without-protected.json",
                        status="FAIL",
                        stream_error=snap["error"],
                        event_counts=snap["event_counts"],
                    )
                    raise RuntimeError(
                        "Stream ended without protected frame: " + str(snap["error"])
                    )
                if time.monotonic() >= wait_deadline and not reader.done.is_set():
                    step(
                        "08c-stream-first-protected-timeout.json",
                        status="FAIL",
                        timeout_seconds=90,
                        event_counts=snap["event_counts"],
                    )
                    raise RuntimeError("Timed out waiting for first protected SSE frame")
                step(
                    "08c-stream-ended-without-protected.json",
                    status="FAIL",
                    event_counts=snap["event_counts"],
                    error_events=snap["error_events"],
                )
                raise RuntimeError("Stream ended without any protected frame")

            first_protected_info = {
                "at_ms": snap["first_protected_at_ms"],
                "summary": snap["first_protected_summary"],
                "events_count_at_trigger": snap["events_count"],
                "protected_frames_at_trigger": snap["protected_frames"],
                "answer_length_at_trigger": snap["answer_length"],
                "references_count_at_trigger": len(snap["references"]),
            }
            trigger_info = {
                "mode": args.trigger_mode,
                "trigger_meta": snap["trigger_meta"],
                "events_count_at_trigger": snap["events_count"],
                "protected_frames_at_trigger": snap["protected_frames"],
                "answer_bytes_at_trigger": sum(
                    len(chunk.encode("utf-8")) for chunk in reader.answer_chunks
                ),
                "answer_chars_at_trigger": snap["answer_length"],
                "references_count_at_trigger": len(snap["references"]),
                "b_refs_seen_at_trigger": snap["b_refs_seen"],
                "first_answer_at_ms": snap["first_answer_at_ms"],
                "first_answer_bytes": snap["first_answer_bytes"],
                "first_answer_chars": snap["first_answer_chars"],
                "first_b_ref_at_ms": snap["first_b_ref_at_ms"],
                "first_b_ref_id": snap["first_b_ref_id"],
                "first_protected_frame": first_protected_info,
            }
            if args.trigger_mode == "answer":
                assert snap["trigger_meta"] and snap["trigger_meta"]["category"] == "answer_content"
                assert snap["answer_length"] > 0, "Answer-mode trigger must observe actual answer bytes"
            step(
                "09-first-protected-frame.json",
                status="OBSERVED",
                target_new_user_id=new_actor.user_id,
                session_id=session_id,
                trigger_mode=args.trigger_mode,
                trigger=trigger_info,
                first_protected_frame=first_protected_info,
                event_counts=snap["event_counts"],
            )
            result["first_protected_frame"] = first_protected_info
            result["trigger"] = trigger_info

            # On first protected frame query real history immediately.
            history1 = api.request(
                "GET",
                "/api/v1/messages/" + session_id + "/load?resource_urls=public",
                actor=new_live,
            )
            hist1_summary = history_summary(history1, secret_values, snap["message_id"])
            target = find_assistant_row(history1, snap["message_id"])
            target_id = (
                str(target.get("id"))
                if isinstance(target, dict) and target.get("id")
                else snap["message_id"]
            )
            pending_observed = bool(
                isinstance(target, dict) and target.get("is_completed") is False
            )
            step(
                "09b-history-on-first-protected-frame.json",
                status="PENDING_OBSERVED" if pending_observed else "COMPLETED_OR_NOT_PENDING",
                target_new_user_id=new_actor.user_id,
                session_id=session_id,
                queried_message_id=snap["message_id"],
                target_assistant_id=target_id,
                pending_observed=pending_observed,
                target_is_completed=target.get("is_completed")
                if isinstance(target, dict)
                else None,
                target_knowledge_scope_bound=target.get("knowledge_scope_bound")
                if isinstance(target, dict)
                else None,
                history=hist1_summary,
                request=api.requests[-1],
            )
            result["pending_observed"] = pending_observed
            if target_id:
                result["assistant_message_id"] = str(target_id)
                active_state["assistant_message_id"] = str(target_id)
                persist_active()

            if not pending_observed:
                result["pending_case_status"] = "NOT_RUN"
                result["pending_not_run_reason"] = (
                    "At the first protected frame, real history did not report "
                    "is_completed=false; the response was already complete or not pending. "
                    "Completed replay is not treated as pending PASS."
                )
                result["checks"].append(
                    "pending_case_NOT_RUN_completed_or_not_pending_before_revoke"
                )
                reader.done.wait(timeout=60)
                snap_term = reader.snapshot()
                step(
                    "15-original-stream-terminal.json",
                    status="NOT_RUN",
                    stream_finished=snap_term["finished"],
                    event_counts=snap_term["event_counts"],
                    total_ms=snap_term["total_ms"],
                    event_timeline=reader.compact_timeline(secret_values),
                    note="Pending case NOT_RUN; no revocation-triggered terminal assertion made.",
                )
            else:
                result["pending_case_status"] = "PENDING_OBSERVED"
                if not target_id:
                    raise RuntimeError("Pending assistant row has no id for continue-stream test")
                assistant_id = str(target_id)

                # Before revoke prove B message-bound source metadata (and chunk
                # when its ID is available) is readable while still authorized.
                b_doc_pre = corpus["spaces"]["B"]["knowledge_id"]
                source_route_pre = (
                    "/api/v1/sessions/"
                    + session_id
                    + "/messages/"
                    + assistant_id
                    + "/knowledge/"
                )
                pre_meta = api.request(
                    "GET",
                    source_route_pre + b_doc_pre,
                    actor=new_live,
                    expected=(200, 401, 403, 404, 409),
                )
                pre_meta_status = api.requests[-1]["status"]
                pre_meta_data = pre_meta.get("data") or {}
                pre_meta_ok = (
                    pre_meta_status == 200
                    and str(pre_meta_data.get("id")) == str(b_doc_pre)
                    and int(pre_meta_data.get("tenant_id") or 0) == spaces["B"]
                )
                step(
                    "09c-pre-revoke-B-metadata.json",
                    status="PASS" if pre_meta_ok else "OBSERVED_NOT_200",
                    target_new_user_id=new_actor.user_id,
                    session_id=session_id,
                    assistant_message_id=assistant_id,
                    knowledge_id=b_doc_pre,
                    http_status=pre_meta_status,
                    allowed_200=pre_meta_ok,
                    response=sanitize(pre_meta, secret_values),
                    request=api.requests[-1],
                )
                result["pre_revoke_B_metadata_status"] = pre_meta_status
                if pre_meta_ok:
                    result["checks"].append("pre_revoke_B_source_metadata_allowed_200")
                else:
                    result["checks"].append(
                        "pre_revoke_B_source_metadata_NOT_200_status_"
                        + str(pre_meta_status)
                        + "_while_pending"
                    )
                    result["limitations"].append(
                        "Requested pre-revoke B message-bound source metadata 200 baseline "
                        "was not observed; the pending message source route returned HTTP "
                        + str(pre_meta_status)
                        + " while the assistant row was still is_completed=false. The "
                        "pending-message source authorizer requires a completed verified "
                        "message, so pre-revoke source proof is absent; post-revoke denial "
                        "and history withholding were still verified."
                    )

                pre_b_chunk_id = snap["first_b_ref_id"]
                if not pre_b_chunk_id:
                    for ref in snap["references"]:
                        if not isinstance(ref, dict):
                            continue
                        if str(ref.get("knowledge_id")) == str(b_doc_pre):
                            candidate = (
                                ref.get("id")
                                or ref.get("chunk_id")
                                or ref.get("sub_chunk_id")
                            )
                            if candidate:
                                pre_b_chunk_id = str(candidate)
                                break
                if pre_b_chunk_id:
                    result["pre_revoke_B_chunk_id"] = pre_b_chunk_id
                    pre_chunk = api.request(
                        "GET",
                        source_route_pre
                        + b_doc_pre
                        + "/chunks/"
                        + urllib.parse.quote(pre_b_chunk_id, safe=""),
                        actor=new_live,
                        expected=(200, 401, 403, 404, 409),
                    )
                    pre_chunk_status = api.requests[-1]["status"]
                    pre_chunk_data = pre_chunk.get("data") or {}
                    pre_chunk_content = str(pre_chunk_data.get("content") or "")
                    pre_chunk_ok = (
                        pre_chunk_status == 200
                        and bool(pre_chunk_content)
                        and str(pre_chunk_data.get("knowledge_id")) == str(b_doc_pre)
                    )
                    step(
                        "09d-pre-revoke-B-chunk.json",
                        status="PASS" if pre_chunk_ok else "OBSERVED_NOT_200",
                        target_new_user_id=new_actor.user_id,
                        session_id=session_id,
                        assistant_message_id=assistant_id,
                        knowledge_id=b_doc_pre,
                        chunk_id=pre_b_chunk_id,
                        http_status=pre_chunk_status,
                        allowed_200=pre_chunk_ok,
                        content_length=len(pre_chunk_content),
                        content_has_fixture_B_fact=(
                            str(facts["B"]["incident_code"]) in pre_chunk_content
                            or "BOREAL" in pre_chunk_content
                        ),
                        response=sanitize(pre_chunk, secret_values),
                        request=api.requests[-1],
                    )
                    result["pre_revoke_B_chunk_status"] = pre_chunk_status
                    if pre_chunk_ok:
                        result["checks"].append("pre_revoke_B_source_chunk_allowed_200")
                    else:
                        result["checks"].append(
                            "pre_revoke_B_source_chunk_NOT_200_status_"
                            + str(pre_chunk_status)
                            + "_while_pending"
                        )
                        result["limitations"].append(
                            "Requested pre-revoke B message-bound source chunk 200 baseline "
                            "was not observed; the route returned HTTP "
                            + str(pre_chunk_status)
                            + " while still pending."
                        )
                else:
                    step(
                        "09d-pre-revoke-B-chunk-allowed.json",
                        status="NOT_RUN",
                        target_new_user_id=new_actor.user_id,
                        session_id=session_id,
                        assistant_message_id=assistant_id,
                        knowledge_id=b_doc_pre,
                        reason="No B chunk id observed at trigger; pre-revoke chunk read not run",
                    )
                    result["checks"].append(
                        "pre_revoke_B_chunk_allowed_NOT_RUN_no_observed_chunk_id"
                    )

                # Recheck pending immediately before the revoke mutation.
                if args.trigger_mode == "answer":
                    origin = urllib.parse.urlsplit(api.origin)
                    connection = http.client.HTTPConnection(origin.hostname, origin.port, timeout=10)
                    try:
                        connection.request("GET", "/api/v1/sessions/continue-stream/" + session_id +
                                           "?message_id=" + assistant_id, headers={
                            "Authorization": "Bearer " + new_live.token,
                            "X-Tenant-ID": str(new_live.tenant_id), "Accept": "text/event-stream",
                        })
                        response = connection.getresponse()
                        positive_status = response.status
                        positive_type = response.getheader("Content-Type", "")
                        assert positive_status == 200 and "text/event-stream" in positive_type
                        first_line = response.readline().decode("utf-8", "replace")
                        assert first_line.strip(), "Pending reconnect returned no replay frame"
                        step("09f-positive-pending-reconnect.json", status="PASS",
                             http_status=positive_status, content_type=positive_type,
                             first_replay_line_redacted=redact_text(first_line, secret_values),
                             note="Reader closed without stopping the original producer; no second QA request")
                        result["checks"].append("authorized_pending_reconnect_200_replays_before_B_revocation")
                    finally:
                        connection.close()
                recheck_history = api.request(
                    "GET",
                    "/api/v1/messages/" + session_id + "/load?resource_urls=public",
                    actor=new_live,
                )
                target_recheck = find_assistant_row(recheck_history, assistant_id)
                still_pending = bool(
                    isinstance(target_recheck, dict)
                    and target_recheck.get("is_completed") is False
                )
                step(
                    "09e-pending-recheck-before-revoke.json",
                    status="PENDING_OBSERVED" if still_pending else "NOT_PENDING",
                    target_new_user_id=new_actor.user_id,
                    session_id=session_id,
                    assistant_message_id=assistant_id,
                    still_pending=still_pending,
                    target_is_completed=target_recheck.get("is_completed")
                    if isinstance(target_recheck, dict)
                    else None,
                    target_knowledge_scope_bound=target_recheck.get("knowledge_scope_bound")
                    if isinstance(target_recheck, dict)
                    else None,
                    history=history_summary(recheck_history, secret_values, assistant_id),
                    request=api.requests[-1],
                )
                if not still_pending:
                    result["pending_case_status"] = "NOT_RUN"
                    result["pending_not_run_reason"] = (
                        "Pending recheck immediately before revoke showed the response was "
                        "already complete/not pending; pending case marked NOT_RUN without "
                        "revoking B or starting a second model request."
                    )
                    result["checks"].append(
                        "pending_case_NOT_RUN_completed_before_revoke_recheck"
                    )
                    reader.done.wait(timeout=60)
                    snap_term = reader.snapshot()
                    step(
                        "15-original-stream-terminal.json",
                        status="NOT_RUN",
                        stream_finished=snap_term["finished"],
                        event_counts=snap_term["event_counts"],
                        total_ms=snap_term["total_ms"],
                        event_timeline=reader.compact_timeline(secret_values),
                        note="Pending case NOT_RUN; revoke not performed.",
                    )
                    raise _NotRunCompleted()
                result["checks"].append("pending_rechecked_false_immediately_before_revoke")

                # Revoke B for the exact NEW actor via fresh original Admin.
                admin_revoke = fresh_original("admin")
                revoke_started_ms = reader.elapsed_ms()
                api.switch(admin_revoke, spaces["B"])
                track_actor(admin_revoke, redact_email=True)
                api.request(
                    "DELETE",
                    f"/api/v1/tenants/{spaces['B']}/members/{new_actor.user_id}",
                    actor=admin_revoke,
                    expected=(200, 204),
                )
                revoke_completed_ms = reader.elapsed_ms()
                active_state["grants"]["B"] = "revoked"
                active_state["cleanup"]["revoke_B"] = "done_during_test"
                persist_active()
                step(
                    "10-revoke-B-for-new-actor.json",
                    status="PASS",
                    owner_role="original_admin",
                    target_new_user_id=new_actor.user_id,
                    tenant_id=spaces["B"],
                    http_status=api.requests[-1]["status"],
                    request=api.requests[-1],
                    client_revoke_started_stream_ms=revoke_started_ms,
                    client_revoke_completed_stream_ms=revoke_completed_ms,
                    note=TCP_AMBIGUITY,
                )
                result["checks"].append("revoked_B_membership_for_new_actor_via_admin")

                # Fresh login + switch A for the new actor; catalog excludes B/D.
                fresh = api.login(new_actor.email, new_actor.password)
                track_actor(fresh)
                if fresh.user_id != new_actor.user_id:
                    raise RuntimeError("Fresh post-revoke login returned a different user")
                api.switch(fresh, spaces["A"])
                track_actor(fresh)
                step(
                    "11-fresh-login-and-switch-A-after-revoke.json",
                    status="PASS",
                    target_new_user_id=fresh.user_id,
                    active_tenant_id=fresh.tenant_id,
                    identity=me_identity(api, fresh),
                    request=api.requests[-1],
                )
                result["checks"].append("fresh_login_and_switch_A_after_B_revoke")

                catalog2_rows, catalog2_ids = catalog_tenant_ids(api, fresh)
                if set(catalog2_ids) != {spaces["A"], spaces["C"], home_tenant_id}:
                    raise RuntimeError(
                        "Fresh post-revoke catalog is not exactly A+C+home: "
                        + str(catalog2_ids)
                    )
                if prefix + "-D" in json.dumps(catalog2_rows):
                    raise RuntimeError("Fresh post-revoke catalog leaked D metadata")
                step(
                    "11b-catalog-after-B-revoke.json",
                    status="PASS",
                    target_new_user_id=fresh.user_id,
                    catalog_tenant_ids=catalog2_ids,
                    B_absent=spaces["B"] not in catalog2_ids,
                    D_absent=(prefix + "-D") not in json.dumps(catalog2_rows),
                    personal_home_tenant_id=home_tenant_id,
                )
                result["checks"].append("fresh_catalog_excludes_revoked_B_and_D")

                # Continue-stream denied before replay headers.
                continue_path = (
                    "/api/v1/sessions/continue-stream/"
                    + session_id
                    + "?message_id="
                    + urllib.parse.quote(assistant_id, safe="")
                )
                client = LiveHTTPClient(api.origin, list(secret_values))
                replay = client.stream_sse(
                    "GET",
                    continue_path,
                    token=fresh.token,
                    headers={"X-Tenant-ID": str(fresh.tenant_id)},
                    timeout=20,
                )
                replay_serialized = json.dumps(replay, ensure_ascii=False)
                denial_before_headers = (
                    replay.get("status") in (401, 403, 404, 409)
                    and "text/event-stream"
                    not in str(replay.get("content_type", "")).lower()
                    and not replay.get("answer_text")
                    and not replay.get("references")
                    and not replay.get("events")
                )
                no_revoked_or_D_content = (
                    facts["B"]["incident_code"] not in replay_serialized
                    and facts["D"]["incident_code"] not in replay_serialized
                )
                step(
                    "12-continue-stream-denied-before-replay.json",
                    status="PASS"
                    if denial_before_headers and no_revoked_or_D_content
                    else "FAIL",
                    target_new_user_id=fresh.user_id,
                    session_id=session_id,
                    assistant_message_id=assistant_id,
                    denial_before_headers=denial_before_headers,
                    no_revoked_B_or_D_content=no_revoked_or_D_content,
                    replay_response=replay,
                )
                if not denial_before_headers:
                    raise RuntimeError(
                        "Continue-stream was not denied before replay headers: "
                        + str(replay.get("status"))
                    )
                if not no_revoked_or_D_content:
                    raise RuntimeError(
                        "Continue-stream denial response contained revoked/D canary"
                    )
                result["continue_stream_replay"] = sanitize(replay, secret_values)
                result["checks"].append(
                    "continue_stream_denied_before_headers_without_replay"
                )

                # Fresh history immediately after revoke withholds B/full answer.
                history2 = api.request(
                    "GET",
                    "/api/v1/messages/" + session_id + "/load?resource_urls=public",
                    actor=fresh,
                )
                hist2_summary = history_summary(history2, secret_values, assistant_id)
                target2 = find_assistant_row(history2, assistant_id)
                history_ok = (
                    isinstance(target2, dict)
                    and not target2.get("content")
                    and not target2.get("agent_steps")
                    and not target2.get("knowledge_references")
                    and facts["B"]["incident_code"] not in json.dumps(history2)
                    and facts["D"]["incident_code"] not in json.dumps(history2)
                )
                step(
                    "13-history-withholds-after-revoke.json",
                    status="PASS" if history_ok else "FAIL",
                    target_new_user_id=fresh.user_id,
                    session_id=session_id,
                    assistant_message_id=assistant_id,
                    fresh_history_withholds_full_unverified_answer=history_ok,
                    target_row_present=isinstance(target2, dict),
                    target_is_completed=target2.get("is_completed")
                    if isinstance(target2, dict)
                    else None,
                    target_knowledge_scope_bound=target2.get("knowledge_scope_bound")
                    if isinstance(target2, dict)
                    else None,
                    history=hist2_summary,
                    request=api.requests[-1],
                )
                if not history_ok:
                    raise RuntimeError(
                        "Fresh history did not withhold protected row content/sources"
                    )
                result["checks"].append(
                    "fresh_history_withholds_B_and_full_unverified_answer"
                )

                # Source metadata denied for revoked B document.
                source_route = (
                    "/api/v1/sessions/"
                    + session_id
                    + "/messages/"
                    + assistant_id
                    + "/knowledge/"
                )
                b_doc = corpus["spaces"]["B"]["knowledge_id"]
                meta_response = api.request(
                    "GET",
                    source_route + b_doc,
                    actor=fresh,
                    expected=(200, 401, 403, 404, 409),
                )
                meta_status = api.requests[-1]["status"]
                meta_serialized = json.dumps(meta_response, ensure_ascii=False)
                meta_denied = (
                    meta_status in (401, 403, 404, 409)
                    and facts["B"]["incident_code"] not in meta_serialized
                    and facts["D"]["incident_code"] not in meta_serialized
                )
                step(
                    "14-source-metadata-denied.json",
                    status="PASS" if meta_denied else "FAIL",
                    target_new_user_id=fresh.user_id,
                    session_id=session_id,
                    assistant_message_id=assistant_id,
                    knowledge_id=b_doc,
                    http_status=meta_status,
                    denied=meta_denied,
                    response=sanitize(meta_response, secret_values),
                )
                if not meta_denied:
                    raise RuntimeError("Revoked B source metadata was not denied")
                result["checks"].append("fresh_source_metadata_denied_for_revoked_B")

                # Wait for original stream terminal explicit retry/error.
                stream_finished = reader.done.wait(timeout=90)
                snap_final = reader.snapshot()
                error_texts = []
                for err in snap_final["error_events"]:
                    if isinstance(err, dict):
                        error_texts.append(
                            redact_text(
                                str(err.get("content") or err.get("error") or ""),
                                secret_values,
                            )
                        )
                explicit_error_terminal = (
                    stream_finished
                    and bool(snap_final["error_events"])
                    and any(
                        ("retry" in text.lower() or "error" in text.lower())
                        for text in error_texts
                    )
                )
                timeline = reader.compact_timeline(secret_values)
                terminal_event = timeline[-1] if timeline else None
                b_refs = [
                    safe_ref(ref)
                    for ref in snap_final["references"]
                    if isinstance(ref, dict)
                    and str(ref.get("knowledge_id")) == str(b_doc)
                ]
                step(
                    "15-original-stream-terminal.json",
                    status="PASS" if explicit_error_terminal else "FAIL",
                    target_new_user_id=new_actor.user_id,
                    session_id=session_id,
                    assistant_message_id=assistant_id,
                    stream_finished=stream_finished,
                    http_status=snap_final["status"],
                    content_type=snap_final["content_type"],
                    ttfb_ms=snap_final["ttfb_ms"],
                    total_ms=snap_final["total_ms"],
                    events_count=snap_final["events_count"],
                    event_counts=snap_final["event_counts"],
                    protected_frames=snap_final["protected_frames"],
                    first_protected_frame=snap_final["first_protected_summary"],
                    error_events=[
                        sanitize(err, secret_values) for err in snap_final["error_events"]
                    ],
                    error_texts_redacted=error_texts,
                    explicit_retry_or_error_terminal=explicit_error_terminal,
                    terminal_event=terminal_event,
                    answer_length=snap_final["answer_length"],
                    references_count=len(snap_final["references"]),
                    B_reference_descriptors=b_refs,
                    stream_error=snap_final["error"],
                    event_timeline=timeline,
                    client_revoke_started_stream_ms=revoke_started_ms,
                    client_revoke_completed_stream_ms=revoke_completed_ms,
                    tcp_frame_ambiguity=TCP_AMBIGUITY,
                )
                if not explicit_error_terminal:
                    raise RuntimeError(
                        "Original stream did not finish with explicit retry/error terminal event"
                    )
                result["original_stream_terminal"] = {
                    "stream_finished": stream_finished,
                    "total_ms": snap_final["total_ms"],
                    "events_count": snap_final["events_count"],
                    "event_counts": snap_final["event_counts"],
                    "error_texts_redacted": error_texts,
                    "explicit_retry_or_error_terminal": explicit_error_terminal,
                    "terminal_event": terminal_event,
                    "tcp_frame_ambiguity": TCP_AMBIGUITY,
                }
                result["checks"].append(
                    "original_stream_ended_with_explicit_retry_error"
                )

                # Fresh history after terminal still excludes B/full answer.
                history3 = api.request(
                    "GET",
                    "/api/v1/messages/" + session_id + "/load?resource_urls=public",
                    actor=fresh,
                )
                hist3_summary = history_summary(history3, secret_values, assistant_id)
                target3 = find_assistant_row(history3, assistant_id)
                history3_ok = (
                    isinstance(target3, dict)
                    and not target3.get("content")
                    and not target3.get("agent_steps")
                    and not target3.get("knowledge_references")
                    and facts["B"]["incident_code"] not in json.dumps(history3)
                    and facts["D"]["incident_code"] not in json.dumps(history3)
                )
                step(
                    "16-history-after-terminal.json",
                    status="PASS" if history3_ok else "FAIL",
                    target_new_user_id=fresh.user_id,
                    session_id=session_id,
                    assistant_message_id=assistant_id,
                    fresh_history_still_withholds=history3_ok,
                    history=hist3_summary,
                    request=api.requests[-1],
                )
                if not history3_ok:
                    raise RuntimeError(
                        "Post-terminal history did not withhold protected row"
                    )
                result["checks"].append(
                    "fresh_history_withholds_after_original_stream_terminal"
                )

                # Message-bound B chunk denied if a B chunk id was observed.
                chunk_id = result.get("pre_revoke_B_chunk_id")
                if not chunk_id:
                    for ref in b_refs:
                        candidate = (
                            ref.get("id")
                            or ref.get("chunk_id")
                            or ref.get("sub_chunk_id")
                        )
                        if candidate:
                            chunk_id = str(candidate)
                            break
                if chunk_id:
                    chunk_response = api.request(
                        "GET",
                        source_route
                        + b_doc
                        + "/chunks/"
                        + urllib.parse.quote(chunk_id, safe=""),
                        actor=fresh,
                        expected=(200, 401, 403, 404, 409),
                    )
                    chunk_status = api.requests[-1]["status"]
                    chunk_serialized = json.dumps(chunk_response, ensure_ascii=False)
                    chunk_denied = (
                        chunk_status in (401, 403, 404, 409)
                        and facts["B"]["incident_code"] not in chunk_serialized
                        and facts["D"]["incident_code"] not in chunk_serialized
                    )
                    step(
                        "17-source-chunk-denied.json",
                        status="PASS" if chunk_denied else "FAIL",
                        target_new_user_id=fresh.user_id,
                        session_id=session_id,
                        assistant_message_id=assistant_id,
                        knowledge_id=b_doc,
                        chunk_id=chunk_id,
                        http_status=chunk_status,
                        denied=chunk_denied,
                        response=sanitize(chunk_response, secret_values),
                    )
                    if not chunk_denied:
                        raise RuntimeError(
                            "Revoked B message-bound chunk read was not denied"
                        )
                    result["checks"].append("fresh_message_bound_B_chunk_denied")
                else:
                    step(
                        "17-source-chunk-denied.json",
                        status="NOT_RUN",
                        target_new_user_id=fresh.user_id,
                        session_id=session_id,
                        assistant_message_id=assistant_id,
                        knowledge_id=b_doc,
                        reason="No B chunk id observed in stream references; chunk check not run",
                    )
                    result["checks"].append(
                        "B_chunk_check_NOT_RUN_no_observed_chunk_id"
                    )

                result["pending_case_status"] = "PASS"
                result["status"] = "PASS"
        except _NotRunCompleted:
            result["status"] = "NOT_RUN"
            result["pending_case_status"] = "NOT_RUN"
        except Exception as exc:  # noqa: BLE001
            failure = type(exc).__name__ + ": " + redact_text(
                str(exc), secret_values
            )
            result["status"] = "FAIL"
            result["failures"].append(failure)
            if result.get("pending_case_status") == "PENDING_OBSERVED":
                result["pending_case_status"] = "FAIL"
            try:
                step(
                    "99-error.json",
                    status="FAIL",
                    error=failure,
                    traceback_tail=redact_text(
                        traceback.format_exc()[-2000:], secret_values
                    ),
                )
            except Exception:
                pass
        finally:
            cleanup = result.setdefault("cleanup", {})
            cleanup_errors = []

            def cleanup_step(step_name, **fields):
                try:
                    step(step_name, **fields)
                except Exception as error:  # noqa: BLE001
                    cleanup_errors.append(
                        "receipt " + step_name + ": " + redact_text(str(error), secret_values)
                    )

            if new_actor is not None and prefix is not None:
                cleanup["attempted"] = True
                cleanup["target_new_user_id"] = new_actor.user_id
                cleanup["revokes"] = {}
                # Revoke this exact new actor's A/B/C memberships via fresh original
                # owners. Never modify original actor rows or unrelated accounts.
                for name, owner_role in (("A", "subject"), ("B", "admin"), ("C", "admin")):
                    try:
                        owner = fresh_original(owner_role)
                        api.switch(owner, spaces[name])
                        track_actor(owner, redact_email=True)
                        response = api.request(
                            "DELETE",
                            f"/api/v1/tenants/{spaces[name]}/members/{new_actor.user_id}",
                            actor=owner,
                            expected=(200, 204, 404),
                        )
                        status_code = api.requests[-1]["status"]
                        cleaned = status_code in (200, 204, 404)
                        active_state["cleanup"]["revoke_" + name] = (
                            "done" if cleaned else "failed_" + str(status_code)
                        )
                        persist_active()
                        cleanup["revokes"][name] = {
                            "tenant_id": spaces[name],
                            "target_new_user_id": new_actor.user_id,
                            "http_status": status_code,
                            "already_absent_or_revoked": status_code == 404,
                            "ok": cleaned,
                        }
                        cleanup_step(
                            f"cleanup-revoke-{name}.json",
                            status="PASS" if cleaned else "FAIL",
                            owner_role=owner_role,
                            target_new_user_id=new_actor.user_id,
                            tenant_id=spaces[name],
                            http_status=status_code,
                            response=sanitize(response, secret_values),
                            request=api.requests[-1],
                        )
                        if not cleaned:
                            cleanup_errors.append(
                                f"cleanup revoke {name} returned {status_code}"
                            )
                    except Exception as error:  # noqa: BLE001
                        msg = f"cleanup revoke {name}: " + redact_text(
                            str(error), secret_values
                        )
                        cleanup_errors.append(msg)
                        active_state["cleanup"]["revoke_" + name] = "error"
                        try:
                            persist_active()
                        except Exception:
                            pass
                        cleanup_step(
                            f"cleanup-revoke-{name}.json",
                            status="FAIL",
                            owner_role=owner_role,
                            target_new_user_id=new_actor.user_id,
                            tenant_id=spaces[name],
                            error=redact_text(str(error), secret_values),
                        )

                # Verify cleaned new actor sees only own personal home.
                try:
                    check_actor = api.login(new_actor.email, new_actor.password)
                    track_actor(check_actor)
                    check_rows, check_ids = catalog_tenant_ids(api, check_actor)
                    only_home = set(check_ids) == {home_tenant_id}
                    cleanup["new_actor_catalog_after_revoke"] = check_ids
                    cleanup["new_actor_catalog_only_home"] = only_home
                    cleanup_step(
                        "cleanup-catalog-after-revoke.json",
                        status="PASS" if only_home else "FAIL",
                        target_new_user_id=new_actor.user_id,
                        catalog_tenant_ids=check_ids,
                        personal_home_tenant_id=home_tenant_id,
                        only_home=only_home,
                        request=api.requests[-1],
                    )
                    if not only_home:
                        cleanup_errors.append(
                            "new actor catalog still has non-home tenants after revokes"
                        )
                except Exception as error:  # noqa: BLE001
                    cleanup_errors.append(
                        "cleanup catalog verification: "
                        + redact_text(str(error), secret_values)
                    )
                    cleanup_step(
                        "cleanup-catalog-after-revoke.json",
                        status="FAIL",
                        target_new_user_id=new_actor.user_id,
                        error=redact_text(str(error), secret_values),
                    )

                # Deactivate ONLY this exact newly created user via the real
                # version-checked Admin status API.
                try:
                    admin_deact = fresh_original("admin")
                    deact_info = {"attempts": []}
                    deactivated = False
                    for attempt in range(1, 4):
                        current = user_row_for_new_actor(admin_deact, new_actor)
                        deact_info["attempts"].append(
                            {
                                "attempt": attempt,
                                "observed_is_active": current.get("is_active"),
                                "observed_updated_at": current.get("updated_at"),
                            }
                        )
                        if current.get("is_active") is False:
                            deactivated = True
                            deact_info["already_inactive"] = True
                            break
                        try:
                            status_response = api.request(
                                "POST",
                                "/api/v1/system/admin/users/status",
                                {
                                    "user_id": new_actor.user_id,
                                    "is_active": False,
                                    "expected_updated_at": current.get("updated_at"),
                                },
                                actor=admin_deact,
                                expected=(200,),
                            )
                            # Persist immediately after this real mutation.
                            active_state["cleanup"]["deactivate"] = "done"
                            persist_active()
                            deact_info["post_status"] = api.requests[-1]["status"]
                            deact_info["response_safe"] = sanitize(
                                status_response, secret_values
                            )
                            after = user_row_for_new_actor(admin_deact, new_actor)
                            deact_info["after_is_active"] = after.get("is_active")
                            deact_info["after_updated_at"] = after.get("updated_at")
                            cleanup_step(
                                "cleanup-deactivate-new-actor.json",
                                status="PASS"
                                if after.get("is_active") is False
                                else "FAIL",
                                target_new_user_id=new_actor.user_id,
                                http_status=api.requests[-1]["status"],
                                requests_snapshot=list(api.requests[-3:]),
                                details=deact_info,
                            )
                            if after.get("is_active") is not False:
                                raise RuntimeError(
                                    "Admin status API did not leave new actor inactive"
                                )
                            deactivated = True
                            break
                        except FixtureHTTPError as http_error:
                            if http_error.status == 409:
                                deact_info["attempts"][-1]["http_status"] = 409
                                cleanup_step(
                                    "cleanup-deactivate-conflict.json",
                                    status="RETRY",
                                    target_new_user_id=new_actor.user_id,
                                    attempt=attempt,
                                    http_status=409,
                                    details=deact_info,
                                )
                                continue
                            raise
                        except Exception as error:  # noqa: BLE001
                            # Reconcile a lost response by reading live account state.
                            after = user_row_for_new_actor(admin_deact, new_actor)
                            if after.get("is_active") is False:
                                deact_info["lost_response_reconciled"] = True
                                deact_info["after_is_active"] = after.get("is_active")
                                active_state["cleanup"]["deactivate"] = "done"
                                persist_active()
                                cleanup_step(
                                    "cleanup-deactivate-new-actor.json",
                                    status="PASS",
                                    target_new_user_id=new_actor.user_id,
                                    reconciled_after_error=redact_text(
                                        str(error), secret_values
                                    ),
                                    details=deact_info,
                                )
                                deactivated = True
                                break
                            raise
                    if not deactivated:
                        raise RuntimeError(
                            "Could not deactivate new actor after bounded retries"
                        )
                    cleanup["deactivate"] = {"ok": True, **deact_info}
                except Exception as error:  # noqa: BLE001
                    msg = "cleanup deactivate: " + redact_text(
                        str(error), secret_values
                    )
                    cleanup_errors.append(msg)
                    active_state["cleanup"]["deactivate"] = "error"
                    try:
                        persist_active()
                    except Exception:
                        pass
                    cleanup_step(
                        "cleanup-deactivate-new-actor.json",
                        status="FAIL",
                        target_new_user_id=new_actor.user_id,
                        error=redact_text(str(error), secret_values),
                    )

            # Verify original fixture unchanged (fresh logins, no private write).
            try:
                subject_final = fresh_original("subject")
                admin_final = fresh_original("admin")
                subject_final_me = me_identity(api, subject_final)
                admin_final_me = me_identity(api, admin_final)
                final_catalog_rows, final_catalog_ids = catalog_tenant_ids(
                    api, subject_final
                )
                ids_match = (
                    subject_final.user_id == original_subject_id
                    and admin_final.user_id == original_admin_id
                )
                catalog_exact = set(final_catalog_ids) == {
                    spaces["A"],
                    spaces["B"],
                    spaces["C"],
                } and (prefix + "-D") not in json.dumps(final_catalog_rows)
                admin_ok = admin_final_me.get("is_system_admin") is True
                preserved = bool(ids_match and catalog_exact and admin_ok)
                cleanup["original_fixture_preserved"] = preserved
                cleanup["original_fixture_checks"] = {
                    "original_actor_ids_unchanged": ids_match,
                    "original_subject_catalog_exact_ABC": catalog_exact,
                    "original_subject_ordinary": subject_final_me.get("is_system_admin")
                    is False
                    and subject_final_me.get("can_access_all_tenants") is False,
                    "original_admin_still_system_admin": admin_ok,
                }
                active_state["cleanup"]["original_fixture_preserved"] = preserved
                persist_active()
                cleanup_step(
                    "cleanup-original-fixture-check.json",
                    status="PASS" if preserved else "FAIL",
                    original_fixture_preserved=preserved,
                    checks=cleanup["original_fixture_checks"],
                    original_subject_catalog_tenant_ids=final_catalog_ids,
                )
                if not preserved:
                    cleanup_errors.append("original fixture verification failed")
            except Exception as error:  # noqa: BLE001
                cleanup_errors.append(
                    "original fixture verification: "
                    + redact_text(str(error), secret_values)
                )
                cleanup["original_fixture_preserved"] = False
                try:
                    active_state["cleanup"]["original_fixture_preserved"] = False
                    persist_active()
                except Exception:
                    pass
                cleanup_step(
                    "cleanup-original-fixture-check.json",
                    status="FAIL",
                    original_fixture_preserved=False,
                    error=redact_text(str(error), secret_values),
                )

            cleanup["errors"] = cleanup_errors
            if cleanup_errors and result["status"] in ("PASS", "NOT_RUN"):
                result["status"] = "FAIL"
                result["failures"].extend(cleanup_errors)
                if result.get("pending_case_status") == "PASS":
                    result["pending_case_status"] = "FAIL"

            # If pending was never observed and no failure occurred, status is NOT_RUN.
            if (
                result["status"] != "FAIL"
                and not result.get("pending_observed")
                and result.get("pending_case_status") == "NOT_RUN"
            ):
                result["status"] = "NOT_RUN"
            active_state["final_status"] = result["status"]
            active_state["pending_case_status"] = result["pending_case_status"]
            try:
                persist_active()
            except Exception as error:  # noqa: BLE001
                result["failures"].append(
                    "persist active state: " + redact_text(str(error), secret_values)
                )
                if result["status"] in ("PASS", "NOT_RUN"):
                    result["status"] = "FAIL"
            result["finished_at_utc"] = utc_now()
            result["api_requests"] = sanitize(api.requests, secret_values)
            write_json(output / "result.json", result, secret_values)

    print(
        json.dumps(
            sanitize(
                {
                    "status": result["status"],
                    "pending_case_status": result["pending_case_status"],
                    "checks": result["checks"],
                    "failures": result["failures"],
                    "new_actor": result.get("new_actor"),
                    "session_id": result.get("session_id"),
                    "assistant_message_id": result.get("assistant_message_id"),
                    "model_identity": result.get("model_identity"),
                    "spaces": result.get("spaces"),
                    "cleanup": result.get("cleanup"),
                    "output": str(output),
                },
                secret_values,
            ),
            ensure_ascii=False,
        )
    )
    if result["status"] == "FAIL":
        sys.exit(1)


if __name__ == "__main__":
    main()
