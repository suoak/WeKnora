package recycle

import (
	"database/sql"
	"errors"

	"github.com/Tencent/WeKnora/internal/assetlifecycle"
	"github.com/Tencent/WeKnora/internal/assetlifecycle/journal"
	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// This private fixed issuer is reached only after the real recovery record,
// retention bindings, Wiki holds and sync suppression have been persisted.
// It issues no context/publisher capability and changes no publication tuple.
func issueManagedFeishuTrash(tx *gorm.DB, c TrashCommand, item Selection, record TrashRecord) error {
	if tx == nil || tx.Statement == nil || tx.Statement.Context == nil || c.Cause != assetlifecycle.UserTrash {
		return ErrIncomplete
	}
	if dialect, ok := tx.Dialector.(*postgres.Dialector); !ok || dialect == nil {
		return ErrIncomplete
	}
	if raw, ok := tx.Statement.ConnPool.(*sql.Tx); !ok || raw == nil {
		return ErrIncomplete
	}
	ctx := tx.Statement.Context
	if err := ctx.Err(); err != nil {
		return err
	}
	caller, cok := ctx.Value(types.CallerContextKey).(types.Caller)
	principal, pok := ctx.Value(types.PrincipalContextKey).(types.Principal)
	if !cok || !pok || principal.Type != types.PrincipalWebUser || principal.ID != c.ActorID || caller.UserID != c.ActorID ||
		caller.TenantID != c.TenantID || ctx.Value(types.TenantAPIKeyScopeContextKey) != nil {
		return ErrIncomplete
	}
	read := tx.Exec(`INSERT INTO feishu_asset_trash_admissions
(transaction_id,tenant_id,knowledge_id,knowledge_base_id,resource_id,attempt_id,generation,
attempt_digest,row_digest,trash_record_id,actor_id,operation_id,journal_operation_id,request_hash,
expected_version,expected_updated_at,trashed_at,manifest_digest,snapshot_digest,hold_digest,binding_digest,cause)
SELECT txid_current(),k.tenant_id,k.id,k.knowledge_base_id,r.id,a.id,r.generation,
md5(to_jsonb(a)::text),md5(to_jsonb(k)::text),tr.id,tr.actor_id,tr.operation_id,?,tr.request_hash,
?,k.updated_at,tr.trashed_at,md5(tr.manifest),md5(tr.snapshot),
md5(COALESCE((SELECT jsonb_agg(to_jsonb(h) ORDER BY h.page_id) FROM knowledge_asset_wiki_holds h
 WHERE h.tenant_id=k.tenant_id AND h.knowledge_id=k.id AND h.trash_record_id=tr.id),'[]'::jsonb)::text),
md5(COALESCE((SELECT jsonb_agg(jsonb_build_object('binding',to_jsonb(b),'resource',to_jsonb(sr)) ORDER BY b.id)
 FROM resource_bindings b JOIN resources sr ON sr.id=b.resource_id
 WHERE b.tenant_id=k.tenant_id AND b.owner_type='knowledge_asset' AND b.owner_id=tr.id),'[]'::jsonb)::text),'USER_TRASH'
FROM knowledges k JOIN feishu_legacy_resources r ON r.knowledge_id=k.id
JOIN feishu_legacy_attempts a ON a.id=r.current_attempt
JOIN knowledge_trash_records tr ON tr.id=? AND tr.tenant_id=k.tenant_id AND tr.knowledge_id=k.id
 AND tr.knowledge_base_id=k.knowledge_base_id
JOIN data_sources d ON d.id=r.data_source_id AND d.tenant_id=k.tenant_id AND d.knowledge_base_id=k.knowledge_base_id
JOIN tenants t ON t.id=k.tenant_id
JOIN knowledge_bases kb ON kb.id=k.knowledge_base_id AND kb.tenant_id=k.tenant_id
WHERE k.id=? AND k.tenant_id=? AND k.knowledge_base_id=? AND k.updated_at=?
AND k.deleted_at IS NULL AND k.parse_status='completed'
AND k.channel IN ('feishu','feishu_drive','lark','lark_drive')
AND r.tenant_id=k.tenant_id AND r.knowledge_base_id=k.knowledge_base_id AND r.state='active'
AND r.data_source_id=k.metadata->>'datasource_id' AND r.external_id=k.metadata->>'external_id'
AND r.current_attempt=r.active_attempt AND a.resource_id=r.id AND a.generation=r.generation AND a.status='published'
AND d.deleted_at IS NULL AND d.legacy_access_state='active' AND d.status IN ('active','error')
AND d.type IN ('feishu','feishu_drive','lark','lark_drive') AND t.status='active' AND t.deleted_at IS NULL AND kb.deleted_at IS NULL
AND tr.actor_id=? AND tr.operation_id=? AND tr.request_hash=? AND tr.trashed_at=? AND tr.restored_at IS NULL
AND md5(tr.manifest)=md5(?) AND md5(tr.snapshot)=md5(?)
AND COALESCE((SELECT version FROM knowledge_asset_lifecycles l WHERE l.tenant_id=k.tenant_id AND l.knowledge_id=k.id),0)=?
AND NOT EXISTS(SELECT 1 FROM knowledge_asset_lifecycles l WHERE l.tenant_id=k.tenant_id AND l.knowledge_id=k.id AND l.state<>'active')
AND EXISTS(SELECT 1 FROM users u JOIN tenant_members m ON m.user_id=u.id WHERE u.id=tr.actor_id
 AND u.is_active=true AND u.deleted_at IS NULL AND m.tenant_id=k.tenant_id AND m.status='active'
 AND m.deleted_at IS NULL AND m.role IN ('owner','admin','contributor'))
AND NOT EXISTS(SELECT 1 FROM feishu_private_kbs p WHERE p.kb_id=k.knowledge_base_id AND p.owner_id<>tr.actor_id)
AND EXISTS(SELECT 1 FROM knowledge_sync_suppressions s WHERE s.tenant_id=k.tenant_id AND s.knowledge_id=k.id
 AND s.data_source_id=r.data_source_id AND s.external_id=r.external_id AND s.trash_record_id=tr.id AND s.released_at IS NULL)
AND (SELECT count(*) FROM feishu_legacy_resources q WHERE q.knowledge_id=k.id OR
 (q.tenant_id=k.tenant_id AND q.knowledge_base_id=k.knowledge_base_id
 AND q.data_source_id=k.metadata->>'datasource_id' AND q.external_id=k.metadata->>'external_id'))=1
AND NOT EXISTS(SELECT 1 FROM (VALUES
 (k.tenant_id::text||':'||k.knowledge_base_id||':'||r.data_source_id||':'||r.external_id),('feishu-kid:'||k.id)) AS held(identity)
 WHERE NOT EXISTS(SELECT 1 FROM pg_locks pl WHERE pl.locktype='advisory' AND pl.pid=pg_backend_pid()
 AND pl.granted AND pl.mode='ExclusiveLock' AND pl.objsubid=1
 AND pl.classid=((hashtextextended(held.identity,0)>>32)&4294967295)::oid
 AND pl.objid=(hashtextextended(held.identity,0)&4294967295)::oid))`,
		operationID(c.OperationID, item.ID), item.Version, record.ID, item.ID, c.TenantID, c.KBID, item.UpdatedAt,
		c.ActorID, c.OperationID, record.RequestHash, record.TrashedAt, record.Manifest, record.Snapshot, item.Version)
	if read.Error != nil {
		return read.Error
	}
	if read.RowsAffected != 1 {
		return errors.Join(journal.ErrConflict, ErrIncomplete)
	}
	return nil
}
