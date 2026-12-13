package repository_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/repository"
	fixture "github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/testutil/syncdb"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestKnowledgeIngestionPostgresProjection(t *testing.T) {
	db := syncdb.Open(t, "postgres")
	require.NoError(t, db.AutoMigrate(&types.User{}, &types.TenantMember{}, &types.KnowledgeBase{}, &types.Knowledge{},
		&types.FeishuPersonalImport{}, &types.AuditLog{}, &types.TenantAPIKey{}, &types.APIKeyTenantScope{},
		&types.KnowledgeHistoricalAttribution{}, &types.KnowledgeHistoricalPersonEvidence{}))
	require.NoError(t, db.Create(&types.Tenant{ID: 7, Name: "synthetic ingestion tenant", Status: "active"}).Error)
	require.NoError(
		t,
		db.Create(
			&types.User{
				ID:           "person",
				Username:     "Verified",
				Email:        "synthetic@example.invalid",
				PasswordHash: "not-a-password",
				TenantID:     7,
			},
		).Error,
	)
	ctx := types.WithKnowledgeIngestion(context.Background(), types.KnowledgeIngestionRecord{
		TenantID: 7, KnowledgeBaseID: "kb",
		Method: "datasource_sync", Trigger: "manual", InitiatorUserID: "person",
		DataSourceID: "removed", DataSourceName: "Snapshot", OwnerUserID: "person", SyncLogID: "run",
	})
	k := &types.Knowledge{ID: "doc", TenantID: 7, KnowledgeBaseID: "kb"}
	require.NoError(t, db.WithContext(ctx).Create(k).Error)
	reader := repository.NewKnowledgeRepository(db).(interface {
		ReadKnowledgeIngestions(context.Context, uint64, string, []string) (map[string]*types.KnowledgeIngestion, error)
		ReadKnowledgeSubmitters(context.Context, uint64, string, []string) (map[string]*types.KnowledgeSubmitter, error)
	})
	rows, err := reader.ReadKnowledgeIngestions(context.Background(), 7, "kb", []string{"doc"})
	require.NoError(t, err)
	require.Equal(t, "Verified", rows["doc"].Initiator.Name)
	require.Equal(t, "Snapshot", rows["doc"].DataSourceName)
	people, err := reader.ReadKnowledgeSubmitters(context.Background(), 7, "kb", []string{"doc"})
	require.NoError(t, err)
	require.Equal(t, "person", people["doc"].UserID)
	foreign, err := reader.ReadKnowledgeIngestions(context.Background(), 8, "kb", []string{"doc"})
	require.NoError(t, err)
	require.Empty(t, foreign)
}

func TestKnowledgeIngestionSnapshotSurvivesDeletedSourceMoveAndRead(t *testing.T) {
	f := fixture.New(t)
	ctx := types.WithKnowledgeIngestion(context.Background(), types.KnowledgeIngestionRecord{
		TenantID: 99, KnowledgeBaseID: "public-kb", Method: "datasource_sync", Trigger: "schedule",
		DataSourceID: "deleted-drive", DataSourceName: "Drive source", OwnerUserID: "B",
		InitiatorUserID: "C", SyncLogID: "batch-1", TaskID: "task-1",
	})
	k := &types.Knowledge{
		ID:              "scheduled",
		TenantID:        99,
		KnowledgeBaseID: "public-kb",
		Channel:         "feishu",
		Metadata:        types.JSON(`{"datasource_id":"deleted-drive","proof":"unchanged"}`),
	}
	require.NoError(t, f.DB.WithContext(ctx).Create(k).Error)
	var before struct{ Metadata, IngestionRecord string }
	require.NoError(
		t,
		f.DB.Table("knowledges").Select("metadata,ingestion_record").Where("id=?", k.ID).Scan(&before).Error,
	)
	// The source no longer exists; same-tenant movement changes catalog scope only.
	require.NoError(t, f.DB.Model(k).Update("knowledge_base_id", "private-kb").Error)
	reader := repository.NewKnowledgeRepository(f.DB).(interface {
		ReadKnowledgeIngestions(context.Context, uint64, string, []string) (map[string]*types.KnowledgeIngestion, error)
		ReadKnowledgeSubmitters(context.Context, uint64, string, []string) (map[string]*types.KnowledgeSubmitter, error)
	})
	rows, err := reader.ReadKnowledgeIngestions(context.Background(), 99, "private-kb", []string{k.ID})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	r := rows[k.ID]
	require.Equal(t, "Drive source", r.DataSourceName)
	require.Equal(t, "B", r.Owner.Name)
	require.Nil(t, r.Initiator)
	require.Empty(t, r.InitiatorUserID)
	require.Equal(t, "batch-1", r.SyncLogID)
	people, err := reader.ReadKnowledgeSubmitters(context.Background(), 99, "private-kb", []string{k.ID})
	require.NoError(t, err)
	require.Empty(t, people)
	foreign, err := reader.ReadKnowledgeIngestions(context.Background(), 1, "private-kb", []string{k.ID})
	require.NoError(t, err)
	require.Empty(t, foreign)
	var after struct{ Metadata, IngestionRecord string }
	require.NoError(
		t,
		f.DB.Table("knowledges").Select("metadata,ingestion_record").Where("id=?", k.ID).Scan(&after).Error,
	)
	require.Equal(t, before, after, "reads and movement preserve original source proofs")
}

func TestKnowledgeIngestionTenantIsolationAndConflictingAudit(t *testing.T) {
	f := fixture.New(t)
	for _, id := range []string{"cross-tenant", "conflict", "manual-sync", "drive-channel", "legacy-api-actor"} {
		require.NoError(
			t,
			f.DB.Exec(
				`INSERT INTO knowledges(id,tenant_id,knowledge_base_id,type,title,source,file_name,
 parse_status,enable_status,channel,metadata)
 VALUES(?,99,'public-kb','file','synthetic','synthetic','synthetic.md','completed','enabled','feishu','{}')`,
				id,
			).Error,
		)
	}
	require.NoError(
		t,
		f.DB.Exec(`UPDATE knowledges SET metadata='{"submitter":{"user_id":"A"}}' WHERE id='cross-tenant'`).Error,
	)
	// A soft-deleted foreign membership is not current tenant attribution.
	require.NoError(
		t,
		f.DB.Exec(
			`INSERT INTO tenant_members(user_id,tenant_id,role,status,deleted_at)
 VALUES('A',99,'contributor','active',CURRENT_TIMESTAMP)`,
		).Error,
	)
	for _, actor := range []string{"B", "C"} {
		require.NoError(t, f.DB.Create(&types.AuditLog{
			TenantID: 99, ScopeType: "knowledge_base", ScopeID: "public-kb",
			Action: types.AuditActionKnowledgeCreated, TargetType: "knowledge", TargetID: "conflict",
			ActorUserID: actor, Outcome: types.AuditOutcomeSuccess,
		}).Error)
	}
	// A Drive connector may use channel=feishu; association uses all three IDs.
	require.NoError(
		t,
		f.DB.Exec(
			`INSERT INTO data_sources(id,tenant_id,knowledge_base_id,name,type,owner_user_id,
 config,status,legacy_access_state)
 VALUES('drive',99,'public-kb','Drive','feishu_drive','B','{}','active','unmanaged')`,
		).Error,
	)
	require.NoError(
		t,
		f.DB.Exec(`UPDATE knowledges SET metadata='{"datasource_id":"drive"}' WHERE id='drive-channel'`).Error,
	)
	record, _ := json.Marshal(
		types.KnowledgeIngestionRecord{
			TenantID:        99,
			KnowledgeBaseID: "public-kb",
			Method:          "datasource_sync",
			Trigger:         "manual",
			InitiatorUserID: "C",
			DataSourceID:    "drive",
			DataSourceName:  "Drive",
			OwnerUserID:     "B",
			SyncLogID:       "manual-batch",
		},
	)
	require.NoError(
		t,
		f.DB.Exec(`UPDATE knowledges SET ingestion_record=? WHERE id='manual-sync'`, string(record)).Error,
	)
	// A pre-fix queued task may have captured a real-looking compatibility
	// account. The stored principal must still not become a verified person.
	require.NoError(t, f.DB.Exec(`INSERT INTO tenant_api_keys
 (id,tenant_id,scope_type,name,key_hash,api_key,capabilities,full_access)
 VALUES(100,99,'tenant','synthetic tenant key','synthetic-100','not-a-usable-key','[]',false)`).Error)
	machine, err := json.Marshal(types.KnowledgeIngestionRecord{
		TenantID: 99, KnowledgeBaseID: "public-kb", Method: "datasource_sync", Trigger: "manual",
		InitiatorUserID: "D", APIKeyID: 100, APIKeyName: "synthetic tenant key",
	})
	require.NoError(t, err)
	require.NoError(t, f.DB.Exec(`UPDATE knowledges SET ingestion_record=? WHERE id='legacy-api-actor'`,
		string(machine)).Error)
	reader := repository.NewKnowledgeRepository(f.DB).(interface {
		ReadKnowledgeIngestions(context.Context, uint64, string, []string) (map[string]*types.KnowledgeIngestion, error)
		ReadKnowledgeSubmitters(context.Context, uint64, string, []string) (map[string]*types.KnowledgeSubmitter, error)
	})
	ids := []string{"cross-tenant", "conflict", "manual-sync", "drive-channel", "legacy-api-actor"}
	people, err := reader.ReadKnowledgeSubmitters(context.Background(), 99, "public-kb", ids)
	require.NoError(t, err)
	require.Nil(t, people["cross-tenant"])
	require.Nil(t, people["conflict"])
	require.Nil(t, people["legacy-api-actor"])
	require.Equal(t, "C", people["manual-sync"].UserID)
	rows, err := reader.ReadKnowledgeIngestions(context.Background(), 99, "public-kb", ids)
	require.NoError(t, err)
	require.Equal(t, "Drive", rows["drive-channel"].DataSourceName)
	require.Equal(t, "B", rows["drive-channel"].Owner.UserID)
	require.Equal(t, "C", rows["manual-sync"].Initiator.UserID)
	require.Nil(t, rows["legacy-api-actor"].Initiator)
	// A source ID belonging to another KB cannot provide a name or owner.
	require.NoError(t, f.DB.Exec(`UPDATE data_sources SET knowledge_base_id='private-kb' WHERE id='drive'`).Error)
	rows, err = reader.ReadKnowledgeIngestions(context.Background(), 99, "public-kb", []string{"drive-channel"})
	require.NoError(t, err)
	require.Empty(t, rows["drive-channel"].DataSourceID)
}

func TestKnowledgeIngestionRecoversDeletedOwnerAuditWithoutGuessingOAuthInitiator(t *testing.T) {
	f := fixture.New(t)
	ctx := types.WithKnowledgeIngestion(context.Background(), types.KnowledgeIngestionRecord{
		TenantID: 99, KnowledgeBaseID: "public-kb", DataSourceID: "removed-source",
		DataSourceName: "Retained source", Method: "datasource_sync", Trigger: "schedule",
	})
	require.NoError(
		t,
		f.DB.WithContext(ctx).
			Create(&types.Knowledge{ID: "owner-audit", TenantID: 99, KnowledgeBaseID: "public-kb"}).
			Error,
	)
	require.NoError(t, f.DB.Exec(`UPDATE knowledges SET knowledge_base_id='private-kb' WHERE id='owner-audit'`).Error)
	createAudit := func(actor string) {
		require.NoError(t, f.DB.Create(&types.AuditLog{
			TenantID: 99, ScopeType: "knowledge_base", ScopeID: "public-kb", TargetType: "data_source",
			TargetID: "removed-source", Action: types.AuditActionDataSourceCreated,
			ActorUserID: actor, Outcome: types.AuditOutcomeSuccess,
		}).Error)
	}
	createAudit("B")
	reader := repository.NewKnowledgeRepository(f.DB).(interface {
		ReadKnowledgeIngestions(context.Context, uint64, string, []string) (map[string]*types.KnowledgeIngestion, error)
	})
	rows, err := reader.ReadKnowledgeIngestions(context.Background(), 99, "private-kb", []string{"owner-audit"})
	require.NoError(t, err)
	require.Equal(t, "B", rows["owner-audit"].Owner.UserID)
	createAudit("C")
	rows, err = reader.ReadKnowledgeIngestions(context.Background(), 99, "private-kb", []string{"owner-audit"})
	require.NoError(t, err)
	require.Nil(t, rows["owner-audit"].Owner, "conflicting source creation actors remain unknown")
	ctx = types.WithKnowledgeIngestion(context.Background(), types.KnowledgeIngestionRecord{
		TenantID: 99, KnowledgeBaseID: "public-kb", Method: "feishu_personal_oauth",
		Trigger: "system", AuthorizedUserID: "B",
	})
	require.NoError(
		t,
		f.DB.WithContext(ctx).
			Create(&types.Knowledge{ID: "oauth-authorizer", TenantID: 99, KnowledgeBaseID: "public-kb"}).
			Error,
	)
	rows, err = reader.ReadKnowledgeIngestions(context.Background(), 99, "public-kb", []string{"oauth-authorizer"})
	require.NoError(t, err)
	require.Equal(t, "B", rows["oauth-authorizer"].AuthorizedUser.UserID)
	require.Nil(t, rows["oauth-authorizer"].Initiator)
}

func TestKnowledgeIngestionLatestSyncDoesNotReplaceOriginalSubmitter(t *testing.T) {
	f := fixture.New(t)
	first := types.WithKnowledgeIngestion(context.Background(), types.KnowledgeIngestionRecord{
		TenantID: 99, KnowledgeBaseID: "public-kb", Method: "datasource_sync", Trigger: "manual",
		InitiatorUserID: "B", DataSourceID: "source", SyncLogID: "first-batch",
	})
	k := &types.Knowledge{ID: "versioned-ingestion", TenantID: 99, KnowledgeBaseID: "public-kb"}
	require.NoError(t, f.DB.WithContext(first).Create(k).Error)
	scheduled := types.WithKnowledgeIngestion(context.Background(), types.KnowledgeIngestionRecord{
		TenantID: 99, KnowledgeBaseID: "public-kb", Method: "datasource_sync", Trigger: "schedule",
		DataSourceID: "source", SyncLogID: "scheduled-batch",
	})
	require.NoError(t, k.RefreshIngestion(scheduled, k.IngestionRecord))
	encoded, err := json.Marshal(k.IngestionRecord)
	require.NoError(t, err)
	require.NoError(t, f.DB.Exec(`UPDATE knowledges SET ingestion_record=?,knowledge_base_id='private-kb' WHERE id=?`,
		string(encoded), k.ID).Error)
	reader := repository.NewKnowledgeRepository(f.DB).(interface {
		ReadKnowledgeSubmitters(context.Context, uint64, string, []string) (map[string]*types.KnowledgeSubmitter, error)
		ReadKnowledgeIngestions(context.Context, uint64, string, []string) (map[string]*types.KnowledgeIngestion, error)
	})
	people, err := reader.ReadKnowledgeSubmitters(context.Background(), 99, "private-kb", []string{k.ID})
	require.NoError(t, err)
	require.Equal(t, "B", people[k.ID].UserID)
	rows, err := reader.ReadKnowledgeIngestions(context.Background(), 99, "private-kb", []string{k.ID})
	require.NoError(t, err)
	require.Equal(t, "scheduled-batch", rows[k.ID].SyncLogID)
	require.Equal(t, "schedule", rows[k.ID].Trigger)
	require.Nil(t, rows[k.ID].Initiator)

	// The first modern sync of a legacy document must not replace its creator
	// with the current operator or suppress existing verified attribution.
	legacy := &types.Knowledge{
		ID: "legacy-versioned-ingestion", TenantID: 99, KnowledgeBaseID: "public-kb",
	}
	require.NoError(t, f.DB.Omit("IngestionRecord").Create(legacy).Error)
	require.NoError(t, legacy.RefreshIngestion(scheduled, nil))
	encoded, err = json.Marshal(legacy.IngestionRecord)
	require.NoError(t, err)
	require.NoError(t, f.DB.Exec(`UPDATE knowledges SET ingestion_record=?,metadata=? WHERE id=?`,
		string(encoded), `{"submitter":{"user_id":"B"}}`, legacy.ID).Error)
	people, err = reader.ReadKnowledgeSubmitters(context.Background(), 99, "public-kb", []string{legacy.ID})
	require.NoError(t, err)
	require.Equal(t, "B", people[legacy.ID].UserID)
}

func TestKnowledgeIngestionHistoricalOAuthOwnerIsNotSubmissionEvidence(t *testing.T) {
	f := fixture.New(t)
	for _, id := range []string{"oauth-owner-only", "oauth-with-creator"} {
		k := &types.Knowledge{ID: id, TenantID: 99, KnowledgeBaseID: "public-kb"}
		require.NoError(t, f.DB.Omit("IngestionRecord").Create(k).Error)
		require.NoError(t, f.DB.Create(&types.FeishuPersonalImport{
			ID: id + "-import", UserID: "B", AppID: "synthetic-app", OpenID: id,
			KBID: "public-kb", KnowledgeID: id, AuthMode: "user_oauth",
			ResourceType: "docx", DocumentToken: id,
		}).Error)
	}
	require.NoError(t, f.DB.Create(&types.AuditLog{
		TenantID: 99, ScopeType: "knowledge_base", ScopeID: "public-kb",
		Action: types.AuditActionKnowledgeCreated, TargetType: "knowledge", TargetID: "oauth-with-creator",
		ActorUserID: "C", Outcome: types.AuditOutcomeSuccess,
	}).Error)
	reader := repository.NewKnowledgeRepository(f.DB).(interface {
		ReadKnowledgeSubmitters(context.Context, uint64, string, []string) (map[string]*types.KnowledgeSubmitter, error)
		ReadKnowledgeIngestions(context.Context, uint64, string, []string) (map[string]*types.KnowledgeIngestion, error)
	})
	ids := []string{"oauth-owner-only", "oauth-with-creator"}
	people, err := reader.ReadKnowledgeSubmitters(context.Background(), 99, "public-kb", ids)
	require.NoError(t, err)
	require.Nil(t, people[ids[0]], "authorization alone cannot identify the original submitter")
	require.Equal(t, "C", people[ids[1]].UserID, "creation evidence is independent of the OAuth owner")
	rows, err := reader.ReadKnowledgeIngestions(context.Background(), 99, "public-kb", ids)
	require.NoError(t, err)
	for _, id := range ids {
		require.Equal(t, "B", rows[id].AuthorizedUser.UserID)
		require.Nil(t, rows[id].Initiator, "historical ownership does not identify a sync initiator")
	}
}
