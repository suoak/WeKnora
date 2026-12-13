#!/usr/bin/env python3
"""Reviewed PostgreSQL sidecar plan/apply/revert; never updates knowledges.

Uses the production submitter SQL from the repository instead of inventing a
second person resolver. Credentials stay in psql's environment or its container.
"""
import argparse
import datetime as dt
import hashlib
import json
import os
from pathlib import Path
import re
import subprocess
import uuid

POLICY = "kb_historical_owner_v1"
SUPPLEMENT_ACTION = "knowledge.historical_attribution_supplemented"
REVERT_ACTION = "knowledge.historical_attribution_reverted"


def literal(value):
    if isinstance(value, int):
        return str(value)
    return "'" + str(value).replace("'", "''") + "'"


def digest(value):
    return hashlib.sha256(json.dumps(value, sort_keys=True, separators=(",", ":")).encode()).hexdigest()


def native_submitter_sql():
    source = (Path(__file__).resolve().parents[2] /
              "internal/application/repository/knowledge_submitter.go").read_text(encoding="utf-8")
    match = re.search(r"Raw\(`(.*?)`,\s*tenant,\s*kb,\s*ids\)", source, re.S)
    if not match:
        raise ValueError("native submitter query changed; review the operator")
    return match.group(1)


def candidate_sql(before, sidecar_exists, ids=None):
    cutoff = dt.datetime.fromisoformat(before.replace("Z", "+00:00"))
    if cutoff.tzinfo is None:
        raise ValueError("before must include a timezone")
    predicate = ("WHERE deleted_at IS NULL AND created_at<" + literal(before) + "::timestamptz "
                 "AND (ingestion_record IS NULL OR ingestion_record->>'legacy_origin' IN ('true','1')) "
                 "AND (ingestion_record IS NULL OR ingestion_record->>'tenant_id'=CAST(tenant_id AS TEXT))")
    if ids is not None:
        if not ids:
            raise ValueError("empty apply batch")
        predicate += " AND id IN (" + ",".join(literal(i) for i in ids) + ")"
    native = native_submitter_sql()
    needle = "WHERE tenant_id=? AND knowledge_base_id=? AND id IN ? AND deleted_at IS NULL"
    if native.count(needle) != 1:
        raise ValueError("native allowed-page predicate changed")
    native = native.replace(needle, predicate)
    if "?" in native:
        raise ValueError("unexpected native SQL parameter")
    existing = ("AND NOT EXISTS(SELECT 1 FROM knowledge_historical_attributions h "
                "WHERE h.tenant_id=k.tenant_id AND h.knowledge_id=k.id)") if sidecar_exists else ""
    return """WITH submitters AS (""" + native + """), documents AS (
 SELECT k.id,k.tenant_id,k.knowledge_base_id,k.created_at,
 coalesce(nullif(k.ingestion_record->>'knowledge_base_id',''),k.knowledge_base_id) origin_kb,
 md5(to_jsonb(k)::text) document_hash
 FROM knowledges k JOIN submitters s ON s.id=k.id
 WHERE (coalesce(s.user_id,'')='' OR s.user_id ~ '^system-[0-9]+$') """ + existing + """
), creator_audits AS (
 SELECT a.tenant_id,a.scope_id,count(DISTINCT a.actor_user_id) candidates,
 min(a.actor_user_id) user_id,json_agg(a.id ORDER BY a.id) audit_ids
 FROM audit_logs a WHERE a.action='kb.created' AND a.scope_type='knowledge_base'
 AND a.target_type='knowledge_base' AND a.target_id=a.scope_id
 AND a.outcome IN ('accepted','success') AND a.actor_user_id<>''
 AND EXISTS(SELECT 1 FROM documents d WHERE d.tenant_id=a.tenant_id AND d.origin_kb=a.scope_id)
 AND ((coalesce(a.details->>'api_key_id','')='' AND coalesce(a.details->>'api_key_name','')='') OR EXISTS (
 SELECT 1 FROM tenant_api_keys key WHERE CAST(key.id AS TEXT)=a.details->>'api_key_id'
 AND key.scope_type='user_mcp' AND key.owner_user_id=a.actor_user_id
 AND (key.tenant_id=a.tenant_id OR EXISTS(SELECT 1 FROM api_key_tenant_scopes ts
 WHERE ts.api_key_id=key.id AND ts.tenant_id=a.tenant_id))))
 GROUP BY a.tenant_id,a.scope_id
), people AS (
 SELECT d.*,a.audit_ids,
 CASE WHEN audited.id IS NOT NULL THEN audited.id ELSE registered.id END user_id,
 CASE WHEN audited.id IS NOT NULL THEN 'kb_creation_audit' ELSE 'kb_creator_record' END basis
 FROM documents d LEFT JOIN knowledge_bases kb ON kb.id=d.origin_kb AND kb.tenant_id=d.tenant_id
 LEFT JOIN creator_audits a ON a.tenant_id=d.tenant_id AND a.scope_id=d.origin_kb
 LEFT JOIN users audited ON a.candidates=1 AND audited.id=a.user_id AND audited.deleted_at IS NULL
 AND trim(audited.username)<>'' AND audited.id !~ '^system-[0-9]+$'
 AND (audited.tenant_id=d.tenant_id OR EXISTS(SELECT 1 FROM tenant_members tm WHERE tm.user_id=audited.id
 AND tm.tenant_id=d.tenant_id AND tm.status='active' AND tm.deleted_at IS NULL))
 LEFT JOIN users registered ON registered.id=kb.creator_id AND registered.deleted_at IS NULL
 AND trim(registered.username)<>'' AND registered.id !~ '^system-[0-9]+$'
 AND (registered.tenant_id=d.tenant_id OR EXISTS(SELECT 1 FROM tenant_members tm WHERE tm.user_id=registered.id
 AND tm.tenant_id=d.tenant_id AND tm.status='active' AND tm.deleted_at IS NULL))
), candidates AS (
 SELECT id,tenant_id,knowledge_base_id,origin_kb,document_hash,user_id,basis,
 CASE WHEN basis='kb_creation_audit' THEN audit_ids ELSE '[]'::json END source_audit_ids
 FROM people WHERE user_id IS NOT NULL
) SELECT * FROM candidates"""


class Psql:
    def __init__(self, container=None):
        if container:
            if not re.fullmatch(r"[a-zA-Z0-9_.-]+", container):
                raise ValueError("invalid container name")
            self.command = ["docker", "exec", "-i", container, "sh", "-c",
                            'exec psql -XqAt -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d "$POSTGRES_DB"']
        else:
            self.command = ["psql", "-XqAt", "-v", "ON_ERROR_STOP=1"]

    def query(self, query):
        result = subprocess.run(self.command, input=query.encode(), stdout=subprocess.PIPE,
                                stderr=subprocess.PIPE, timeout=90, check=False)
        if result.returncode:
            # Never echo SQL, connection strings, or row data into shared terminals.
            raise RuntimeError("psql_failed:" + hashlib.sha256(result.stderr).hexdigest())
        return json.loads(result.stdout)

    def readonly(self, query):
        return self.query("BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY; "
                          "SET LOCAL statement_timeout='60s'; " + query + "; ROLLBACK;")

    def identity(self):
        return self.readonly("SELECT json_build_object('database',current_database(),"
                             "'cluster',system_identifier::text) FROM pg_control_system()")

    def sidecar_exists(self):
        return self.readonly("SELECT to_json(to_regclass('knowledge_historical_attributions') IS NOT NULL)")


def write_private(path, value):
    path = Path(path)
    path.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
    pending = path.with_name(path.name+'.pending')
    with os.fdopen(os.open(pending, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600), "w", encoding="utf-8") as f:
        json.dump(value, f, indent=2)
        f.flush()
        os.fsync(f.fileno())
    os.replace(pending, path)


def plan(runner, before):
    # The native reader is designed for a bounded page. Preserve that bound when
    # planning a whole historical library; bad legacy JSON selectivity estimates
    # must not turn a production read-only report into a quadratic join.
    candidate_sql(before, False)  # validate cutoff before querying the database
    ids = runner.readonly("SELECT coalesce(json_agg(id ORDER BY id),'[]') FROM knowledges "
                          "WHERE deleted_at IS NULL AND created_at<"+literal(before)+"::timestamptz "
                          "AND (ingestion_record IS NULL OR ingestion_record->>'legacy_origin' IN ('true','1'))")
    sidecar_exists = runner.sidecar_exists()
    rows = []
    for offset in range(0,len(ids),200):
        query = candidate_sql(before,sidecar_exists,ids[offset:offset+200])
        rows.extend(runner.readonly("SELECT coalesce(json_agg(p ORDER BY tenant_id,id),'[]') FROM ("+query+") p"))
    rows.sort(key=lambda r:(r['tenant_id'],r['id']))
    result = {"policy": POLICY, "batch_id": str(uuid.uuid4()), "before": before,
              "target": runner.identity(), "native_submitter_sql_sha256": digest(native_submitter_sql()),
              "rows": rows, "role": "historical_owner", "inferred": True}
    result["sha256"] = digest(result)
    return result


def validate_plan(runner, value, expected_sha256):
    unsigned = dict(value)
    unsigned.pop("sha256", None)
    if value["sha256"] != expected_sha256 or digest(unsigned) != expected_sha256:
        raise ValueError("plan checksum mismatch")
    if value["policy"] != POLICY or value["role"] != "historical_owner" or value["inferred"] is not True:
        raise ValueError("unsupported attribution policy")
    uuid.UUID(value["batch_id"])
    if runner.identity() != value["target"]:
        raise ValueError("wrong target cluster/database")
    if digest(native_submitter_sql()) != value["native_submitter_sql_sha256"]:
        raise ValueError("native submitter implementation changed")
    if not runner.sidecar_exists():
        raise ValueError("3066 sidecar migration is required")


def apply_batch_sql(value, rows):
    current = candidate_sql(value["before"], True, [r["id"] for r in rows])
    reviewed = ",".join("(" + ",".join(literal(r[k]) for k in
                        ("id", "tenant_id", "knowledge_base_id", "origin_kb", "document_hash", "user_id", "basis"))
                        + "," + literal(json.dumps(r['source_audit_ids'])) + ")" for r in rows)
    return ("BEGIN; SET LOCAL lock_timeout='1s'; SET LOCAL statement_timeout='30s'; "
            "WITH current_candidates AS (" + current + "), reviewed(id,tenant_id,kb,origin_kb,document_hash,user_id,basis,audit_ids) AS (VALUES "
            + reviewed + "), inserted AS (INSERT INTO knowledge_historical_attributions "
            "(tenant_id,knowledge_id,user_id,role,basis,origin_knowledge_base_id,inferred,batch_id,recorded_at,source_audit_ids) "
            "SELECT c.tenant_id,c.id,c.user_id,'historical_owner',c.basis,c.origin_kb,true," + literal(value["batch_id"]) + ",clock_timestamp(),c.source_audit_ids "
            "FROM current_candidates c JOIN reviewed r ON r.id=c.id AND r.tenant_id=c.tenant_id "
            "AND r.kb=c.knowledge_base_id AND r.origin_kb=c.origin_kb AND r.document_hash=c.document_hash "
            "AND r.user_id=c.user_id AND r.basis=c.basis "
            "AND r.audit_ids::jsonb=c.source_audit_ids::jsonb "
            "ON CONFLICT (tenant_id,knowledge_id) DO NOTHING RETURNING *), audited AS ("
            "INSERT INTO audit_logs(tenant_id,actor_user_id,actor_role,action,scope_type,scope_id,target_type,target_id,outcome,details,created_at) "
            "SELECT tenant_id,'','system'," + literal(SUPPLEMENT_ACTION) + ",'knowledge_attribution',origin_knowledge_base_id,'historical_batch',"
            + literal(value["batch_id"]) + ",'success',jsonb_build_object('batch_id'," + literal(value["batch_id"])
            + ",'count',count(*),'role','historical_owner','inferred',true,'policy'," + literal(POLICY)
            + "),clock_timestamp() FROM inserted GROUP BY tenant_id,origin_knowledge_base_id RETURNING id) "
            "SELECT json_build_object('inserted',coalesce((SELECT json_agg(json_build_object('tenant_id',i.tenant_id,'id',i.knowledge_id,"
            "'supplement_hash',md5(to_jsonb(i)::text))) FROM inserted i),'[]'),'audit_events',(SELECT count(*) FROM audited)); COMMIT;")


def revert_sql(value, rows):
    reviewed = ",".join("(" + ",".join(literal(r[k]) for k in ("tenant_id", "id", "supplement_hash")) + ")" for r in rows)
    return ("BEGIN; SET LOCAL lock_timeout='1s'; SET LOCAL statement_timeout='30s'; WITH reviewed(tenant_id,id,hash) AS (VALUES "
            + reviewed + "), removed AS (DELETE FROM knowledge_historical_attributions h USING reviewed r "
            "WHERE h.tenant_id=r.tenant_id AND h.knowledge_id=r.id AND h.batch_id=" + literal(value["batch_id"])
            + " AND md5(to_jsonb(h)::text)=r.hash RETURNING h.*), audited AS ("
            "INSERT INTO audit_logs(tenant_id,actor_user_id,actor_role,action,scope_type,scope_id,target_type,target_id,outcome,details,created_at) "
            "SELECT tenant_id,'','system'," + literal(REVERT_ACTION) + ",'knowledge_attribution',origin_knowledge_base_id,'historical_batch',"
            + literal(value["batch_id"]) + ",'success',jsonb_build_object('batch_id'," + literal(value["batch_id"])
            + ",'count',count(*),'role','historical_owner'),clock_timestamp() FROM removed GROUP BY tenant_id,origin_knowledge_base_id RETURNING id) "
            "SELECT json_build_object('removed',(SELECT count(*) FROM removed),'audit_events',(SELECT count(*) FROM audited)); COMMIT;")


def reconcile_receipt(runner, value, prior):
    """Recover a committed batch even if the process exited before saving its receipt."""
    rows = runner.readonly("SELECT coalesce(json_agg(jsonb_build_object('row',to_jsonb(h),"
                           "'supplement_hash',md5(to_jsonb(h)::text))),'[]') FROM knowledge_historical_attributions h "
                           "WHERE batch_id="+literal(value['batch_id']))
    reviewed = {(r['tenant_id'],r['id']): r for r in value['rows']}
    old_hashes = {(r['tenant_id'],r['id']): r['supplement_hash'] for r in prior['inserted']}
    recovered = []
    for entry in rows:
        row = entry['row']
        key = (row['tenant_id'],row['knowledge_id'])
        planned = reviewed.get(key)
        if not planned or any(row[field] != expected for field,expected in {
            'user_id':planned['user_id'], 'basis':planned['basis'], 'role':'historical_owner', 'inferred':True,
            'origin_knowledge_base_id':planned['origin_kb'], 'source_audit_ids':planned['source_audit_ids']}.items()):
            raise ValueError('batch contains an unreviewed or modified supplement')
        if key in old_hashes and old_hashes[key] != entry['supplement_hash']:
            raise ValueError('previously receipted supplement changed')
        recovered.append({'tenant_id':key[0], 'id':key[1], 'supplement_hash':entry['supplement_hash']})
    if set(old_hashes)-{(r['tenant_id'],r['id']) for r in recovered}:
        raise ValueError('previously receipted supplement missing; do not resume after revert')
    prior['inserted'] = recovered
    return prior


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("mode", choices=("plan", "apply", "revert"))
    parser.add_argument("--docker-container")
    parser.add_argument("--before")
    parser.add_argument("--plan", required=True)
    parser.add_argument("--expected-plan-sha256")
    parser.add_argument("--receipt")
    args = parser.parse_args()
    runner = Psql(args.docker_container)
    if args.mode == "plan":
        if Path(args.plan).exists():
            raise ValueError("refuse to overwrite an existing plan")
        before = args.before or dt.datetime.now(dt.timezone.utc).isoformat()
        value = plan(runner, before)
        write_private(args.plan, value)
        print(json.dumps({"candidates": len(value["rows"]), "sha256": value["sha256"], "plan": args.plan}))
        return
    value = json.loads(Path(args.plan).read_text(encoding="utf-8"))
    validate_plan(runner, value, args.expected_plan_sha256)
    if not args.receipt:
        raise ValueError("--receipt is required")
    if args.mode == "apply":
        receipt = {"batch_id": value["batch_id"], "plan_sha256": value["sha256"], "inserted": [], "audit_events": 0}
        if Path(args.receipt).exists():
            receipt = json.loads(Path(args.receipt).read_text(encoding='utf-8'))
            if receipt['batch_id'] != value['batch_id'] or receipt['plan_sha256'] != value['sha256']:
                raise ValueError('receipt does not belong to the reviewed plan')
        receipt = reconcile_receipt(runner,value,receipt)
        write_private(args.receipt, receipt)
        for offset in range(0, len(value["rows"]), 200):
            result = runner.query(apply_batch_sql(value, value["rows"][offset:offset+200]))
            receipt["inserted"].extend(result["inserted"])
            receipt["audit_events"] += result["audit_events"]
            write_private(args.receipt, receipt)
        receipt["skipped"] = len(value["rows"])-len(receipt["inserted"])
        receipt["phase"] = "completed"
        write_private(args.receipt, receipt)
        print(json.dumps({"inserted": len(receipt["inserted"]), "skipped": receipt["skipped"], "audit_events": receipt["audit_events"]}))
    else:
        receipt = json.loads(Path(args.receipt).read_text(encoding="utf-8"))
        if receipt["batch_id"] != value["batch_id"] or receipt["plan_sha256"] != value["sha256"]:
            raise ValueError("receipt does not belong to the reviewed plan")
        removed = 0
        for offset in range(0, len(receipt["inserted"]), 200):
            removed += runner.query(revert_sql(value, receipt["inserted"][offset:offset+200]))["removed"]
        write_private(str(args.receipt)+".reverted.json", {"batch_id": value["batch_id"], "removed": removed})
        print(json.dumps({"removed": removed, "original_documents_modified": False}))


if __name__ == "__main__":
    main()
