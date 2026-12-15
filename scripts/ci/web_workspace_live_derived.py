"""Bounded real derived Wiki/data-analysis/source acceptance on the isolated stack.

Owned helper for the cross-workspace live-derived acceptance run. It never
prints credentials, tokens, or full private fixture state. Synthetic fixture
bytes are generated in memory; existing corpus fixtures are never modified.
"""
import argparse
import base64
import hashlib
import io
import json
import random
import re
import struct
import sys
import time
import urllib.parse
import zipfile
import zlib
from pathlib import Path
from xml.sax.saxutils import escape

ROOT_SCRIPTS = r"E:/AIData/orca/WeKnora/跨空间回答/scripts/ci"
if ROOT_SCRIPTS not in sys.path:
    sys.path.insert(0, ROOT_SCRIPTS)

from cross_workspace_live_common import LiveHTTPClient, redact_text, utc_now_iso
from office_test_remote import connect
from web_workspace_http_fixtures import FixtureActor, FixtureHTTPError, open_verified_fixture_api

TAG = "derived"
XLSX_ROWS = [("ROW-A", "Alpha", 17), ("ROW-B", "Beta", 31)]
MARKER = "DERIVED-SOURCE-MARKER-" + "A7F3"
RESOURCE_RE = re.compile(r"resource://[A-Za-z0-9_-]{22}")


def now():
    return utc_now_iso()


def write_json(path: Path, value):
    path.parent.mkdir(parents=True, exist_ok=True)
    tmp = path.with_suffix(path.suffix + ".tmp")
    tmp.write_text(json.dumps(value, indent=2, ensure_ascii=False) + "\n", encoding="utf-8")
    tmp.replace(path)


def build_xlsx(rows):
    sheet_rows = []
    for r_idx, row in enumerate([("RowTag", "Item", "Amount")] + list(rows), 1):
        cells = []
        for c_idx, value in enumerate(row):
            ref = chr(ord("A") + c_idx) + str(r_idx)
            if isinstance(value, (int, float)):
                cells.append(f'<c r="{ref}"><v>{value}</v></c>')
            else:
                text = escape(str(value))
                cells.append(f'<c r="{ref}" t="inlineStr"><is><t>{text}</t></is></c>')
        sheet_rows.append(f'<row r="{r_idx}">' + "".join(cells) + "</row>")
    sheet = ('<?xml version="1.0" encoding="UTF-8" standalone="yes"?>'
             '<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">'
             '<sheetData>' + "".join(sheet_rows) + '</sheetData></worksheet>')
    workbook = ('<?xml version="1.0" encoding="UTF-8" standalone="yes"?>'
                '<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" '
                'xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships">'
                '<sheets><sheet name="Rows" sheetId="1" r:id="rId1"/></sheets></workbook>')
    wb_rels = ('<?xml version="1.0" encoding="UTF-8" standalone="yes"?>'
               '<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">'
               '<Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" '
               'Target="worksheets/sheet1.xml"/></Relationships>')
    root_rels = ('<?xml version="1.0" encoding="UTF-8" standalone="yes"?>'
                 '<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">'
                 '<Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" '
                 'Target="xl/workbook.xml"/></Relationships>')
    content_types = ('<?xml version="1.0" encoding="UTF-8" standalone="yes"?>'
                     '<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types">'
                     '<Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/>'
                     '<Default Extension="xml" ContentType="application/xml"/>'
                     '<Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/>'
                     '<Override PartName="/xl/worksheets/sheet1.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.worksheet+xml"/>'
                     '</Types>')
    buf = io.BytesIO()
    with zipfile.ZipFile(buf, "w", zipfile.ZIP_DEFLATED) as zf:
        zf.writestr("[Content_Types].xml", content_types)
        zf.writestr("_rels/.rels", root_rels)
        zf.writestr("xl/workbook.xml", workbook)
        zf.writestr("xl/_rels/workbook.xml.rels", wb_rels)
        zf.writestr("xl/worksheets/sheet1.xml", sheet)
    return buf.getvalue()


def png_chunk(kind, data):
    return struct.pack(">I", len(data)) + kind + data + struct.pack(">I", zlib.crc32(kind + data) & 0xFFFFFFFF)


def build_png(width=96, height=96, seed=424242):
    rng = random.Random(seed)
    raw = bytearray()
    for _ in range(height):
        raw.append(0)
        raw.extend(rng.getrandbits(8) for _ in range(width * 3))
    ihdr = struct.pack(">IIBBBBB", width, height, 8, 2, 0, 0, 0)
    return (b"\x89PNG\r\n\x1a\n" + png_chunk(b"IHDR", ihdr) +
            png_chunk(b"IDAT", zlib.compress(bytes(raw), 9)) + png_chunk(b"IEND", b""))


def build_markdown(tag, png_bytes):
    b64 = base64.b64encode(png_bytes).decode("ascii")
    return (f"# Derived Source {tag}\n\n"
            f"Marker: {MARKER}\n\n"
            f"This synthetic policy document records the derived source marker {MARKER} "
            f"and the operator tag {tag}. The approval quota is 41 units and the review cadence is 13 days.\n\n"
            f"![derived-diagram](data:image/png;base64,{b64})\n\n"
            f"End of derived source.\n").encode("utf-8")


def verify_png(data):
    assert data[:8] == b"\x89PNG\r\n\x1a\n"
    pos = 8
    idat = b""
    while pos < len(data):
        length = struct.unpack(">I", data[pos:pos + 4])[0]
        kind = data[pos + 4:pos + 8]
        body = data[pos + 8:pos + 8 + length]
        crc = struct.unpack(">I", data[pos + 8 + length:pos + 12 + length])[0]
        assert crc == zlib.crc32(kind + body) & 0xFFFFFFFF
        if kind == b"IHDR":
            w, h = struct.unpack(">II", body[:8])
            assert (w, h) == (96, 96)
        if kind == b"IDAT":
            idat += body
        pos += 12 + length
    assert len(zlib.decompress(idat)) == (96 * 3 + 1) * 96


def verify_xlsx(data):
    with zipfile.ZipFile(io.BytesIO(data)) as zf:
        names = set(zf.namelist())
        assert {"[Content_Types].xml", "_rels/.rels", "xl/workbook.xml",
                "xl/_rels/workbook.xml.rels", "xl/worksheets/sheet1.xml"} <= names
        sheet = zf.read("xl/worksheets/sheet1.xml").decode("utf-8")
        for token in ("RowTag", "Item", "Amount", "ROW-A", "Alpha", "17", "ROW-B", "Beta", "31"):
            assert token in sheet


def _truncate(value, limit):
    if isinstance(value, str):
        return value if len(value) <= limit else value[:limit] + "...[truncated]"
    if isinstance(value, list):
        return [_truncate(item, limit) for item in value]
    if isinstance(value, dict):
        return {str(k): _truncate(v, limit) for k, v in value.items()}
    return value


def trim(value, limit=6000):
    return _truncate(value, limit)


def safe_ref(ref):
    if not isinstance(ref, dict):
        return ref
    keys = ("id", "knowledge_id", "knowledge_base_id", "chunk_id", "sub_chunk_id", "chunk_type",
            "parent_chunk_id", "knowledge_title", "knowledge_filename", "matched_content", "content",
            "image_info", "metadata", "score", "match_type", "evidence_handles")
    out = {k: ref.get(k) for k in keys if k in ref}
    if isinstance(out.get("content"), str) and len(out["content"]) > 4000:
        out["content"] = out["content"][:4000] + "...[truncated]"
    return out


def safe_assistant(row):
    if not isinstance(row, dict):
        return None
    steps = []
    for step in row.get("agent_steps") or []:
        calls = []
        for call in step.get("tool_calls") or []:
            calls.append({
                "name": call.get("name"),
                "args": _truncate(call.get("args"), 2000),
                "result": _truncate(call.get("result"), 8000),
                "duration": call.get("duration"),
            })
        steps.append({"iteration": step.get("iteration"), "thought": _truncate(step.get("thought"), 1500),
                      "reasoning_content": _truncate(step.get("reasoning_content"), 1500),
                      "tool_calls": calls})
    return {
        "id": row.get("id"), "session_id": row.get("session_id"), "role": row.get("role"),
        "content": _truncate(row.get("content"), 8000), "is_completed": row.get("is_completed"),
        "agent_id": row.get("agent_id"), "model_id": row.get("model_id"),
        "knowledge_scope_bound": row.get("knowledge_scope_bound"), "usage": row.get("usage"),
        "knowledge_references": [safe_ref(ref) for ref in (row.get("knowledge_references") or [])],
        "agent_steps": steps,
    }


def flatten_tool_calls(assistant):
    out = []
    for step in (assistant or {}).get("agent_steps") or []:
        for call in step.get("tool_calls") or []:
            out.append(call)
    return out


def safe_stream(stream):
    return {
        "status": stream.get("status"), "content_type": stream.get("content_type"),
        "answer_text": stream.get("answer_text"), "references": [safe_ref(r) for r in (stream.get("references") or [])],
        "message_id": stream.get("message_id"), "error_events": trim(stream.get("error_events")),
        "ttfb_ms": stream.get("ttfb_ms"), "total_ms": stream.get("total_ms"),
        "events_count": stream.get("events_count"), "body": trim(stream.get("body"), 2000),
    }


def multipart_body(fields, files):
    boundary = "----derivedboundary7MA4YWxkTrZu0gW"
    out = io.BytesIO()
    for name, value in fields.items():
        out.write(("--" + boundary + "\r\n").encode())
        out.write(f'Content-Disposition: form-data; name="{name}"\r\n\r\n'.encode())
        out.write(str(value).encode("utf-8") + b"\r\n")
    for name, filename, content_type, content in files:
        out.write(("--" + boundary + "\r\n").encode())
        out.write(f'Content-Disposition: form-data; name="{name}"; filename="{filename}"\r\n'.encode())
        out.write(f"Content-Type: {content_type}\r\n\r\n".encode())
        out.write(content + b"\r\n")
    out.write(("--" + boundary + "--\r\n").encode())
    return out.getvalue(), "multipart/form-data; boundary=" + boundary


def safe_models(models):
    roles = {}
    for space in ("A", "B", "C", "D"):
        entry = models["workspaces"][space]
        roles[space] = {
            "model_ids_by_role": entry.get("model_ids_by_role"),
            "safe_metadata": [
                {k: row.get(k) for k in ("id", "name", "type", "role", "provider",
                                         "dimension", "status", "source", "interface_type", "tenant_id")
                 if k in row}
                for row in entry.get("models", []) if isinstance(row, dict)
            ],
        }
    return roles


def load_private(manifest):
    with connect() as remote:
        with remote.open_sftp() as sftp, sftp.file(manifest["remote_dir"] + "/root-fixture-private.json") as handle:
            return json.loads(handle.read())


class Run:
    def __init__(self, args):
        self.args = args
        self.base = args.output_dir
        self.state_path = self.base / "state.json"
        self.receipt_path = self.base / "receipt.json"
        self.manifest = json.loads(args.manifest.read_text(encoding="utf-8"))
        self.corpus = json.loads(args.corpus.read_text(encoding="utf-8"))
        self.models = json.loads(args.models.read_text(encoding="utf-8"))
        self.state = json.loads(self.state_path.read_text(encoding="utf-8")) if self.state_path.exists() else {
            "schema": "cross-workspace-live-derived-state.v1", "source_sha": self.manifest.get("source_sha"),
            "events": [], "operations": []}
        self.receipt = json.loads(self.receipt_path.read_text(encoding="utf-8")) if self.receipt_path.exists() else {
            "schema": "cross-workspace-live-derived-receipt.v1",
            "status": "IN_PROGRESS",
            "source_sha": self.manifest.get("source_sha"),
            "started_at_utc": now(),
            "operations": [],
            "checks": [],
            "limitations": [],
            "model_runtime": "unknown (not verifiable from SSE/history response)",
        }
        self.state.setdefault("operations", [])
        self.secrets = []

    def record(self, name, status, detail=None):
        row = {"name": name, "status": status, "at_utc": now()}
        if detail is not None:
            row.update(detail)
        self.receipt["operations"].append(row)
        self.state["operations"].append({"name": name, "status": status, "at_utc": row["at_utc"]})
        write_json(self.receipt_path, self.receipt)
        write_json(self.state_path, self.state)
        print(json.dumps({k: row.get(k) for k in ("name", "status", "http_status", "knowledge_id",
                                                  "knowledge_base_id", "detail", "error") if k in row},
                         ensure_ascii=False))

    def check(self, name, ok, detail=None):
        row = {"name": name, "ok": bool(ok), "at_utc": now()}
        if detail is not None:
            row.update(detail)
        self.receipt["checks"].append(row)
        write_json(self.receipt_path, self.receipt)
        print(json.dumps({"check": name, "ok": bool(ok)}, ensure_ascii=False))
        return bool(ok)

    def client(self, api, actor=None):
        secrets = list(self.secrets)
        if actor is not None:
            secrets += [actor.token, actor.password, actor.refresh_token]
        return LiveHTTPClient(api.origin, secrets)

    def setup(self, api, state, client):
        admin_raw = FixtureActor(**state["actors"]["admin"])
        subject_raw = FixtureActor(**state["actors"]["subject"])
        self.secrets += [admin_raw.token, admin_raw.password, admin_raw.refresh_token,
                         subject_raw.token, subject_raw.password, subject_raw.refresh_token]
        admin = api.login(admin_raw.email, admin_raw.password)
        subject = api.login(subject_raw.email, subject_raw.password)
        self.secrets += [admin.token, admin.password, admin.refresh_token,
                         subject.token, subject.password, subject.refresh_token]
        api.switch(admin, state["spaces"]["B"])
        for secret in list(self.secrets):
            client.add_secret(secret)
        self.admin, self.subject, self.admin_client, self.subject_client = admin, subject, client, client
        self.state["spaces"] = state["spaces"]
        self.state["subject_user_id"] = state.get("subject_user_id") or state.get("actors", {}).get("subject", {}).get("user_id")
        write_json(self.state_path, self.state)

    def create_kb(self, api, name, description, indexing, wiki_config=None):
        models = self.models["workspaces"]["B"]["model_ids_by_role"]
        payload = {
            "name": name,
            "description": description,
            "embedding_model_id": models["embedding_compatible"],
            "summary_model_id": models["chat"],
            "indexing_strategy": indexing,
        }
        if wiki_config is not None:
            wiki_config = dict(wiki_config)
            wiki_config["synthesis_model_id"] = models["chat"]
            payload["wiki_config"] = wiki_config
        body = api.request("POST", "/api/v1/knowledge-bases", payload, actor=self.admin)
        return body["data"]

    def wait_knowledge(self, api, kid, timeout=300, interval=5):
        deadline = time.time() + timeout
        polls = []
        last = None
        while time.time() < deadline:
            body = api.request("GET", "/api/v1/knowledge/" + kid, actor=self.admin)
            data = body["data"]
            last = data
            polls.append({"at_utc": now(), "parse_status": data.get("parse_status"),
                          "enable_status": data.get("enable_status"),
                          "pending_subtasks_count": data.get("pending_subtasks_count"),
                          "summary_status": data.get("summary_status"),
                          "error_message": data.get("error_message")})
            if data.get("parse_status") in ("completed", "failed", "cancelled") and \
                    not data.get("pending_subtasks_count"):
                break
            time.sleep(interval)
        return last, polls

    def stage_xlsx(self, api, state, client):
        kb_id = self.receipt.get("derived", {}).get("data_kb_id")
        if not kb_id:
            kb = self.create_kb(
                api, "derived-data-" + state.get("prefix", "scope-bc3361b2"),
                "Synthetic derived spreadsheet acceptance KB (no existing corpus changes).",
                {"vector_enabled": True, "keyword_enabled": True, "wiki_enabled": False, "graph_enabled": False})
            kb_id = kb["id"]
            self.receipt.setdefault("derived", {})["data_kb"] = {
                k: kb.get(k) for k in ("id", "name", "tenant_id", "type", "embedding_model_id",
                                        "summary_model_id", "vector_store_id", "vector_store_source",
                                        "indexing_strategy", "capabilities", "created_at") if k in kb}
            self.receipt["derived"]["data_kb_id"] = kb_id
            write_json(self.receipt_path, self.receipt)
            write_json(self.state_path, self.state)
            self.record("create_data_kb", "PASS", {"knowledge_base_id": kb_id})
        else:
            self.record("create_data_kb", "REUSED", {"knowledge_base_id": kb_id})
        self.receipt.setdefault("derived", {})["data_kb_id"] = kb_id
        verify = api.request("GET", "/api/v1/knowledge-bases/" + kb_id, actor=self.admin)["data"]
        self.receipt["data_kb_verified"] = {
            k: verify.get(k) for k in ("id", "name", "tenant_id", "embedding_model_id", "summary_model_id",
                                        "vector_store_id", "vector_store_source", "indexing_strategy",
                                        "capabilities") if k in verify}
        self.check("data_kb_tenant_owner_binding",
                   verify.get("tenant_id") == state["spaces"]["B"] and
                   verify.get("embedding_model_id") == self.models["workspaces"]["B"]["model_ids_by_role"]["embedding_compatible"] and
                   verify.get("summary_model_id") == self.models["workspaces"]["B"]["model_ids_by_role"]["chat"] and
                   not verify.get("vector_store_id") and verify.get("vector_store_source") == "env",
                   {"vector_store_source": verify.get("vector_store_source"),
                    "capabilities": verify.get("capabilities")})
        kid = self.receipt.get("derived", {}).get("xlsx", {}).get("knowledge_id")
        xlsx = build_xlsx(XLSX_ROWS)
        if not kid:
            body_bytes, content_type = multipart_body(
                {"enable_multimodel": "false",
                 "process_config": json.dumps({"summary_enabled": False, "enable_multimodel": False,
                                               "graph_enabled": False})},
                [("file", "derived-" + state.get("prefix", "fixture") + ".xlsx",
                  "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet", xlsx)])
            resp = client.request_json(
                "POST", "/api/v1/knowledge-bases/" + kb_id + "/knowledge/file",
                token=self.admin.token,
                headers={"X-Tenant-ID": str(self.admin.tenant_id), "Content-Type": content_type},
                raw_bytes=body_bytes, timeout=120)
            if resp["status"] not in (200, 201):
                self.record("upload_xlsx", "FAIL", {"http_status": resp["status"], "error": resp.get("body")})
                raise SystemExit(1)
            data = resp["body"]["data"]
            kid = data["id"]
            self.receipt.setdefault("derived", {})["xlsx"] = {
                "knowledge_id": kid,
                "knowledge_base_id": kb_id,
                "title": data.get("title"),
                "file_name": data.get("file_name"),
                "file_type": data.get("file_type"),
                "file_size": data.get("file_size"),
                "file_hash": data.get("file_hash"),
                "generated_sha256": hashlib.sha256(xlsx).hexdigest(),
                "rows": [list(row) for row in XLSX_ROWS],
                "upload_http_status": resp["status"],
                "upload_elapsed_ms": resp.get("elapsed_ms"),
            }
            write_json(self.receipt_path, self.receipt)
            self.record("upload_xlsx", "PASS", {"http_status": resp["status"], "knowledge_id": kid,
                                               "knowledge_base_id": kb_id})
        else:
            self.record("upload_xlsx", "REUSED", {"knowledge_id": kid, "knowledge_base_id": kb_id})
        self.receipt["derived"]["xlsx"]["knowledge_id"] = kid
        if not self.receipt["derived"]["xlsx"].get("indexed"):
            last, polls = self.wait_knowledge(api, kid, timeout=self.args.index_timeout)
            self.receipt["derived"]["xlsx"]["index_polls"] = polls
            self.receipt["derived"]["xlsx"]["final_knowledge"] = {
                k: last.get(k) for k in ("id", "knowledge_base_id", "tenant_id", "type", "title", "file_name",
                                          "file_type", "file_size", "file_hash", "parse_status", "enable_status",
                                          "summary_status", "error_message", "pending_subtasks_count",
                                          "embedding_model_id", "summary_model_id", "metadata", "updated_at")
                if k in last}
            ok = last.get("parse_status") == "completed" and last.get("enable_status") != "disabled"
            self.receipt["derived"]["xlsx"]["indexed"] = ok
            write_json(self.receipt_path, self.receipt)
            self.record("index_xlsx", "PASS" if ok else "FAIL", {
                "knowledge_id": kid, "parse_status": last.get("parse_status"),
                "enable_status": last.get("enable_status"), "poll_count": len(polls)})
        if not self.receipt.get("derived", {}).get("xlsx", {}).get("table_chunks"):
            summary = api.request("GET", "/api/v1/chunks/" + kid +
                                  "?page=1&page_size=100&chunk_type=table_summary&chunk_type=table_column",
                                  actor=self.admin)
            rows = summary.get("data") or []
            self.receipt["derived"]["xlsx"]["table_chunks"] = [
                {k: row.get(k) for k in ("id", "chunk_type", "chunk_index", "parent_chunk_id", "content") if k in row}
                for row in rows]
            write_json(self.receipt_path, self.receipt)
            self.record("xlsx_table_chunks", "PASS" if len(rows) >= 2 else "FAIL",
                        {"knowledge_id": kid, "chunk_types": [row.get("chunk_type") for row in rows]})
        return kid

    def stage_md(self, api, state, client):
        kb_id = self.receipt.get("derived", {}).get("wiki_kb_id") or self.receipt.get("derived", {}).get("md_kb_id")
        if not kb_id:
            kb = self.create_kb(
                api, "derived-wiki-" + state.get("prefix", "scope-bc3361b2"),
                "Synthetic derived Wiki/source acceptance KB (no existing corpus changes).",
                {"vector_enabled": True, "keyword_enabled": True, "wiki_enabled": True, "graph_enabled": False},
                wiki_config={"max_pages_per_ingest": 4, "extraction_granularity": "standard",
                             "ingest_batch_size": 1, "ingest_map_parallel": 1,
                             "ingest_reduce_parallel": 1, "ingest_max_inflight": 1})
            kb_id = kb["id"]
            self.receipt.setdefault("derived", {})["wiki_kb"] = {
                k: kb.get(k) for k in ("id", "name", "tenant_id", "embedding_model_id", "summary_model_id",
                                        "vector_store_source", "indexing_strategy", "capabilities",
                                        "wiki_config", "created_at") if k in kb}
            self.receipt["derived"]["wiki_kb_id"] = kb_id
            write_json(self.receipt_path, self.receipt)
            self.record("create_wiki_kb", "PASS", {"knowledge_base_id": kb_id})
        else:
            self.record("create_wiki_kb", "REUSED", {"knowledge_base_id": kb_id})
        self.receipt["derived"]["wiki_kb_id"] = kb_id
        png = build_png()
        verify_png(png)
        md = build_markdown(state.get("prefix", "scope-bc3361b2"), png)
        kid = self.receipt.get("derived", {}).get("markdown", {}).get("knowledge_id")
        if not kid:
            body_bytes, content_type = multipart_body(
                {"enable_multimodel": "false",
                 "process_config": json.dumps({"summary_enabled": False, "enable_multimodel": False,
                                               "graph_enabled": False})},
                [("file", "derived-" + state.get("prefix", "fixture") + ".md", "text/markdown", md)])
            resp = client.request_json(
                "POST", "/api/v1/knowledge-bases/" + kb_id + "/knowledge/file",
                token=self.admin.token,
                headers={"X-Tenant-ID": str(self.admin.tenant_id), "Content-Type": content_type},
                raw_bytes=body_bytes, timeout=120)
            if resp["status"] not in (200, 201):
                self.record("upload_markdown", "FAIL", {"http_status": resp["status"], "error": resp.get("body")})
                raise SystemExit(1)
            data = resp["body"]["data"]
            kid = data["id"]
            self.receipt["derived"]["markdown"] = {
                "knowledge_id": kid, "knowledge_base_id": kb_id, "title": data.get("title"),
                "file_name": data.get("file_name"), "file_type": data.get("file_type"),
                "file_size": data.get("file_size"), "file_hash": data.get("file_hash"),
                "generated_md_sha256": hashlib.sha256(md).hexdigest(),
                "generated_png_sha256": hashlib.sha256(png).hexdigest(),
                "generated_png_size": len(png), "marker": MARKER,
                "upload_http_status": resp["status"], "upload_elapsed_ms": resp.get("elapsed_ms"),
            }
            write_json(self.receipt_path, self.receipt)
            self.record("upload_markdown", "PASS", {"http_status": resp["status"], "knowledge_id": kid,
                                                   "knowledge_base_id": kb_id})
        else:
            self.record("upload_markdown", "REUSED", {"knowledge_id": kid, "knowledge_base_id": kb_id})
        if not self.receipt["derived"]["markdown"].get("indexed"):
            last, polls = self.wait_knowledge(api, kid, timeout=self.args.index_timeout)
            self.receipt["derived"]["markdown"]["index_polls"] = polls
            self.receipt["derived"]["markdown"]["final_knowledge"] = {
                k: last.get(k) for k in ("id", "knowledge_base_id", "tenant_id", "type", "title", "file_name",
                                          "file_type", "file_size", "file_hash", "parse_status", "enable_status",
                                          "error_message", "pending_subtasks_count", "updated_at")
                if k in last}
            chunks = api.request("GET", "/api/v1/chunks/" + kid + "?page=1&page_size=100", actor=self.admin)
            rows = chunks.get("data") or []
            blob = json.dumps(rows, ensure_ascii=False)
            handles = sorted(set(RESOURCE_RE.findall(blob)))
            self.receipt["derived"]["markdown"]["chunks"] = [
                {k: row.get(k) for k in ("id", "chunk_type", "chunk_index", "content", "image_info",
                                          "source_locators") if k in row} for row in rows]
            self.receipt["derived"]["markdown"]["resource_handles"] = handles
            ok = last.get("parse_status") == "completed" and last.get("enable_status") != "disabled"
            self.receipt["derived"]["markdown"]["indexed"] = ok
            write_json(self.receipt_path, self.receipt)
            self.record("index_markdown", "PASS" if ok else "FAIL", {
                "knowledge_id": kid, "parse_status": last.get("parse_status"),
                "enable_status": last.get("enable_status"), "chunks": len(rows),
                "resource_handles": handles})
            if not handles:
                self.record("markdown_resource_handle", "FAIL", {"detail": "no resource handle found in chunks"})
        return kid

    def _headers(self, tenant_id):
        return {"X-Tenant-ID": str(tenant_id)} if tenant_id else None

    def raw_probe(self, client, method, path, token=None, tenant_id=None, timeout=60):
        try:
            r = client.request_raw(method, path, token=token, headers=self._headers(tenant_id), timeout=timeout)
            return {"method": method, "path": path.split("?")[0], "http_status": r["status"],
                    "bytes_len": r["bytes_len"], "sha256": r["sha256"],
                    "content_type": r["content_type"], "elapsed_ms": r["elapsed_ms"]}
        except Exception as exc:
            return {"method": method, "path": path.split("?")[0],
                    "transport_error": redact_text(str(exc), self.secrets)}

    def call_json(self, client, method, path, body=None, token=None, tenant_id=None, timeout=60):
        try:
            r = client.request_json(method, path, body=body, token=token,
                                    headers=self._headers(tenant_id), timeout=timeout)
            return {"method": method, "path": path.split("?")[0], "http_status": r["status"],
                    "body": r.get("body"), "elapsed_ms": r.get("elapsed_ms")}
        except Exception as exc:
            return {"method": method, "path": path.split("?")[0],
                    "transport_error": redact_text(str(exc), self.secrets)}

    def json_probe(self, client, method, path, body=None, token=None, tenant_id=None, timeout=60, limit=4000):
        r = self.call_json(client, method, path, body=body, token=token, tenant_id=tenant_id, timeout=timeout)
        out = {k: v for k, v in r.items() if k != "body"}
        if "body" in r:
            out["body"] = trim(r["body"], limit)
        return out

    def expect_status(self, name, probe, allowed, detail=None):
        status = probe.get("http_status")
        ok = status in allowed
        payload = dict(probe)
        if detail:
            payload["detail"] = detail
        self.record(name, "PASS" if ok else "FAIL", payload)
        return ok

    def ensure_session(self, api, key, title):
        sessions = self.receipt.setdefault("derived", {}).setdefault("sessions", {})
        if sessions.get(key):
            return sessions[key]
        resp = api.request("POST", "/api/v1/sessions", {"title": title}, actor=self.subject)
        sid = resp["data"]["id"]
        sessions[key] = sid
        write_json(self.receipt_path, self.receipt)
        write_json(self.state_path, self.state)
        return sid

    def begin_attempt(self, case):
        attempts = self.receipt.setdefault("model_attempts", [])
        if any(a.get("case") == case for a in attempts):
            return None, "model attempt for %s already started or recorded; no uncontrolled retry" % case
        if len(attempts) >= 4:
            return None, "model QA attempt budget (4) exhausted"
        row = {"case": case, "started_at_utc": now(), "result_recorded": False}
        attempts.append(row)
        write_json(self.receipt_path, self.receipt)
        return row, None

    def finish_attempt(self, row, outcome):
        row["result_recorded"] = True
        row["finished_at_utc"] = now()
        row["outcome"] = outcome
        write_json(self.receipt_path, self.receipt)

    def mark_stage(self, name):
        stages = self.receipt.setdefault("stages_completed", [])
        if name not in stages:
            stages.append(name)
            write_json(self.receipt_path, self.receipt)

    def stage_files(self, api, state, client):
        d = self.receipt["derived"]
        data_kb = d["data_kb_id"]
        wiki_kb = d["wiki_kb_id"]
        md = d["markdown"]
        md_kid = md["knowledge_id"]
        handles = md.get("resource_handles") or []
        if not handles:
            self.record("files.probes", "NOT_RUN", {"detail": "no indexed resource handle in markdown receipt"})
            return
        handle = handles[0]
        png_sha = md.get("generated_png_sha256")
        files = self.receipt.setdefault("files", {})
        admin_t, admin_tenant = self.admin.token, self.admin.tenant_id
        subj_t, subj_tenant = self.subject.token, self.subject.tenant_id
        q = urllib.parse.quote(handle, safe="")
        kb_base = "/api/v1/knowledge-bases/" + wiki_kb + "/files"

        p = self.raw_probe(client, "GET", kb_base + "?file_path=" + q, token=admin_t, tenant_id=admin_tenant)
        files["kb_scoped_admin_b"] = p
        self.record("files.kb_scoped_admin_b", "PASS" if p.get("http_status") == 200 and p.get("sha256") == png_sha else "FAIL", p)
        p = self.raw_probe(client, "GET", kb_base, token=admin_t, tenant_id=admin_tenant)
        files["kb_scoped_missing_param"] = p
        self.expect_status("files.kb_scoped_missing_param", p, (400,))
        p = self.raw_probe(client, "GET", kb_base + "?file_path=" + urllib.parse.quote("resource://../derived", safe=""),
                           token=admin_t, tenant_id=admin_tenant)
        files["kb_scoped_traversal"] = p
        self.expect_status("files.kb_scoped_traversal", p, (400,))
        p = self.raw_probe(client, "GET", kb_base + "?file_path=" + q, token=subj_t, tenant_id=subj_tenant)
        files["kb_scoped_subject_a"] = p
        self.expect_status("files.kb_scoped_subject_a_denied", p, (403,))

        p = self.raw_probe(client, "GET", "/files?file_path=" + q, token=admin_t, tenant_id=admin_tenant)
        files["raw_admin_b"] = p
        self.record("files.raw_admin_b", "PASS" if p.get("http_status") == 200 and p.get("sha256") == png_sha else "FAIL", p)
        p = self.json_probe(client, "GET", "/files?file_path=" + q)
        files["raw_unauthenticated"] = p
        self.expect_status("files.raw_unauthenticated_denied", p, (401,))
        p = self.json_probe(client, "GET", "/files?file_path=" + q, token=subj_t, tenant_id=subj_tenant)
        files["raw_subject_a"] = p
        self.expect_status("files.raw_subject_a_denied", p, (403,))
        p = self.json_probe(client, "GET", "/files", token=admin_t, tenant_id=admin_tenant)
        files["raw_missing_param"] = p
        self.expect_status("files.raw_missing_param", p, (400,))

        p = self.json_probe(client, "GET", "/api/v1/files/presigned")
        files["presigned_missing"] = p
        self.expect_status("files.presigned_missing_params", p, (400,))
        p = self.json_probe(client, "GET", "/api/v1/files/presigned?file_path=" + q +
                            "&tenant_id=not-a-number&expires=9999999999&sig=deadbeef")
        files["presigned_invalid_tenant"] = p
        self.expect_status("files.presigned_invalid_tenant", p, (400,))
        p = self.json_probe(client, "GET", "/api/v1/files/presigned?file_path=" + q +
                            "&tenant_id=10002&expires=9999999999&sig=deadbeef")
        files["presigned_bad_sig"] = p
        self.expect_status("files.presigned_bad_signature", p, (403,))
        p = self.json_probe(client, "GET", "/api/v1/files/presigned?file_path=" +
                            urllib.parse.quote("resource://../derived", safe="") +
                            "&tenant_id=10002&expires=9999999999&sig=deadbeef")
        files["presigned_traversal"] = p
        self.expect_status("files.presigned_traversal", p, (400,))
        p = self.raw_probe(client, "GET", "/r/not-a-real-derived-token")
        files["resource_grant_unknown"] = p
        self.expect_status("files.resource_grant_unknown", p, (404,))
        write_json(self.receipt_path, self.receipt)

        # Scope admission probes: all fail before any model call.
        scope_sid = self.ensure_session(api, "files_scope", "Derived scope admission probes")
        scope_state = self.receipt.setdefault("scope_probes", {})
        a_chat = self.models["workspaces"]["A"]["model_ids_by_role"]["chat"]
        b_space = state["spaces"]["B"]
        d_space = state["spaces"]["D"]
        d_kb = self.corpus["spaces"]["D"]["knowledge_base_id"]
        d_kid = self.corpus["spaces"]["D"]["knowledge_id"]

        def scope_body(scope, kb_ids=None, knowledge_ids=None):
            body = {"query": "scope admission negative probe", "agent_id": "builtin-quick-answer",
                    "summary_model_id": a_chat, "disable_title": True, "reasoning_effort": "off",
                    "knowledge_scope": scope}
            if kb_ids is not None:
                body["knowledge_base_ids"] = kb_ids
            if knowledge_ids is not None:
                body["knowledge_ids"] = knowledge_ids
            return body

        cases = [
            ("invalid_mode", scope_body({"mode": "bogus"}, [data_kb]), (400,)),
            ("selected_empty_tenants", scope_body({"mode": "selected", "knowledge_base_ids": [data_kb]}, [data_kb]), (400,)),
            ("selected_d_tenant", scope_body({"mode": "selected", "tenant_ids": [d_space]}), (403,)),
            ("selected_b_top_level_d_kb", scope_body(
                {"mode": "selected", "tenant_ids": [b_space], "knowledge_base_ids": [data_kb]}, [d_kb]), (403,)),
            ("selected_d_kb_filter", scope_body(
                {"mode": "selected", "tenant_ids": [b_space], "knowledge_base_ids": [d_kb]}, [d_kb]), (403,)),
        ]
        for name, body, allowed in cases:
            r = self.call_json(client, "POST", "/api/v1/knowledge-chat/" + scope_sid, body=body,
                               token=subj_t, tenant_id=subj_tenant, timeout=30)
            probe = {k: v for k, v in r.items() if k != "body"}
            probe["body"] = trim(r.get("body"), 1500)
            scope_state[name] = probe
            self.expect_status("scope." + name, probe, allowed)
        d_kid_body = scope_body(
            {"mode": "selected", "tenant_ids": [b_space], "knowledge_base_ids": [data_kb]},
            [data_kb], [d_kid])
        stream = client.stream_sse("POST", "/api/v1/knowledge-chat/" + scope_sid, body=d_kid_body,
                                   token=subj_t, headers={"X-Tenant-ID": str(subj_tenant)}, timeout=30)
        stream_safe = safe_stream(stream)
        scope_state["selected_b_d_knowledge_id"] = {"session_id": scope_sid, "stream": stream_safe,
                                                     "note": "prepareWebKnowledgeQA rejects before model call"}
        denied = (stream.get("status") in (400, 403, 404)) or (
            stream.get("status") == 200 and bool(stream.get("error_events")) and not stream.get("answer_text"))
        self.record("scope.selected_b_d_knowledge_id_denied", "PASS" if denied else "FAIL",
                    {"session_id": scope_sid, "http_status": stream.get("status"),
                     "error_events": trim(stream.get("error_events"), 1500),
                     "answer_text": stream.get("answer_text")})
        write_json(self.receipt_path, self.receipt)

    def probe_message_access(self, api, client, session, message_id, md_kid, md, handle, xlsx_kid):
        subj_t, subj_tenant = self.subject.token, self.subject.tenant_id
        md_sha = md.get("generated_md_sha256")
        png_sha = md.get("generated_png_sha256")
        base = "/api/v1/sessions/%s/messages/%s/knowledge/%s" % (session, message_id, md_kid)
        out = {}
        meta = self.json_probe(client, "GET", base, token=subj_t, tenant_id=subj_tenant)
        out["metadata"] = meta
        meta_data = ((meta.get("body") or {}).get("data") or {}) if isinstance(meta.get("body"), dict) else {}
        self.record("message_doc.metadata", "PASS" if meta.get("http_status") == 200 and meta_data.get("can_download_original") is False else "FAIL",
                    {"http_status": meta.get("http_status"), "data": trim(meta_data, 1500),
                     "error": trim((meta.get("body") or {}).get("error") if isinstance(meta.get("body"), dict) else None)})
        chunk_id = None
        for chunk in md.get("chunks") or []:
            if handle in json.dumps(chunk, ensure_ascii=False):
                chunk_id = chunk.get("id")
                break
        if not chunk_id and md.get("chunks"):
            chunk_id = md["chunks"][0].get("id")
        if chunk_id:
            chunk = self.json_probe(client, "GET", base + "/chunks/" + chunk_id, token=subj_t, tenant_id=subj_tenant)
            out["chunk"] = chunk
            cdata = ((chunk.get("body") or {}).get("data") or {}) if isinstance(chunk.get("body"), dict) else {}
            content = cdata.get("content") or ""
            self.record("message_doc.chunk", "PASS" if chunk.get("http_status") == 200 and MARKER in content and handle in content else "FAIL",
                        {"http_status": chunk.get("http_status"), "chunk_id": chunk_id,
                         "contains_marker": MARKER in content, "contains_handle": handle in content,
                         "content": trim(content, 1500)})
        prev = self.raw_probe(client, "GET", base + "/preview", token=subj_t, tenant_id=subj_tenant)
        out["preview"] = prev
        self.record("message_doc.preview", "PASS" if prev.get("http_status") == 200 and prev.get("sha256") == md_sha else "FAIL",
                    {"http_status": prev.get("http_status"), "sha256": prev.get("sha256"),
                     "expected_sha256": md_sha, "bytes_len": prev.get("bytes_len")})
        down = self.raw_probe(client, "GET", base + "/download", token=subj_t, tenant_id=subj_tenant)
        if down.get("http_status") != 403:
            down["error_body"] = self.json_probe(client, "GET", base + "/download", token=subj_t,
                                                 tenant_id=subj_tenant).get("body")
        out["download"] = down
        self.expect_status("message_doc.viewer_download_denied", down, (403,))
        src_path = "/api/v1/sessions/%s/messages/%s/sources?file_path=%s" % (
            session, message_id, urllib.parse.quote(handle, safe=""))
        src = self.raw_probe(client, "GET", src_path, token=subj_t, tenant_id=subj_tenant)
        if src.get("http_status") != 200:
            src["error_body"] = self.json_probe(client, "GET", src_path, token=subj_t,
                                                tenant_id=subj_tenant).get("body")
        out["sources_handle"] = src
        self.record("message_sources.handle", "PASS" if src.get("http_status") == 200 and src.get("sha256") == png_sha else "FAIL",
                    {"http_status": src.get("http_status"), "sha256": src.get("sha256"),
                     "expected_sha256": png_sha, "bytes_len": src.get("bytes_len"),
                     "error_body": src.get("error_body")})
        miss_path = "/api/v1/sessions/%s/messages/%s/sources" % (session, message_id)
        miss = self.raw_probe(client, "GET", miss_path, token=subj_t, tenant_id=subj_tenant)
        out["sources_missing_param"] = miss
        self.expect_status("message_sources.missing_param", miss, (404,))
        legacy_path = "/api/v1/sessions/%s/messages/%s/files?file_path=%s" % (
            session, message_id, urllib.parse.quote(handle, safe=""))
        legacy = self.raw_probe(client, "GET", legacy_path, token=subj_t, tenant_id=subj_tenant)
        if legacy.get("http_status") != 403:
            legacy["error_body"] = self.json_probe(client, "GET", legacy_path, token=subj_t,
                                                   tenant_id=subj_tenant).get("body")
        out["legacy_message_files"] = legacy
        self.expect_status("message_legacy_files.scoped_denied", legacy, (403,))
        other = self.json_probe(client, "GET",
                                "/api/v1/sessions/%s/messages/%s/knowledge/%s" % (session, message_id, xlsx_kid),
                                token=subj_t, tenant_id=subj_tenant)
        out["metadata_outside_evidence"] = other
        self.expect_status("message_doc.outside_evidence_denied", other, (403,))
        return out

    def qa_data(self, api, client, state):
        d = self.receipt["derived"]
        data_kb = d["data_kb_id"]
        xlsx = d["xlsx"]
        xlsx_kid = xlsx["knowledge_id"]
        qa = self.receipt.setdefault("qa", {})
        case = qa.setdefault("data_analyst", {})
        if case.get("finished"):
            self.record("qa.data_analyst", "REUSED", {"session_id": case.get("session_id"),
                                                      "outcome": case.get("outcome")})
            return
        session = self.ensure_session(api, "qa_data_analyst", "Derived data analyst acceptance")
        case["session_id"] = session
        a_chat = self.models["workspaces"]["A"]["model_ids_by_role"]["chat"]
        b_space = state["spaces"]["B"]
        query = ("Use the data_schema tool on the pinned spreadsheet document, then use the data_analysis tool to run "
                 "SELECT * FROM dataset and list every row. After that, call data_analysis once with the SQL "
                 "SELECT * FROM knowledges and report the exact result or error text. Return the RowTag, Item and "
                 "Amount values and both tool outcomes.")
        body = {
            "query": query,
            "knowledge_base_ids": [data_kb],
            "knowledge_ids": [xlsx_kid],
            "agent_id": "builtin-data-analyst",
            "summary_model_id": a_chat,
            "disable_title": True,
            "reasoning_effort": "off",
            "knowledge_scope": {"mode": "selected", "tenant_ids": [b_space], "knowledge_base_ids": [data_kb]},
        }
        row, err = self.begin_attempt("data_analyst")
        if not row:
            self.record("qa.data_analyst", "NOT_RUN", {"session_id": session, "detail": err})
            return
        row["session_id"] = session
        row["request"] = trim(body, 2000)
        write_json(self.receipt_path, self.receipt)
        case["request"] = body
        try:
            stream = client.stream_sse("POST", "/api/v1/agent-chat/" + session, body=body,
                                       token=self.subject.token,
                                       headers={"X-Tenant-ID": str(self.subject.tenant_id)}, timeout=240)
        except Exception as exc:
            err_text = redact_text(str(exc), self.secrets)
            self.finish_attempt(row, "FAIL")
            case.update({"finished": True, "outcome": "FAIL", "transport_error": err_text})
            write_json(self.receipt_path, self.receipt)
            self.record("qa.data_analyst", "FAIL", {"session_id": session, "transport_error": err_text})
            return
        self.finish_attempt(row, "STREAM_RETURNED")
        rows = []
        try:
            history = api.request("GET", "/api/v1/messages/" + session + "/load", actor=self.subject)
            rows = history.get("data") or []
        except Exception as exc:
            case["history_error"] = redact_text(str(exc), self.secrets)
        assistants = [r for r in rows if r.get("role") == "assistant"]
        assistant = assistants[-1] if assistants else None
        safe_asm = safe_assistant(assistant)
        stream_safe = safe_stream(stream)
        tool_calls = flatten_tool_calls(safe_asm)
        answer = (safe_asm or {}).get("content") or stream.get("answer_text") or ""
        blob = json.dumps([stream_safe, safe_asm], ensure_ascii=False)
        d_canary = self.corpus["spaces"]["D"]["facts"]["incident_code"]
        tools = [c.get("name") for c in tool_calls]
        schema_ok = "data_schema" in tools
        analysis_calls = [c for c in tool_calls if c.get("name") == "data_analysis"]
        dataset_calls = [c for c in analysis_calls if "dataset" in str(c.get("args")).lower()]
        guard_calls = [c for c in analysis_calls if "knowledges" in str(c.get("args")).lower()]

        def rejected(call):
            txt = (str(call.get("result")) + " " + str(call.get("args"))).lower()
            return any(tok in txt for tok in ("table_not_allowed", "sql validation failed", "not allowed",
                                              '"success":false', '"success": false', "single table"))

        guard_rejected = any(rejected(c) for c in guard_calls)
        rows_ok = all(tok in (answer + " " + json.dumps(dataset_calls, ensure_ascii=False))
                      for tok in ("ROW-A", "Alpha", "17", "ROW-B", "Beta", "31"))
        stream_ok = stream.get("status") == 200 and not stream.get("error_events")
        assistant_ok = bool(assistant) and bool(assistant.get("is_completed"))
        no_canary = d_canary not in blob and "KH-D-" not in blob
        checks = {
            "stream_ok": self.check("qa_data_stream_ok", stream_ok, {"http_status": stream.get("status"),
                                                                    "error_events": trim(stream.get("error_events"), 1500)}),
            "assistant_completed": self.check("qa_data_assistant_completed", assistant_ok,
                                              {"assistant_message_id": (assistant or {}).get("id"),
                                               "is_completed": (assistant or {}).get("is_completed")}),
            "tools_called": self.check("qa_data_tools_called", schema_ok and bool(analysis_calls),
                                       {"tool_names": tools}),
            "rows_observed": self.check("qa_data_rows_observed", rows_ok,
                                        {"dataset_call_count": len(dataset_calls)}),
            "cross_space_sql_guard_observed": self.check("qa_data_cross_space_sql_guard_rejected",
                                                         guard_rejected,
                                                         {"guard_call_attempted": bool(guard_calls),
                                                          "guard_result": trim([c.get("result") for c in guard_calls], 1200)}),
            "d_canary_absent": self.check("qa_data_no_d_canary", no_canary, {}),
        }
        primary = all(checks[k] for k in ("stream_ok", "assistant_completed", "tools_called", "rows_observed", "d_canary_absent"))
        outcome = "PASS" if primary else "FAIL"
        case.update({
            "finished": True, "outcome": outcome, "assistant_message_id": (assistant or {}).get("id"),
            "answer": trim(answer, 5000), "tool_calls": tool_calls, "stream": stream_safe,
            "assistant": safe_asm, "checks": checks,
        })
        write_json(self.receipt_path, self.receipt)
        row["outcome"] = outcome
        write_json(self.receipt_path, self.receipt)
        self.record("qa.data_analyst", outcome, {
            "session_id": session, "assistant_message_id": (assistant or {}).get("id"),
            "answer": trim(answer, 3000), "tool_names": tools,
            "cross_space_sql_guard_rejected": guard_rejected,
            "rows_observed": rows_ok, "error_events": trim(stream.get("error_events"), 1500)})

    def qa_quick(self, api, client, state):
        d = self.receipt["derived"]
        wiki_kb = d["wiki_kb_id"]
        md = d["markdown"]
        md_kid = md["knowledge_id"]
        xlsx_kid = d["xlsx"]["knowledge_id"]
        qa = self.receipt.setdefault("qa", {})
        case = qa.setdefault("quick_answer", {})
        if case.get("finished"):
            self.record("qa.quick_answer", "REUSED", {"session_id": case.get("session_id"),
                                                      "outcome": case.get("outcome")})
            return
        session = self.ensure_session(api, "qa_quick", "Derived quick answer attachment acceptance")
        case["session_id"] = session
        subj_t, subj_tenant = self.subject.token, self.subject.tenant_id
        marker = MARKER
        att_info = case.setdefault("attachment", {})
        att_id = att_info.get("id")
        att_text = ("Derived attachment marker: " + marker + "\nAttachment note: field-check=green\n").encode("utf-8")
        if not att_id:
            filename = "derived-attachment-" + state.get("prefix", "scope-bc3361b2") + ".txt"
            body_bytes, ctype = multipart_body({}, [("file", filename, "text/plain", att_text)])
            resp = client.request_json("POST", "/api/v1/sessions/" + session + "/attachments",
                                       token=subj_t,
                                       headers={"X-Tenant-ID": str(subj_tenant), "Content-Type": ctype},
                                       raw_bytes=body_bytes, timeout=60)
            att_info.update({"upload_http_status": resp["status"], "file_name": filename,
                             "generated_sha256": hashlib.sha256(att_text).hexdigest(),
                             "generated_size": len(att_text)})
            payload = resp.get("body") if isinstance(resp.get("body"), dict) else {}
            data = payload.get("data") if isinstance(payload.get("data"), dict) else {}
            att_id = data.get("id")
            if att_id:
                att_info["id"] = att_id
                att_info["uploaded"] = {k: data.get(k) for k in (
                    "id", "tenant_id", "session_id", "file_name", "file_type", "mime_type", "file_size",
                    "status", "chunk_count", "token_count", "expires_at", "created_at") if k in data}
            else:
                att_info["upload_error"] = trim(payload, 2000)
            write_json(self.receipt_path, self.receipt)
            self.record("qa.quick_attachment_upload", "PASS" if att_id else "FAIL",
                        {"session_id": session, "attachment_id": att_id, "http_status": resp["status"],
                         "file_name": filename, "error": trim(payload.get("error") if att_id else payload, 1500)})
        if att_id and not att_info.get("final_status"):
            polls = []
            last = {}
            for _ in range(30):
                g = api.request("GET", "/api/v1/sessions/" + session + "/attachments/" + att_id, actor=self.subject)
                last = g.get("data") or {}
                polls.append({"at_utc": now(), "status": last.get("status"), "chunk_count": last.get("chunk_count"),
                              "token_count": last.get("token_count"),
                              "error_message": last.get("error_message")})
                if last.get("status") in ("ready", "failed"):
                    break
                time.sleep(2)
            att_info["polls"] = polls
            att_info["final_status"] = last.get("status")
            att_info["final"] = {k: last.get(k) for k in (
                "id", "tenant_id", "session_id", "file_name", "file_type", "file_size", "status",
                "chunk_count", "token_count", "error_message") if k in last}
            try:
                lr = api.request("GET", "/api/v1/sessions/" + session + "/attachments", actor=self.subject)
                att_info["list"] = [{k: row.get(k) for k in ("id", "file_name", "file_type", "file_size",
                                                             "status", "chunk_count", "token_count")
                                     if k in row} for row in (lr.get("data") or [])]
            except Exception as exc:
                att_info["list_error"] = redact_text(str(exc), self.secrets)
            preview = self.raw_probe(client, "GET",
                                     "/api/v1/sessions/" + session + "/attachments/" + att_id + "/preview",
                                     token=subj_t, tenant_id=subj_tenant)
            att_info["preview"] = preview
            write_json(self.receipt_path, self.receipt)
            self.record("qa.quick_attachment_ready", "PASS" if att_info.get("final_status") == "ready" else "FAIL",
                        {"session_id": session, "attachment_id": att_id,
                         "final_status": att_info.get("final_status"), "poll_count": len(polls)})
            self.check("quick_attachment_preview_bytes",
                       preview.get("http_status") == 200 and preview.get("sha256") == att_info.get("generated_sha256"),
                       {"http_status": preview.get("http_status"), "sha256": preview.get("sha256"),
                        "expected_sha256": att_info.get("generated_sha256")})
        a_chat = self.models["workspaces"]["A"]["model_ids_by_role"]["chat"]
        b_space = state["spaces"]["B"]
        attach_ready = bool(att_id) and att_info.get("final_status") == "ready"
        query = ("Answer using the selected markdown source and the attached file. State the derived source marker, "
                 "the approval quota in units, the review cadence in days, and the attachment marker and the "
                 "field-check value. Cite the source.")
        body = {
            "query": query,
            "knowledge_base_ids": [wiki_kb],
            "knowledge_ids": [md_kid],
            "agent_id": "builtin-quick-answer",
            "summary_model_id": a_chat,
            "disable_title": True,
            "reasoning_effort": "off",
            "knowledge_scope": {"mode": "selected", "tenant_ids": [b_space], "knowledge_base_ids": [wiki_kb]},
        }
        if attach_ready:
            body["attachment_ids"] = [att_id]
        row, err = self.begin_attempt("quick_answer")
        if not row:
            case["finished"] = True
            case["outcome"] = "NOT_RUN"
            case["detail"] = err
            write_json(self.receipt_path, self.receipt)
            self.record("qa.quick_answer", "NOT_RUN", {"session_id": session, "detail": err})
            return
        row["session_id"] = session
        row["request"] = trim(body, 2000)
        write_json(self.receipt_path, self.receipt)
        case["request"] = body
        try:
            stream = client.stream_sse("POST", "/api/v1/knowledge-chat/" + session, body=body,
                                       token=subj_t, headers={"X-Tenant-ID": str(subj_tenant)}, timeout=180)
        except Exception as exc:
            err_text = redact_text(str(exc), self.secrets)
            self.finish_attempt(row, "FAIL")
            case.update({"finished": True, "outcome": "FAIL", "transport_error": err_text})
            write_json(self.receipt_path, self.receipt)
            self.record("qa.quick_answer", "FAIL", {"session_id": session, "transport_error": err_text})
            return
        self.finish_attempt(row, "STREAM_RETURNED")
        rows = []
        try:
            history = api.request("GET", "/api/v1/messages/" + session + "/load", actor=self.subject)
            rows = history.get("data") or []
        except Exception as exc:
            case["history_error"] = redact_text(str(exc), self.secrets)
        assistants = [r for r in rows if r.get("role") == "assistant"]
        assistant = assistants[-1] if assistants else None
        safe_asm = safe_assistant(assistant)
        stream_safe = safe_stream(stream)
        answer = (safe_asm or {}).get("content") or stream.get("answer_text") or ""
        blob = json.dumps([stream_safe, safe_asm], ensure_ascii=False)
        d_canary = self.corpus["spaces"]["D"]["facts"]["incident_code"]
        refs = ((safe_asm or {}).get("knowledge_references") or []) + (stream_safe.get("references") or [])
        refs_blob = json.dumps(refs, ensure_ascii=False)
        handles = md.get("resource_handles") or []
        handle = handles[0] if handles else ""
        stream_ok = stream.get("status") == 200 and not stream.get("error_events")
        assistant_ok = bool(assistant) and bool(assistant.get("is_completed"))
        md_values = all(tok in answer for tok in (marker, "41", "13"))
        attachment_values = attach_ready and ("green" in answer.lower()) and ("field-check" in answer.lower())
        cited_md = md_kid in refs_blob
        handle_in_refs = bool(handle) and handle in refs_blob
        no_canary = d_canary not in blob and "KH-D-" not in blob
        checks = {
            "stream_ok": self.check("qa_quick_stream_ok", stream_ok, {"http_status": stream.get("status"),
                                                                      "error_events": trim(stream.get("error_events"), 1500)}),
            "assistant_completed": self.check("qa_quick_assistant_completed", assistant_ok,
                                              {"assistant_message_id": (assistant or {}).get("id"),
                                               "is_completed": (assistant or {}).get("is_completed")}),
            "markdown_values": self.check("qa_quick_markdown_values", md_values, {}),
            "attachment_values": self.check("qa_quick_attachment_values", attachment_values,
                                            {"attachment_ready": attach_ready}),
            "cited_md": self.check("qa_quick_cited_markdown", cited_md, {}),
            "handle_in_refs": self.check("qa_quick_handle_in_references", handle_in_refs, {}),
            "d_canary_absent": self.check("qa_quick_no_d_canary", no_canary, {}),
        }
        primary = all(checks[k] for k in ("stream_ok", "assistant_completed", "markdown_values",
                                          "attachment_values", "cited_md", "d_canary_absent"))
        outcome = "PASS" if primary else "FAIL"
        case.update({
            "finished": True, "outcome": outcome,
            "assistant_message_id": (assistant or {}).get("id") or stream.get("message_id"),
            "answer": trim(answer, 5000), "stream": stream_safe, "assistant": safe_asm,
            "checks": checks,
        })
        message_id = case["assistant_message_id"]
        if message_id and assistant_ok:
            try:
                case["message_access"] = self.probe_message_access(
                    api, client, session, message_id, md_kid, md, handle, xlsx_kid)
            except Exception as exc:
                case["message_access_error"] = redact_text(str(exc), self.secrets)
                self.record("message_doc.probes", "FAIL", {"error": case["message_access_error"]})
        else:
            self.record("message_doc.probes", "NOT_RUN",
                        {"detail": "no completed assistant message id available"})
        write_json(self.receipt_path, self.receipt)
        row["outcome"] = outcome
        write_json(self.receipt_path, self.receipt)
        self.record("qa.quick_answer", outcome, {
            "session_id": session, "assistant_message_id": message_id,
            "answer": trim(answer, 3000), "attachment_status": att_info.get("final_status"),
            "error_events": trim(stream.get("error_events"), 1500)})

    def qa_wiki(self, api, client, state):
        d = self.receipt["derived"]
        wiki_kb = d["wiki_kb_id"]
        md_kid = d["markdown"]["knowledge_id"]
        qa = self.receipt.setdefault("qa", {})
        case = qa.setdefault("wiki_researcher", {})
        if case.get("finished"):
            self.record("qa.wiki_researcher", "REUSED", {"session_id": case.get("session_id"),
                                                         "outcome": case.get("outcome")})
            return
        session = self.ensure_session(api, "qa_wiki", "Derived wiki researcher acceptance")
        case["session_id"] = session
        a_chat = self.models["workspaces"]["A"]["model_ids_by_role"]["chat"]
        b_space = state["spaces"]["B"]
        query = ("Use wiki_search to find the derived source marker and the approval quota and review cadence in the "
                 "selected wiki, then use wiki_read_page on the relevant page and report the exact marker, approval "
                 "quota in units and review cadence in days with the source title.")
        body = {
            "query": query,
            "knowledge_base_ids": [wiki_kb],
            "knowledge_ids": [md_kid],
            "agent_id": "builtin-wiki-researcher",
            "summary_model_id": a_chat,
            "disable_title": True,
            "reasoning_effort": "off",
            "knowledge_scope": {"mode": "selected", "tenant_ids": [b_space], "knowledge_base_ids": [wiki_kb]},
        }
        row, err = self.begin_attempt("wiki_researcher")
        if not row:
            camera = {"session_id": session, "detail": err}
            case["finished"] = True
            case["outcome"] = "NOT_RUN"
            write_json(self.receipt_path, self.receipt)
            self.record("qa.wiki_researcher", "NOT_RUN", camera)
            return
        row["session_id"] = session
        row["request"] = trim(body, 2000)
        write_json(self.receipt_path, self.receipt)
        case["request"] = body
        try:
            stream = client.stream_sse("POST", "/api/v1/agent-chat/" + session, body=body,
                                       token=self.subject.token,
                                       headers={"X-Tenant-ID": str(self.subject.tenant_id)}, timeout=240)
        except Exception as exc:
            err_text = redact_text(str(exc), self.secrets)
            self.finish_attempt(row, "FAIL")
            case.update({"finished": True, "outcome": "FAIL", "transport_error": err_text})
            write_json(self.receipt_path, self.receipt)
            self.record("qa.wiki_researcher", "FAIL", {"session_id": session, "transport_error": err_text})
            return
        self.finish_attempt(row, "STREAM_RETURNED")
        rows = []
        try:
            history = api.request("GET", "/api/v1/messages/" + session + "/load", actor=self.subject)
            rows = history.get("data") or []
        except Exception as exc:
            case["history_error"] = redact_text(str(exc), self.secrets)
        assistants = [r for r in rows if r.get("role") == "assistant"]
        assistant = assistants[-1] if assistants else None
        safe_asm = safe_assistant(assistant)
        stream_safe = safe_stream(stream)
        tool_calls = flatten_tool_calls(safe_asm)
        answer = (safe_asm or {}).get("content") or stream.get("answer_text") or ""
        blob = json.dumps([stream_safe, safe_asm], ensure_ascii=False)
        d_canary = self.corpus["spaces"]["D"]["facts"]["incident_code"]
        tools = [c.get("name") for c in tool_calls]
        wiki_search_called = "wiki_search" in tools
        page_read_called = any(name in tools for name in ("wiki_read_page", "read_document", "list_documents"))
        values_ok = all(tok in answer for tok in (MARKER, "41", "13"))
        stream_ok = stream.get("status") == 200 and not stream.get("error_events")
        assistant_ok = bool(assistant) and bool(assistant.get("is_completed"))
        no_canary = d_canary not in blob and "KH-D-" not in blob
        checks = {
            "stream_ok": self.check("qa_wiki_stream_ok", stream_ok, {"http_status": stream.get("status"),
                                                                     "error_events": trim(stream.get("error_events"), 1500)}),
            "assistant_completed": self.check("qa_wiki_assistant_completed", assistant_ok,
                                              {"assistant_message_id": (assistant or {}).get("id"),
                                               "is_completed": (assistant or {}).get("is_completed")}),
            "tools_called": self.check("qa_wiki_tools_called", wiki_search_called and page_read_called,
                                       {"tool_names": tools}),
            "values_observed": self.check("qa_wiki_values_observed", values_ok, {}),
            "d_canary_absent": self.check("qa_wiki_no_d_canary", no_canary, {}),
        }
        primary = all(checks.values())
        outcome = "PASS" if primary else "FAIL"
        case.update({
            "finished": True, "outcome": outcome, "assistant_message_id": (assistant or {}).get("id"),
            "answer": trim(answer, 5000), "tool_calls": tool_calls, "stream": stream_safe,
            "assistant": safe_asm, "checks": checks,
        })
        write_json(self.receipt_path, self.receipt)
        row["outcome"] = outcome
        write_json(self.receipt_path, self.receipt)
        self.record("qa.wiki_researcher", outcome, {
            "session_id": session, "assistant_message_id": (assistant or {}).get("id"),
            "answer": trim(answer, 3000), "tool_names": tools,
            "error_events": trim(stream.get("error_events"), 1500)})

    def stage_wiki(self, api, state, client):
        d = self.receipt["derived"]
        wiki_kb = d["wiki_kb_id"]
        data_kb = d["data_kb_id"]
        md_kid = d["markdown"]["knowledge_id"]
        w = self.receipt.setdefault("wiki", {})
        admin_t, admin_tenant = self.admin.token, self.admin.tenant_id
        subj_t, subj_tenant = self.subject.token, self.subject.tenant_id
        base = "/api/v1/knowledgebase/" + wiki_kb + "/wiki"

        def slim_page(page):
            if not isinstance(page, dict):
                return None
            return {k: trim(page.get(k), 1200) for k in (
                "id", "knowledge_base_id", "slug", "title", "page_type", "status", "summary",
                "source_refs", "source_knowledge_ids", "aliases", "updated_at") if k in page}

        stats = self.call_json(client, "GET", base + "/stats", token=admin_t, tenant_id=admin_tenant)
        sbody = stats.get("body") if isinstance(stats.get("body"), dict) else {}
        w["admin_stats"] = {"http_status": stats.get("http_status"),
                            "stats": {k: sbody.get(k) for k in (
                                "processing_status", "total_pages", "pages_by_type", "total_links",
                                "orphan_count", "pending_tasks", "pending_issues", "is_active") if k in sbody}}
        self.record("wiki.admin_b_stats",
                    "PASS" if stats.get("http_status") == 200 and sbody.get("total_pages", 0) >= 1 else "FAIL",
                    w["admin_stats"])
        idx = self.call_json(client, "GET", base + "/index?limit=50", token=admin_t, tenant_id=admin_tenant)
        ibody = idx.get("body") if isinstance(idx.get("body"), dict) else {}
        groups = []
        for group in ibody.get("groups") or []:
            if not isinstance(group, dict):
                continue
            groups.append({"type": group.get("type"), "total": group.get("total"),
                           "items": [{k: trim(row.get(k), 500) for k in ("slug", "title", "summary") if k in row}
                                     for row in (group.get("items") or []) if isinstance(row, dict)]})
        w["admin_index"] = {"http_status": idx.get("http_status"), "intro": trim(ibody.get("intro"), 1500),
                            "groups": groups}
        self.record("wiki.admin_b_index",
                    "PASS" if idx.get("http_status") == 200 and bool(groups) else "FAIL",
                    {"http_status": idx.get("http_status"), "group_types": [g["type"] for g in groups]})
        pages = self.call_json(client, "GET", base + "/pages?page=1&page_size=20", token=admin_t, tenant_id=admin_tenant)
        pbody = pages.get("body")
        raw_pages = pbody.get("pages") if isinstance(pbody, dict) else pbody if isinstance(pbody, list) else []
        w["admin_pages"] = {"http_status": pages.get("http_status"),
                            "total": pbody.get("total") if isinstance(pbody, dict) else len(raw_pages),
                            "pages": [p for p in (slim_page(x) for x in raw_pages) if p]}
        self.record("wiki.admin_b_pages",
                    "PASS" if pages.get("http_status") == 200 and len(raw_pages) >= 1 else "FAIL",
                    {"http_status": pages.get("http_status"), "count": len(raw_pages),
                     "slugs": [p.get("slug") for p in w["admin_pages"]["pages"]]})
        summary_slug = "summary/" + md_kid
        pg = self.call_json(client, "GET", base + "/pages/" + urllib.parse.quote(summary_slug, safe="/"),
                            token=admin_t, tenant_id=admin_tenant)
        pgbody = pg.get("body") if isinstance(pg.get("body"), dict) else {}
        w["admin_summary_page"] = {"http_status": pg.get("http_status"), "page": slim_page(pgbody)}
        self.record("wiki.admin_b_summary_page",
                    "PASS" if pg.get("http_status") == 200 and pgbody.get("slug") == summary_slug else "FAIL",
                    {"http_status": pg.get("http_status"),
                     "page": w["admin_summary_page"]["page"]})
        srch = self.call_json(client, "GET", base + "/search?q=" + urllib.parse.quote(MARKER) + "&limit=10",
                              token=admin_t, tenant_id=admin_tenant)
        sbody2 = srch.get("body")
        shit = sbody2.get("pages") if isinstance(sbody2, dict) else sbody2 if isinstance(sbody2, list) else []
        w["admin_search"] = {"http_status": srch.get("http_status"),
                             "pages": [p for p in (slim_page(x) for x in shit) if p]}
        self.record("wiki.admin_b_search",
                    "PASS" if srch.get("http_status") == 200 and len(shit) >= 1 else "FAIL",
                    {"http_status": srch.get("http_status"), "count": len(shit),
                     "slugs": [p.get("slug") for p in w["admin_search"]["pages"]]})
        across = self.call_json(client, "POST", "/api/v1/wiki-search",
                                body={"query": MARKER, "knowledge_base_id": wiki_kb, "limit": 10},
                                token=admin_t, tenant_id=admin_tenant)
        abody = across.get("body") if isinstance(across.get("body"), dict) else {}
        ahits = abody.get("data") if isinstance(abody.get("data"), list) else []
        w["admin_wiki_search"] = {"http_status": across.get("http_status"),
                                  "hits": [{k: trim(row.get(k), 800) for k in (
                                      "id", "knowledge_base_id", "slug", "title", "page_type",
                                      "summary", "match_snippet") if k in row}
                                    for row in ahits if isinstance(row, dict)]}
        self.record("wiki.admin_b_wiki_search",
                    "PASS" if across.get("http_status") == 200 and len(ahits) >= 1 else "FAIL",
                    {"http_status": across.get("http_status"), "count": len(ahits),
                     "slugs": [row.get("slug") for row in w["admin_wiki_search"]["hits"]]})
        disabled = self.json_probe(client, "GET", "/api/v1/knowledgebase/" + data_kb + "/wiki/pages",
                                   token=admin_t, tenant_id=admin_tenant)
        w["data_kb_wiki_disabled"] = disabled
        self.expect_status("wiki.data_kb_disabled_admin", disabled, (400,))
        p = self.json_probe(client, "GET", base + "/pages", token=subj_t, tenant_id=subj_tenant)
        w["subject_a_direct_pages"] = p
        self.expect_status("wiki.subject_a_direct_pages_denied", p, (403, 404))
        p = self.json_probe(client, "GET", base + "/stats", token=subj_t, tenant_id=subj_tenant)
        w["subject_a_direct_stats"] = p
        self.expect_status("wiki.subject_a_direct_stats_denied", p, (403, 404))
        p = self.json_probe(client, "POST", "/api/v1/wiki-search",
                            body={"query": MARKER, "knowledge_base_id": wiki_kb, "limit": 10},
                            token=subj_t, tenant_id=subj_tenant)
        w["subject_a_wiki_search"] = p
        self.expect_status("wiki.subject_a_wiki_search_denied", p, (403, 404))
        p = self.json_probe(client, "GET", "/api/v1/knowledgebase/" + data_kb + "/wiki/pages",
                            token=subj_t, tenant_id=subj_tenant)
        w["subject_a_data_kb_pages"] = p
        self.expect_status("wiki.subject_a_data_kb_pages_denied", p, (403, 404))
        alias = self.json_probe(client, "GET", "/api/v1/agents/builtin-wiki-qa",
                                token=subj_t, tenant_id=subj_tenant)
        w["builtin_wiki_qa_alias"] = alias
        self.record("wiki.builtin_wiki_qa_alias", "UNSUPPORTED",
                    {"http_status": alias.get("http_status"),
                     "detail": "builtin-wiki-qa alias not present; actual Wiki routes and builtin-wiki-researcher used"})
        write_json(self.receipt_path, self.receipt)

    def finalize(self):
        ops = self.receipt.get("operations") or []
        checks = self.receipt.get("checks") or []
        failed_ops = [o for o in ops if o.get("status") == "FAIL"]
        failed_checks = [c for c in checks if not c.get("ok")]
        self.receipt["test_counts"] = {
            "operations_total": len(ops),
            "operations_pass": sum(1 for o in ops if o.get("status") == "PASS"),
            "operations_fail": len(failed_ops),
            "operations_not_run": sum(1 for o in ops if o.get("status") == "NOT_RUN"),
            "checks_total": len(checks),
            "checks_pass": sum(1 for c in checks if c.get("ok")),
            "checks_fail": len(failed_checks),
            "model_attempts": len(self.receipt.get("model_attempts") or []),
        }
        stages = self.receipt.setdefault("stages_completed", [])
        derived = self.receipt.get("derived") or {}
        for inferred, key in (("xlsx", "xlsx"), ("md", "markdown")):
            if (derived.get(key) or {}).get("indexed") and inferred not in stages:
                stages.insert(0, inferred)
        complete = all(name in stages for name in ("xlsx", "md", "files", "qa", "wiki"))
        if complete:
            self.receipt["status"] = "PASS" if not failed_ops and not failed_checks else "FAIL"
        else:
            self.receipt["status"] = "IN_PROGRESS"
        self.receipt["finished_at_utc"] = now()
        write_json(self.receipt_path, self.receipt)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--manifest", type=Path, required=True)
    parser.add_argument("--corpus", type=Path, required=True)
    parser.add_argument("--models", type=Path, required=True)
    parser.add_argument("--output-dir", type=Path, required=True)
    parser.add_argument("--stage", choices=["preflight", "xlsx", "md", "files", "qa", "wiki", "all"], default="preflight")
    parser.add_argument("--index-timeout", type=int, default=240)
    parser.add_argument("--offline-self-test", action="store_true")
    args = parser.parse_args()
    if args.offline_self_test:
        xlsx = build_xlsx(XLSX_ROWS)
        verify_xlsx(xlsx)
        png = build_png()
        verify_png(png)
        md = build_markdown("selftest", png)
        assert MARKER.encode() in md and b"data:image/png;base64," in md
        print(json.dumps({"xlsx_sha256": hashlib.sha256(xlsx).hexdigest(), "xlsx_size": len(xlsx),
                          "png_sha256": hashlib.sha256(png).hexdigest(), "png_size": len(png),
                          "md_sha256": hashlib.sha256(md).hexdigest()}))
        return
    run = Run(args)
    run.receipt["manifest"] = {k: run.manifest.get(k) for k in (
        "schema_version", "project", "run_id", "source_sha", "images", "started",
        "existing_services_modified", "knowhub_web_knowledge_scope_enabled") if k in run.manifest}
    run.receipt["fixture_provenance"] = run.corpus.get("provenance")
    run.receipt["models_safe"] = safe_models(run.models)
    run.receipt["corpus_source_sha"] = run.corpus.get("source_sha")
    assert run.corpus["status"] == run.models["status"] == "PASS"
    assert run.corpus["source_sha"] == run.models["source_sha"] == run.manifest["source_sha"]
    write_json(run.receipt_path, run.receipt)
    state = load_private(run.manifest)
    assert state.get("fixture_ready") is True and state.get("source_sha") == run.manifest["source_sha"]
    with open_verified_fixture_api(run.manifest) as api:
        client = run.client(api)
        run.setup(api, state, client)
        if args.stage in ("preflight", "xlsx", "all"):
            catalog = api.catalog(run.subject)
            tenant_ids = sorted(int(w["tenant_id"]) for w in catalog)
            expected = sorted(state["spaces"][k] for k in ("A", "B", "C"))
            leaked_d = any(int(w["tenant_id"]) == state["spaces"]["D"] for w in catalog) or \
                (state.get("prefix", "scope-bc3361b2") + "-D" in json.dumps(catalog))
            run.check("subject_catalog_abc_only", tenant_ids == expected and not leaked_d,
                      {"tenant_ids": tenant_ids, "leaked_d": leaked_d})
            if args.stage == "preflight":
                run.record("preflight", "PASS", {"origin": api.origin})
                return
        if args.stage in ("xlsx", "all"):
            run.stage_xlsx(api, state, client)
        if args.stage in ("md", "all"):
            run.stage_md(api, state, client)
        if args.stage in ("files", "all"):
            run.stage_files(api, state, client)
            run.mark_stage("files")
        if args.stage in ("qa", "all"):
            run.qa_quick(api, client, state)
            run.qa_wiki(api, client, state)
            run.mark_stage("qa")
        if args.stage in ("wiki", "all"):
            run.stage_wiki(api, state, client)
            run.mark_stage("wiki")
        run.receipt["model_attempts"] = run.receipt.get("model_attempts") or []
        run.receipt["unsupported"] = [{
            "path": "builtin-wiki-qa", "status": "UNSUPPORTED",
            "detail": "No builtin-wiki-qa agent exists; Wiki acceptance uses builtin-wiki-researcher and Wiki HTTP routes."}]
        run.receipt["not_run"] = [
            {"step": "qa.data_analyst", "status": "NOT_RUN",
             "detail": "Owned by Root per split execution; worker must not duplicate the first Data Analyst request."}]
        run.receipt["limitations"] = list(dict.fromkeys(list(run.receipt.get("limitations") or []) + [
            "Model runtime model identity is unknown; only configured model IDs and safe metadata are recorded.",
            "Real asynchronous indexing and Wiki generation consumed configured embedding/synthesis models; not counted as QA attempts.",
            "Scoped subject tests use fresh real HTTP login and exactly the ordinary ABC memberships; no grants or settings changed.",
            "Raw resources are never public; bytes were fetched only through authorized admin B or exact message/resource handles.",
        ]))
        run.finalize()


if __name__ == "__main__":
    main()
