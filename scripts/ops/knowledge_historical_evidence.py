#!/usr/bin/env python3
"""Recover scoped historical creators without granting current membership.

Reuses the submitter operator's connection, checksum and native resolver helpers.
Only reviewed missing supplements and their separate evidence rows are inserted.
"""
import argparse
import json
from pathlib import Path
import uuid

import knowledge_historical_attribution as shared

POLICY = "kb_creation_historical_evidence_v1"


def candidates_sql(ids):
    if not ids or len(ids) > 200:
        raise ValueError("a bounded, explicit document list is required")
    quoted = ",".join(shared.literal(i) for i in ids)
    native = shared.native_submitter_sql().replace(
        "WHERE tenant_id=? AND knowledge_base_id=? AND id IN ? AND deleted_at IS NULL",
        "WHERE id IN ("+quoted+") AND deleted_at IS NULL")
    if "?" in native:
        raise ValueError("native resolver changed")
    return """WITH submitters AS ("""+native+"""), origins AS (
 SELECT k.*,coalesce(nullif(k.ingestion_record->>'knowledge_base_id',''),k.knowledge_base_id) origin_kb
 FROM knowledges k JOIN submitters s ON s.id=k.id
 WHERE (coalesce(s.user_id,'')='' OR s.user_id ~ '^system-[0-9]+$')
 AND (k.ingestion_record IS NULL OR (k.ingestion_record->>'legacy_origin' IN ('true','1')
 AND k.ingestion_record->>'tenant_id'=k.tenant_id::text))
 AND NOT EXISTS(SELECT 1 FROM knowledge_historical_attributions h WHERE h.tenant_id=k.tenant_id AND h.knowledge_id=k.id)
), creators AS (
 SELECT a.tenant_id,a.scope_id,min(a.id) audit_id,json_agg(a.id ORDER BY a.id) audit_ids,
 min(a.actor_user_id) user_id,count(DISTINCT a.actor_user_id) actors
 FROM audit_logs a WHERE a.action='kb.created' AND a.scope_type='knowledge_base'
 AND a.target_type='knowledge_base' AND a.target_id=a.scope_id AND a.actor_user_id<>''
 AND a.outcome IN ('accepted','success')
 AND coalesce(a.details->>'api_key_id','')='' AND coalesce(a.details->>'api_key_name','')=''
 AND EXISTS(SELECT 1 FROM origins o WHERE o.tenant_id=a.tenant_id AND o.origin_kb=a.scope_id)
 GROUP BY a.tenant_id,a.scope_id
) SELECT k.id,k.tenant_id,k.knowledge_base_id,k.origin_kb,
 md5(to_jsonb(original)::text) document_hash,md5(to_jsonb(kb)::text) kb_hash,
 encode(sha256(convert_to(to_jsonb(u)::text,'UTF8')),'hex') user_hash,
 u.id user_id,u.username name_snapshot,c.audit_ids source_audit_ids,
 encode(sha256(convert_to(to_jsonb(a)::text,'UTF8')),'hex') audit_record_sha256,
 json_build_object('id',a.id,'tenant_id',a.tenant_id,'actor_user_id',a.actor_user_id,
 'action',a.action,'scope_type',a.scope_type,'scope_id',a.scope_id,'target_type',a.target_type,
 'target_id',a.target_id,'outcome',a.outcome,'created_at',a.created_at,
 'details',json_build_object('api_key_id','','api_key_name','')) audit_snapshot
 FROM origins k JOIN knowledges original ON original.id=k.id
 JOIN creators c ON c.tenant_id=k.tenant_id AND c.scope_id=k.origin_kb AND c.actors=1
 JOIN knowledge_bases kb ON kb.id=k.origin_kb AND kb.tenant_id=k.tenant_id AND kb.creator_id=c.user_id
 JOIN audit_logs a ON a.id=c.audit_id AND a.created_at<=k.created_at
 JOIN users u ON u.id=c.user_id AND u.deleted_at IS NULL AND trim(u.username)<>'' AND u.id !~ '^system-[0-9]+$'
 ORDER BY k.tenant_id,k.id"""


def make_plan(db, ids, test_accounts=()):
    ids = sorted(set(ids))
    rows = db.readonly("SELECT coalesce(json_agg(c),'[]') FROM ("+candidates_sql(ids)+") c")
    selected = set(test_accounts)
    if selected-{r["user_id"] for r in rows}:
        raise ValueError("test-account annotation does not match a recovered identity")
    for row in rows:
        row["identity_kind"] = "test_account" if row["user_id"] in selected else "user"
    value = {"policy": POLICY, "batch_id": str(uuid.uuid4()), "target": db.identity(), "ids": ids, "rows": rows,
             "native_submitter_sql_sha256": shared.digest(shared.native_submitter_sql())}
    value["sha256"] = shared.digest(value)
    return value


def validate(db, plan, expected):
    unsigned = {k:v for k,v in plan.items() if k!="sha256"}
    if plan["sha256"] != expected or shared.digest(unsigned) != expected or plan["policy"] != POLICY:
        raise ValueError("reviewed plan checksum/policy mismatch")
    uuid.UUID(plan["batch_id"])
    if db.identity()!=plan["target"] or shared.digest(shared.native_submitter_sql())!=plan["native_submitter_sql_sha256"]:
        raise ValueError("target or native resolver changed")
    if not db.readonly("SELECT to_json(to_regclass('knowledge_historical_person_evidence') IS NOT NULL)"):
        raise ValueError("migration 3067 is required")
    for row in plan["rows"]:
        if row["identity_kind"] not in ("user","test_account"):
            raise ValueError("unreviewed identity classification")


def audit_cte(source, action, batch):
    return ("INSERT INTO audit_logs(tenant_id,actor_user_id,actor_role,action,scope_type,scope_id,target_type,target_id,outcome,details,created_at) "
            "SELECT tenant_id,'','system',"+shared.literal(action)+",'knowledge_attribution',origin_knowledge_base_id,"
            "'historical_batch',"+shared.literal(batch)+",'success',jsonb_build_object('batch_id',"+shared.literal(batch)+
            ",'count',count(*),'policy',"+shared.literal(POLICY)+",'role','historical_owner','inferred',true),clock_timestamp() "
            "FROM "+source+" GROUP BY tenant_id,origin_knowledge_base_id RETURNING id")


def apply_sql(plan):
    if not plan["rows"]:
        raise ValueError("no reviewed recoverable records")
    fields=("id","tenant_id","knowledge_base_id","origin_kb","document_hash","kb_hash","user_hash","user_id",
            "audit_record_sha256","name_snapshot","identity_kind")
    values=",".join("("+",".join(shared.literal(r[k]) for k in fields)+")" for r in plan["rows"])
    current=candidates_sql([r["id"] for r in plan["rows"]])
    return ("BEGIN; SET LOCAL lock_timeout='1s'; SET LOCAL statement_timeout='30s'; "
            "WITH current AS ("+current+"), reviewed("+",".join(fields)+") AS (VALUES "+values+"), qualified AS ("
            "SELECT c.*,r.identity_kind FROM current c JOIN reviewed r ON "
            +" AND ".join("c."+k+"=r."+k for k in fields if k!="identity_kind")+
            "), inserted AS (INSERT INTO knowledge_historical_attributions "
            "(tenant_id,knowledge_id,user_id,role,basis,origin_knowledge_base_id,inferred,batch_id,recorded_at,source_audit_ids) "
            "SELECT tenant_id,id,user_id,'historical_owner','kb_creation_audit',origin_kb,true,"+shared.literal(plan["batch_id"])+
            ",clock_timestamp(),source_audit_ids FROM qualified ON CONFLICT DO NOTHING RETURNING *), captured AS ("
            "INSERT INTO knowledge_historical_person_evidence "
            "(tenant_id,knowledge_id,user_id,origin_knowledge_base_id,name_snapshot,identity_kind,audit_snapshot,audit_record_sha256,recorded_at) "
            "SELECT i.tenant_id,i.knowledge_id,i.user_id,i.origin_knowledge_base_id,q.name_snapshot,q.identity_kind,"
            "q.audit_snapshot,q.audit_record_sha256,clock_timestamp() FROM inserted i JOIN qualified q ON q.id=i.knowledge_id "
            "AND q.tenant_id=i.tenant_id RETURNING *), audited AS ("+
            audit_cte("inserted",shared.SUPPLEMENT_ACTION,plan["batch_id"])+") "
            "SELECT json_build_object('inserted',coalesce((SELECT json_agg(json_build_object('tenant_id',i.tenant_id,"
            "'id',i.knowledge_id,'supplement_hash',md5(to_jsonb(i)::text),'evidence_hash',md5(to_jsonb(e)::text))) "
            "FROM inserted i JOIN captured e USING(tenant_id,knowledge_id)),'[]'),'audit_events',(SELECT count(*) FROM audited)); COMMIT;")


def recover_receipt(db, plan, previous):
    entries=db.readonly("SELECT coalesce(json_agg(json_build_object('row',to_jsonb(h),'evidence',to_jsonb(e),"
                        "'supplement_hash',md5(to_jsonb(h)::text),'evidence_hash',md5(to_jsonb(e)::text))),'[]') "
                        "FROM knowledge_historical_attributions h LEFT JOIN knowledge_historical_person_evidence e "
                        "USING(tenant_id,knowledge_id) WHERE h.batch_id="+shared.literal(plan["batch_id"]))
    reviewed={(r["tenant_id"],r["id"]):r for r in plan["rows"]}
    prior={(r["tenant_id"],r["id"]):r for r in previous.get("inserted",[])}
    recovered=[]
    for entry in entries:
        row,e=entry["row"],entry["evidence"];key=(row["tenant_id"],row["knowledge_id"]);p=reviewed.get(key)
        if not p or not e or row["user_id"]!=p["user_id"] or row["basis"]!="kb_creation_audit" or row["role"]!="historical_owner" or row["inferred"] is not True:
            raise ValueError("unreviewed or incomplete batch rows")
        for field,expected in {"user_id":p["user_id"],"origin_knowledge_base_id":p["origin_kb"],
                               "name_snapshot":p["name_snapshot"],"identity_kind":p["identity_kind"],
                               "audit_snapshot":p["audit_snapshot"],"audit_record_sha256":p["audit_record_sha256"]}.items():
            if e[field]!=expected:
                raise ValueError("captured evidence differs from reviewed plan")
        if row["origin_knowledge_base_id"]!=p["origin_kb"] or row["source_audit_ids"]!=p["source_audit_ids"]:
            raise ValueError("supplement scope/evidence changed")
        receipt={"tenant_id":key[0],"id":key[1],**{k:entry[k] for k in ("supplement_hash","evidence_hash")}}
        if key in prior and prior[key]!=receipt:
            raise ValueError("receipted record changed")
        recovered.append(receipt)
    if set(prior)-{(r["tenant_id"],r["id"]) for r in recovered}:
        raise ValueError("receipted record missing; do not resume a reverted batch")
    return {"batch_id":plan["batch_id"],"plan_sha256":plan["sha256"],"inserted":recovered}


def revert_sql(plan, rows):
    values=",".join("("+",".join(shared.literal(r[k]) for k in ("tenant_id","id","supplement_hash","evidence_hash"))+")" for r in rows)
    return ("BEGIN; SET LOCAL lock_timeout='1s'; SET LOCAL statement_timeout='30s'; WITH reviewed(tenant_id,id,base_hash,evidence_hash) AS (VALUES "
            +values+"), removed AS (DELETE FROM knowledge_historical_attributions h USING reviewed r,"
            "knowledge_historical_person_evidence e WHERE h.tenant_id=r.tenant_id AND h.knowledge_id=r.id "
            "AND e.tenant_id=h.tenant_id AND e.knowledge_id=h.knowledge_id AND h.batch_id="+shared.literal(plan["batch_id"])+
            " AND md5(to_jsonb(h)::text)=r.base_hash AND md5(to_jsonb(e)::text)=r.evidence_hash RETURNING h.*), audited AS ("+
            audit_cte("removed",shared.REVERT_ACTION,plan["batch_id"])+") "
            "SELECT json_build_object('removed',(SELECT count(*) FROM removed),'audit_events',(SELECT count(*) FROM audited)); COMMIT;")


def main():
    p=argparse.ArgumentParser(description=__doc__)
    p.add_argument("mode",choices=("plan","apply","revert"));p.add_argument("--docker-container")
    p.add_argument("--plan",required=True);p.add_argument("--expected-plan-sha256");p.add_argument("--receipt")
    p.add_argument("--ids-file");p.add_argument("--test-account-user-id",action="append",default=[])
    args=p.parse_args();db=shared.Psql(args.docker_container)
    if args.mode=="plan":
        if Path(args.plan).exists() or not args.ids_file:
            raise ValueError("new private plan path and explicit IDs file required")
        plan=make_plan(db,json.loads(Path(args.ids_file).read_text(encoding="utf-8")),args.test_account_user_id)
        shared.write_private(args.plan,plan);print(json.dumps({"candidates":len(plan["rows"]),"sha256":plan["sha256"]}));return
    plan=json.loads(Path(args.plan).read_text(encoding="utf-8"));validate(db,plan,args.expected_plan_sha256)
    if not args.receipt:
        raise ValueError("private receipt path required")
    receipt_path=Path(args.receipt)
    previous=json.loads(receipt_path.read_text(encoding="utf-8")) if receipt_path.exists() else {"inserted":[]}
    if previous.get("batch_id",plan["batch_id"])!=plan["batch_id"] or previous.get("plan_sha256",plan["sha256"])!=plan["sha256"]:
        raise ValueError("receipt belongs to another plan")
    if args.mode=="apply":
        receipt=recover_receipt(db,plan,previous);shared.write_private(receipt_path,receipt)
        if plan["rows"]:db.query(apply_sql(plan))
        receipt=recover_receipt(db,plan,receipt);receipt["phase"]="completed";shared.write_private(receipt_path,receipt)
        print(json.dumps({"inserted":len(receipt["inserted"]),"skipped":len(plan["rows"])-len(receipt["inserted"])}))
    else:
        if not receipt_path.exists():raise ValueError("a reviewed receipt is required")
        result=db.query(revert_sql(plan,previous["inserted"])) if previous["inserted"] else {"removed":0}
        shared.write_private(str(receipt_path)+".reverted.json",result);print(json.dumps(result))


if __name__=="__main__":
    main()
