package webbody

import "strings"

// PendingGitLabWikiPredicate is only a private metadata prefilter. The concrete
// Web member body issuer must additionally check live GitLab read/version
// authority and fence the datasource configuration before and after that call.
// Durable connector dispatch uses BeginStage without BeginAttempt, so an absent
// root is legitimate only with the exact immutable dispatch and sink receipt.
func PendingGitLabWikiPredicate(alias string) string {
	source := `doc.channel='gitlab' AND doc.type='file'
 AND COALESCE(doc.file_hash,'')<>'' AND COALESCE(doc.file_path,'')<>''
 AND doc.metadata->>'sink_protocol'='ordinary-v1'
 AND COALESCE(doc.metadata->>'sink_external_id','')<>''
 AND doc.metadata->>'external_id' IN ('ordinary-candidate:'||doc.id,` +
		`doc.metadata->>'sink_external_id')
 AND COALESCE(doc.metadata->>'gitlab_project_id','')<>''
 AND COALESCE(doc.metadata->>'gitlab_ref','')<>''
 AND COALESCE(doc.metadata->>'gitlab_path','')<>''
 AND doc.metadata->>'gitlab_content_sha256' ~ '^[0-9A-Fa-f]{64}$'
 AND EXISTS(SELECT 1 FROM data_sources ds WHERE ds.id=doc.metadata->>'datasource_id'
  AND ds.tenant_id=doc.tenant_id AND ds.knowledge_base_id=doc.knowledge_base_id AND ds.type='gitlab'
  AND ds.status IN ('active','error') AND ds.legacy_access_state IN ('active','unmanaged')
  AND ds.deleted_at IS NULL AND ds.config IS NOT NULL)
 AND NOT EXISTS(SELECT 1 FROM knowledge_asset_lifecycles life
  WHERE life.tenant_id=doc.tenant_id AND life.knowledge_id=doc.id AND life.state IS DISTINCT FROM ` +
		`'active')
 AND EXISTS(SELECT 1 FROM task_pending_ops accepted WHERE accepted.tenant_id=doc.tenant_id
  AND accepted.scope='ordinary_sink' AND accepted.scope_id=doc.metadata->>'datasource_id'
  AND accepted.task_type='source_accept' AND accepted.op IN ('accepted','completed')
  AND accepted.payload->>'tenant_id'=doc.tenant_id::text
  AND accepted.payload->>'knowledge_base_id'=doc.knowledge_base_id
  AND accepted.payload->>'datasource_id'=accepted.scope_id
  AND accepted.payload->>'external_id'=doc.metadata->>'sink_external_id'
  AND accepted.payload->>'knowledge_id'=doc.id
  AND accepted.payload->>'previous_id'=doc.metadata->>'sink_previous_id')
 AND (SELECT count(*) FROM task_pending_ops dispatch WHERE dispatch.tenant_id=doc.tenant_id
  AND dispatch.scope='knowledge_dispatch' AND dispatch.scope_id=doc.id)=1
 AND EXISTS(SELECT 1 FROM task_pending_ops dispatch WHERE dispatch.tenant_id=doc.tenant_id
  AND dispatch.scope='knowledge_dispatch' AND dispatch.scope_id=doc.id AND ` +
		`dispatch.task_type='document:process'
  AND dispatch.op IN ('processed','completed') AND dispatch.payload->>'payload_version'='1'
  AND COALESCE(dispatch.payload->>'attempt_id','')<>''
  AND dispatch.payload->>'source_id'=doc.metadata->>'datasource_id'
  AND dispatch.payload->>'external_id'='ordinary-candidate:'||doc.id
  AND dispatch.payload->>'revision'=doc.file_hash
  AND dispatch.payload->'task'->>'tenant_id'=doc.tenant_id::text
  AND dispatch.payload->'task'->>'knowledge_base_id'=doc.knowledge_base_id
  AND dispatch.payload->'task'->>'knowledge_id'=doc.id
  AND dispatch.payload->'task'->>'file_path'=doc.file_path
  AND dispatch.payload->'task'->>'dispatch_id'=dispatch.dedup_key
  AND dispatch.payload->'task'->>'attempt'=(SELECT MAX(s.attempt)::text FROM ` +
		`knowledge_processing_spans s WHERE s.knowledge_id=doc.id))`
	return pendingWikiPredicate(alias, strings.ReplaceAll(source, "doc.", alias+"."),
		"root.kind='stage' AND root.name='postprocess' AND root.status='done'")
}
