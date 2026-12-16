package types

// Fixed, bounded application-ledger lineage. No ledger field becomes SQL.
// Earlier physical rows are intentionally not required to remain current;
// their insert-only receipts bind the original fresh-output capability and
// every forbidden-to-transfer field. Current row/source/navigation checks are
// applied separately to the selected latest receipt.
func wikiMetadataLineageSQL() string {
	return `EXISTS(WITH RECURSIVE metadata_history AS (
 SELECT metadata_receipt.dedup_key AS key,metadata_receipt.payload::jsonb AS payload,
 CASE WHEN metadata_receipt.payload->>'transfer_depth' ~ '^(0|[1-9]|[12][0-9]|3[0-2])$'
 THEN (metadata_receipt.payload->>'transfer_depth')::integer ELSE -1 END AS depth,
 ARRAY[metadata_receipt.dedup_key]::text[] AS seen
 UNION ALL
 SELECT previous.dedup_key,previous.payload::jsonb,h.depth-1,h.seen||previous.dedup_key
 FROM metadata_history h JOIN task_pending_ops previous
 ON previous.tenant_id=metadata_receipt.tenant_id AND previous.scope=metadata_receipt.scope
 AND previous.scope_id=metadata_receipt.scope_id AND previous.task_type='wiki:metadata_attestation'
 AND previous.op='attested' AND previous.claimed_at IS NULL AND previous.fail_count=0
 AND previous.dedup_key=h.payload->>'previous_receipt'
 WHERE h.depth>0 AND cardinality(h.seen)<33 AND NOT previous.dedup_key=ANY(h.seen)
 ) SELECT 1 FROM metadata_history
 HAVING count(*)=max(depth)+1 AND min(depth)=0 AND max(depth) BETWEEN 0 AND 32
 AND bool_and(COALESCE(jsonb_typeof(payload)='object' AND octet_length(payload::text)<=262144
 AND (SELECT count(*) FROM jsonb_object_keys(payload))=18
 AND payload->>'protocol'=metadata_receipt.payload->>'protocol'
 AND payload->>'tenant_id'=metadata_receipt.payload->>'tenant_id'
 AND payload->>'knowledge_base_id'=metadata_receipt.payload->>'knowledge_base_id'
 AND payload->>'page_id'=metadata_receipt.payload->>'page_id'
 AND payload->>'version'=metadata_receipt.payload->>'version'
 AND payload->>'immutable_sha256'=metadata_receipt.payload->>'immutable_sha256'
 AND payload->>'input_sha256'=metadata_receipt.payload->>'input_sha256'
 AND payload->>'hold_sha256'=metadata_receipt.payload->>'hold_sha256'
 AND payload->'source_versions'=metadata_receipt.payload->'source_versions'
 AND payload->'source_epochs'=metadata_receipt.payload->'source_epochs'
 AND payload->'navigation'=metadata_receipt.payload->'navigation'
 AND jsonb_typeof(payload->'transfer_depth')='number' AND payload->>'transfer_depth'=depth::text
 AND key=encode(pg_catalog.sha256(convert_to(payload::text,'UTF8')),'hex')
 AND payload->>'row_sha256' ~ '^[0-9a-f]{64}$' AND payload->>'go_sha256' ~ '^[0-9a-f]{64}$'
 AND payload->>'seal_sha256' ~ '^[0-9a-f]{64}$' AND payload->>'dependency_sha256' ~ '^[0-9a-f]{64}$'
 AND CASE WHEN depth=0 THEN payload->>'previous_receipt'='' AND payload->>'origin_receipt'=''
 AND (metadata_receipt.payload->>'transfer_depth'='0' OR key=metadata_receipt.payload->>'origin_receipt')
 ELSE payload->>'previous_receipt' ~ '^[0-9a-f]{64}$'
 AND payload->>'origin_receipt'=metadata_receipt.payload->>'origin_receipt'
 AND payload->>'origin_receipt' ~ '^[0-9a-f]{64}$' END,false)))`
}
