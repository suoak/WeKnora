package repository

import (
	"database/sql"
	"errors"
	"fmt"
	"sort"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

var ErrManagedFeishuTrashUnsupported = errors.New("managed Feishu recoverable Trash profile unsupported or changed")

// CheckManagedFeishuTrashRoots is pure nominal composition validation. It
// accepts no wrapper/registration and returns no database or source grant.
func CheckManagedFeishuTrashRoots(root *gorm.DB, keys, tenants any) error {
	k, ok := keys.(*tenantAPIKeyRepository)
	t, tok := tenants.(*tenantRepository)
	if !ok || !tok || k == nil || t == nil || root == nil || root.Config == nil || root.Statement == nil ||
		k.db != root || t.db != root || root.Error != nil || root.Statement.SkipHooks || root.DryRun || root.PrepareStmt {
		return ErrManagedFeishuTrashUnsupported
	}
	if dialect, ok := root.Dialector.(*postgres.Dialector); !ok || dialect == nil {
		return ErrManagedFeishuTrashUnsupported
	}
	pool, ok := root.ConnPool.(*sql.DB)
	statementPool, sok := root.Statement.ConnPool.(*sql.DB)
	if !ok || !sok || pool == nil || pool != statementPool {
		return ErrManagedFeishuTrashUnsupported
	}
	return nil
}

type managedTrashBinding struct {
	ID, KB, Channel, Source, External, Resource, ResourceKnowledge, ResourceKB, ResourceSource, ResourceExternal string
	Current, Active, State, AttemptStatus, AttemptResource                                                       string
	Tenant, ResourceTenant                                                                                       uint64
	Generation, AttemptGeneration                                                                                int64
}

const managedTrashDiscovery = `SELECT k.id,k.tenant_id AS tenant,k.knowledge_base_id AS kb,k.channel,
COALESCE(k.metadata->>'datasource_id','') AS source,COALESCE(k.metadata->>'external_id','') AS external,
COALESCE(r.id,'') AS resource,COALESCE(r.knowledge_id,'') AS resource_knowledge,
COALESCE(r.knowledge_base_id,'') AS resource_kb,
COALESCE(r.data_source_id,'') AS resource_source,COALESCE(r.external_id,'') AS resource_external,
COALESCE(r.tenant_id,0) AS resource_tenant,COALESCE(r.current_attempt,'') AS current,
COALESCE(r.active_attempt,'') AS active,COALESCE(r.state,'') AS state,COALESCE(r.generation,0) AS generation,
COALESCE(a.status,'') AS attempt_status,COALESCE(a.resource_id,'') AS attempt_resource,
COALESCE(a.generation,0) AS attempt_generation
FROM knowledges k LEFT JOIN feishu_legacy_resources r ON r.knowledge_id=k.id OR
(r.tenant_id=k.tenant_id AND r.knowledge_base_id=k.knowledge_base_id
 AND r.data_source_id=k.metadata->>'datasource_id' AND r.external_id=k.metadata->>'external_id')
LEFT JOIN feishu_legacy_attempts a ON a.id=r.current_attempt WHERE k.id IN ? ORDER BY k.id,r.id`

func discoverManagedTrash(tx *gorm.DB, ids []string) ([]managedTrashBinding, error) {
	if tx == nil || len(ids) == 0 || len(ids) > 200 {
		return nil, ErrManagedFeishuTrashUnsupported
	}
	seen := map[string]bool{}
	for _, id := range ids {
		if id == "" || seen[id] {
			return nil, ErrManagedFeishuTrashUnsupported
		}
		seen[id] = true
	}
	var rows []managedTrashBinding
	if err := tx.Raw(managedTrashDiscovery, ids).Scan(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) != len(ids) {
		return nil, ErrManagedFeishuTrashUnsupported
	}
	seen = map[string]bool{}
	for _, row := range rows {
		if seen[row.ID] {
			return nil, ErrManagedFeishuTrashUnsupported
		}
		seen[row.ID] = true
	}
	return rows, nil
}

// Detection performs only fixed metadata reads. Malformed/foreign resource
// bindings are detected by knowledge identity too, never silently unmanaged.
func ManagedFeishuTrashSelection(tx *gorm.DB, ids []string) (bool, error) {
	if tx == nil {
		return false, ErrManagedFeishuTrashUnsupported
	}
	if _, ok := tx.Dialector.(*postgres.Dialector); !ok {
		return false, nil
	}
	rows, err := discoverManagedTrash(tx, ids)
	if err != nil {
		return false, err
	}
	for _, row := range rows {
		if row.Resource != "" {
			return true, nil
		}
	}
	return false, nil
}

func validManagedTrashBinding(row managedTrashBinding, tenant uint64, kb string) bool {
	return row.Tenant == tenant && row.ResourceTenant == tenant && row.KB == kb && row.ResourceKB == kb && legacySourceKind(row.Channel) &&
		row.Resource != "" && row.ResourceKnowledge == row.ID && row.Source != "" && row.External != "" &&
		row.Source == row.ResourceSource && row.External == row.ResourceExternal && row.State == "active" &&
		row.Current != "" && row.Current == row.Active && row.AttemptStatus == "published" &&
		row.AttemptResource == row.Resource && row.Generation > 0 && row.Generation == row.AttemptGeneration
}

// LockManagedFeishuTrashSources follows native publication order, before the
// service's existing actor/member/KB/knowledge locks. No authority callbacks run.
func LockManagedFeishuTrashSources(tx *gorm.DB, tenant uint64, kb string, ids []string) error {
	before, err := discoverManagedTrash(tx, ids)
	if err != nil {
		return err
	}
	sources, identities, kids, resources, attempts := map[string]bool{}, map[string]bool{}, map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, row := range before {
		if !validManagedTrashBinding(row, tenant, kb) {
			return ErrManagedFeishuTrashUnsupported
		}
		sources[row.Source], identities[fmt.Sprintf("%d:%s:%s:%s", tenant, kb, row.Source, row.External)] = true, true
		kids["feishu-kid:"+row.ID], resources[row.Resource], attempts[row.Current] = true, true, true
	}
	ordered := func(set map[string]bool) []string {
		out := make([]string, 0, len(set))
		for id := range set {
			out = append(out, id)
		}
		sort.Strings(out)
		return out
	}
	for _, source := range ordered(sources) {
		var id string
		read := tx.Raw(`SELECT d.id FROM data_sources d JOIN tenants t ON t.id=d.tenant_id
JOIN knowledge_bases k ON k.id=d.knowledge_base_id AND k.tenant_id=d.tenant_id
WHERE d.id=? AND d.tenant_id=? AND d.knowledge_base_id=? AND d.deleted_at IS NULL
AND d.legacy_access_state='active' AND d.status IN ('active','error')
AND d.type IN ('feishu','feishu_drive','lark','lark_drive') AND t.status='active' AND t.deleted_at IS NULL
AND k.deleted_at IS NULL FOR UPDATE OF d`, source, tenant, kb).Scan(&id)
		if read.Error != nil {
			return read.Error
		}
		if read.RowsAffected != 1 || id != source {
			return ErrManagedFeishuTrashUnsupported
		}
	}
	for _, set := range []map[string]bool{identities, kids} {
		for _, key := range ordered(set) {
			if err := tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?,0))", key).Error; err != nil {
				return err
			}
		}
	}
	var locked []string
	if err := tx.Raw("SELECT id FROM feishu_legacy_resources WHERE id IN ? ORDER BY id FOR UPDATE", ordered(resources)).Scan(&locked).Error; err != nil {
		return err
	}
	if len(locked) != len(resources) {
		return ErrManagedFeishuTrashUnsupported
	}
	locked = nil
	if err := tx.Raw("SELECT id FROM feishu_legacy_attempts WHERE id IN ? ORDER BY id FOR UPDATE", ordered(attempts)).Scan(&locked).Error; err != nil {
		return err
	}
	if len(locked) != len(attempts) {
		return ErrManagedFeishuTrashUnsupported
	}
	after, err := discoverManagedTrash(tx, ids)
	if err != nil {
		return err
	}
	for i, row := range after {
		if row != before[i] || !validManagedTrashBinding(row, tenant, kb) {
			return ErrManagedFeishuTrashUnsupported
		}
	}
	return nil
}

const managedTrashLocalStorage = `SELECT count(*) FROM knowledges k WHERE k.id IN ? AND (
k.file_path NOT LIKE 'resource://%' OR NOT EXISTS(SELECT 1 FROM resource_bindings b JOIN resources r ON r.id=b.resource_id
 WHERE b.tenant_id=k.tenant_id AND b.owner_type='knowledge' AND b.owner_id=k.id AND 'resource://'||r.handle=k.file_path)
OR EXISTS(SELECT 1 FROM resource_bindings b LEFT JOIN resources r ON r.id=b.resource_id
 LEFT JOIN storage_backends sb ON sb.id=r.storage_backend_id WHERE b.tenant_id=k.tenant_id
 AND b.owner_type='knowledge' AND b.owner_id=k.id AND (r.id IS NULL OR r.tenant_id<>k.tenant_id
 OR r.provider<>'local' OR r.state<>'active' OR r.lifecycle<>'persistent' OR r.deleted_at IS NOT NULL
 OR r.expires_at IS NOT NULL OR sb.id IS NULL OR sb.tenant_id<>k.tenant_id OR sb.provider<>'local'
 OR sb.status<>'active' OR sb.deleted_at IS NOT NULL)))`

func CheckManagedFeishuTrashLocalStorage(tx *gorm.DB, ids []string) error {
	var bad int64
	if err := tx.Raw(managedTrashLocalStorage, ids).Scan(&bad).Error; err != nil {
		return err
	}
	if bad != 0 {
		return ErrManagedFeishuTrashUnsupported
	}
	return nil
}

// After the existing KB lock, keep the actual local resource/backend profile
// stable through real verification; no provider resolution occurs before this.
func LockManagedFeishuTrashLocalStorage(tx *gorm.DB, ids []string) error {
	var locked []string
	if err := tx.Raw(`SELECT r.id FROM resources r WHERE EXISTS(SELECT 1 FROM resource_bindings b
JOIN knowledges k ON k.id=b.owner_id AND k.tenant_id=b.tenant_id
WHERE b.resource_id=r.id AND r.tenant_id=k.tenant_id AND b.owner_type='knowledge'
AND k.id IN ?) ORDER BY r.id FOR UPDATE`, ids).Scan(&locked).Error; err != nil {
		return err
	}
	locked = nil
	if err := tx.Raw(`SELECT sb.id FROM storage_backends sb WHERE EXISTS(SELECT 1 FROM resources r
JOIN resource_bindings b ON b.resource_id=r.id JOIN knowledges k ON k.id=b.owner_id AND k.tenant_id=b.tenant_id
WHERE r.storage_backend_id=sb.id AND r.tenant_id=k.tenant_id AND sb.tenant_id=k.tenant_id
AND b.owner_type='knowledge' AND k.id IN ?) ORDER BY sb.id FOR SHARE`, ids).Scan(&locked).Error; err != nil {
		return err
	}
	return CheckManagedFeishuTrashLocalStorage(tx, ids)
}
