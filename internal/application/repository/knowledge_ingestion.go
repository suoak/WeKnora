package repository

import (
	"context"
	"strings"

	"github.com/Tencent/WeKnora/internal/types"
)

// ReadKnowledgeIngestions projects only the authorized page. No historical
// metadata, publication receipts or content is updated by this read path.
func (r *knowledgeRepository) ReadKnowledgeIngestions(ctx context.Context, tenant uint64, kb string, ids []string) (map[string]*types.KnowledgeIngestion, error) {
	out := map[string]*types.KnowledgeIngestion{}
	if tenant == 0 || kb == "" || len(ids) == 0 || len(ids) > 1000 {
		return out, nil
	}
	var rows []*types.Knowledge
	if err := r.db.WithContext(ctx).Select("id", "tenant_id", "knowledge_base_id", "metadata", "ingestion_record", "created_at").
		Where("tenant_id=? AND knowledge_base_id=? AND id IN ?", tenant, kb, ids).Find(&rows).Error; err != nil {
		return nil, err
	}
	sources := map[string]types.DataSource{}
	sourceIDs, originKBs := []string{}, []string{kb}
	for _, row := range rows {
		metadata, _ := row.Metadata.Map()
		if id, ok := metadata["datasource_id"].(string); ok {
			sourceIDs = append(sourceIDs, id)
		}
		if row.IngestionRecord != nil && row.IngestionRecord.TenantID == tenant {
			sourceIDs = append(sourceIDs, row.IngestionRecord.DataSourceID)
			originKBs = append(originKBs, row.IngestionRecord.KnowledgeBaseID)
		}
	}
	var ds []types.DataSource
	// Include deleted sources: they remain evidence, never new access authority.
	if err := r.db.WithContext(ctx).Unscoped().Where("tenant_id=? AND knowledge_base_id=? AND id IN ?", tenant, kb, sourceIDs).
		Select("id", "tenant_id", "knowledge_base_id", "name", "owner_user_id").Find(&ds).Error; err != nil {
		return nil, err
	}
	for _, source := range ds {
		sources[source.ID] = source
	}
	var personal []struct{ KnowledgeID, UserID string }
	if err := r.db.WithContext(ctx).Table("feishu_personal_imports").Select("knowledge_id,user_id").
		Where("kb_id=? AND knowledge_id IN ? AND auth_mode='user_oauth'", kb, ids).Scan(&personal).Error; err != nil {
		return nil, err
	}
	authorized := map[string]map[string]bool{}
	for _, p := range personal {
		if authorized[p.KnowledgeID] == nil {
			authorized[p.KnowledgeID] = map[string]bool{}
		}
		if p.UserID != "" {
			authorized[p.KnowledgeID][p.UserID] = true
		}
	}
	// Legacy source ownership is recoverable only from one unambiguous,
	// tenant-scoped creation actor; API compatibility actors are excluded.
	var owners []struct{ ScopeID, TargetID, ActorUserID string }
	if err := r.db.WithContext(ctx).Raw(`SELECT a.scope_id,a.target_id,a.actor_user_id FROM audit_logs a
 WHERE a.tenant_id=? AND a.scope_type='knowledge_base' AND a.scope_id IN ? AND a.target_id IN ?
 AND a.target_type='data_source' AND a.action='datasource.created'
 AND a.outcome IN ('accepted','success') AND a.actor_user_id<>''
 AND ((coalesce(a.details->>'api_key_id','')='' AND coalesce(a.details->>'api_key_name','')='') OR EXISTS (
 SELECT 1 FROM tenant_api_keys key WHERE CAST(key.id AS TEXT)=a.details->>'api_key_id'
 AND (key.tenant_id=a.tenant_id OR EXISTS(SELECT 1 FROM api_key_tenant_scopes scope
 WHERE scope.api_key_id=key.id AND scope.tenant_id=a.tenant_id))
 AND key.scope_type='user_mcp' AND key.owner_user_id=a.actor_user_id))`, tenant, originKBs, sourceIDs).Scan(&owners).Error; err != nil {
		return nil, err
	}
	ownerCandidates := map[string]map[string]bool{}
	for _, p := range owners {
		key := p.ScopeID + "/" + p.TargetID
		if ownerCandidates[key] == nil {
			ownerCandidates[key] = map[string]bool{}
		}
		ownerCandidates[key][p.ActorUserID] = true
	}
	for _, row := range rows {
		record := types.KnowledgeIngestionRecord{TenantID: tenant, KnowledgeBaseID: kb, Method: "unknown", Trigger: "unknown", SyncedAt: row.CreatedAt}
		if row.IngestionRecord != nil {
			if row.IngestionRecord.TenantID != tenant {
				continue
			}
			record = *row.IngestionRecord // origin KB survives a same-tenant move
		} else {
			metadata, _ := row.Metadata.Map()
			sourceID, _ := metadata["datasource_id"].(string)
			if source, ok := sources[sourceID]; ok {
				record.Method = "datasource_sync"
				record.DataSourceID, record.DataSourceName, record.OwnerUserID = source.ID, source.Name, source.OwnerUserID
			}
		}
		if record.Trigger == "schedule" {
			record.InitiatorUserID = ""
		}
		if record.OwnerUserID == "" {
			if source, ok := sources[record.DataSourceID]; ok && source.KnowledgeBaseID == record.KnowledgeBaseID {
				record.OwnerUserID = source.OwnerUserID
			}
			candidates := ownerCandidates[record.KnowledgeBaseID+"/"+record.DataSourceID]
			if record.OwnerUserID == "" && record.DataSourceID != "" && len(candidates) == 1 {
				for user := range candidates {
					record.OwnerUserID = user
				}
			}
		}
		out[row.ID] = &types.KnowledgeIngestion{KnowledgeIngestionRecord: record}
	}
	var users []types.User
	userIDs := []string{}
	for id, record := range out {
		userIDs = append(userIDs, record.InitiatorUserID, record.OwnerUserID, record.AuthorizedUserID)
		for user := range authorized[id] {
			userIDs = append(userIDs, user)
		}
	}
	if err := r.db.WithContext(ctx).Where("id IN ?", userIDs).Where(`(tenant_id=? OR id IN (SELECT user_id FROM tenant_members WHERE tenant_id=? AND status='active' AND deleted_at IS NULL))`, tenant, tenant).
		Select("id", "username").Find(&users).Error; err != nil {
		return nil, err
	}
	people := map[string]*types.KnowledgeSubmitter{}
	for _, user := range users {
		if !types.IsSyntheticUserID(user.ID) && strings.TrimSpace(user.Username) != "" {
			people[user.ID] = &types.KnowledgeSubmitter{Kind: "user", UserID: user.ID, Name: user.Username}
		}
	}
	for id, value := range out {
		value.Initiator = people[value.InitiatorUserID]
		value.Owner = people[value.OwnerUserID]
		value.AuthorizedUser = people[value.AuthorizedUserID]
		if value.Initiator == nil {
			value.InitiatorUserID = ""
		}
		if value.Owner == nil {
			value.OwnerUserID = ""
		}
		if value.AuthorizedUser == nil {
			value.AuthorizedUserID = ""
		}
		if value.AuthorizedUser == nil && len(authorized[id]) == 1 {
			for user := range authorized[id] {
				value.AuthorizedUser = people[user]
			}
			if value.Method == "unknown" {
				value.Method = "feishu_personal_oauth"
			}
		}
	}
	return out, nil
}
