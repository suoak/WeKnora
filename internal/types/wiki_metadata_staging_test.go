package types

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func wikiStagingGuardedFixture(t *testing.T) (*gorm.DB, *WikiPage, context.Context) {
	t.Helper()
	db, page, _ := wikiSQLiteVerifierFixture(t)
	for _, statement := range []string{
		`CREATE TABLE tenants(id INTEGER PRIMARY KEY,status TEXT,deleted_at DATETIME)`,
		`INSERT INTO tenants(id,status) VALUES(1,'active')`,
		`CREATE TABLE data_sources(id TEXT,knowledge_base_id TEXT,type TEXT,legacy_access_state TEXT,deleted_at DATETIME)`,
		`CREATE TABLE feishu_legacy_resources(knowledge_id TEXT,knowledge_base_id TEXT,state TEXT)`,
		`CREATE TABLE feishu_private_kbs(kb_id TEXT,owner_id TEXT)`,
		`INSERT INTO feishu_private_kbs VALUES('kb','owner')`,
		`INSERT INTO data_sources VALUES('source','kb','gitlab','active',NULL)`,
		`UPDATE knowledges SET channel='web',metadata='{"datasource_id":"source"}' WHERE id='live'`,
	} {
		require.NoError(t, db.Exec(statement).Error)
	}
	db = EnablePrivateKBGuards(EnableLegacyReadGuards(db))
	ctx := WithCaller(context.Background(), Caller{TenantID: 1, UserID: "owner", Role: TenantRoleViewer})
	ctx = context.WithValue(ctx, TenantIDContextKey, uint64(1))
	ctx = context.WithValue(ctx, UserIDContextKey, "owner")
	ctx = context.WithValue(ctx, PrincipalContextKey, Principal{Type: PrincipalWebUser, ID: "owner"})
	ctx = context.WithValue(ctx, TenantRoleContextKey, TenantRoleViewer)
	ctx = WithLocalSourceContentRead(ctx)
	return db.WithContext(ctx), page, ctx
}

func TestWikiMetadataStagingInstalledGuardsRefuseAuthorityAndReceiptChanges(t *testing.T) {
	for _, mode := range []string{"role", "admin", "local", "sync", "cleanup", "evaluation", "api_key", "receipt", "private_owner", "source_revoked"} {
		t.Run(mode, func(t *testing.T) {
			db, page, ctx := wikiStagingGuardedFixture(t)
			tx := db.Begin()
			require.NoError(t, tx.Error)
			defer tx.Rollback()
			err := WithWikiAssetMetadataSnapshot(ctx, tx, func(ctx context.Context) error {
				work := tx.WithContext(ctx)
				owner := ctx.Value(wikiMetadataSnapshotKey{}).(*wikiMetadataSnapshot)
				proof, err := wikiSQLiteVerifyMetadata(work, page, &owner.budget)
				require.NoError(t, err)
				return withWikiMetadataStaging(work, page, proof, func(staged *gorm.DB) error {
					require.NoError(t, CheckWikiAssetMetadataAttestation(staged, page))
					changed := staged.Statement.Context
					switch mode {
					case "role":
						changed = context.WithValue(changed, TenantRoleContextKey, TenantRoleAdmin)
					case "admin":
						changed = context.WithValue(changed, SystemAdminContextKey, true)
					case "local":
						changed = context.WithValue(changed, localSourceContentReadContextKey, false)
					case "sync":
						changed = WithSyncExecution(changed, SyncExecution{TenantID: 1, DataSourceID: "source", Generation: 1})
					case "cleanup":
						changed = WithLegacyWikiCleanup(changed, 1, "kb")
					case "evaluation":
						changed = WithEvaluationCorpusAccess(changed, 1, "kb")
					case "api_key":
						changed = WithTenantAPIKeyScope(changed, TenantAPIKeyScope{KeyID: 1, FullAccess: true})
					case "receipt":
						require.NoError(t, staged.Exec("UPDATE task_pending_ops SET dedup_key=?", strings.Repeat("c", 64)).Error)
					case "private_owner":
						require.NoError(t, staged.Exec("UPDATE feishu_private_kbs SET owner_id='other'").Error)
					case "source_revoked":
						require.NoError(t, staged.Exec("UPDATE data_sources SET legacy_access_state='revoked'").Error)
					}
					return CheckWikiAssetMetadataAttestation(staged.WithContext(changed), page)
				})
			})
			require.Error(t, err)
		})
	}
}

func TestWikiMetadataStagingCannotGrantCountOrEscapePhase(t *testing.T) {
	db, page, _ := wikiSQLiteVerifierFixture(t)
	otherDB := assetReadFixture(t)
	require.NoError(t, db.Exec(`INSERT INTO knowledge_asset_wiki_holds
 (tenant_id,page_id,trash_record_id,knowledge_id,page_version,resolved_at)
 VALUES(1,'page','old-A','trash',1,CURRENT_TIMESTAMP)`).Error)
	tx := db.Begin()
	require.NoError(t, tx.Error)
	defer tx.Rollback()
	var retained *gorm.DB
	err := WithWikiAssetMetadataSnapshot(context.Background(), tx, func(ctx context.Context) error {
		work := tx.WithContext(ctx)
		owner := ctx.Value(wikiMetadataSnapshotKey{}).(*wikiMetadataSnapshot)
		proof, err := wikiSQLiteVerifyMetadata(work, page, &owner.budget)
		require.NoError(t, err)
		return withWikiMetadataStaging(work, page, proof, func(staged *gorm.DB) error {
			retained = staged
			require.NoError(t, CheckWikiAssetMetadataAttestation(staged, page))
			visible, err := WikiAssetMetadataReadPredicate(staged, "wiki_pages")
			require.NoError(t, err)
			var count int64
			require.NoError(t, staged.Table("wiki_pages").Where(visible).Count(&count).Error)
			require.Zero(t, count, "phase-local row verification must NEVER become pre-count approval")
			wrong := *page
			wrong.ID = "other"
			require.ErrorIs(t, CheckWikiAssetMetadataAttestation(staged, &wrong), ErrAssetNotVisible)
			require.ErrorIs(t, CheckWikiAssetMetadataAttestation(otherDB.WithContext(staged.Statement.Context), page), ErrAssetNotVisible)
			changed := WithCaller(staged.Statement.Context, Caller{TenantID: 2, UserID: "changed"})
			require.ErrorIs(t, CheckWikiAssetMetadataAttestation(staged.WithContext(changed), page), ErrAssetNotVisible)
			require.ErrorIs(t, withWikiMetadataStaging(staged, page, proof, func(*gorm.DB) error {
				t.Fatal("nested staging must not inherit an ordinary proof result")
				return nil
			}), ErrAssetNotVisible)
			return nil
		})
	})
	require.NoError(t, err)
	require.ErrorIs(t, CheckWikiAssetMetadataAttestation(retained, page), ErrAssetNotVisible)
}

func TestWikiMetadataStagingDiscardsOnFailureAndCurrentDrift(t *testing.T) {
	for _, mode := range []string{"dependency", "cancel", "physical", "epoch", "panic"} {
		t.Run(mode, func(t *testing.T) {
			db, page, _ := wikiSQLiteVerifierFixture(t)
			tx := db.Begin()
			require.NoError(t, tx.Error)
			defer tx.Rollback()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var retained *gorm.DB
			failure := errors.New("synthetic ordinary proof dependency failure")
			invoke := func() error {
				return WithWikiAssetMetadataSnapshot(ctx, tx, func(ctx context.Context) error {
					work := tx.WithContext(ctx)
					owner := ctx.Value(wikiMetadataSnapshotKey{}).(*wikiMetadataSnapshot)
					proof, err := wikiSQLiteVerifyMetadata(work, page, &owner.budget)
					require.NoError(t, err)
					return withWikiMetadataStaging(work, page, proof, func(staged *gorm.DB) error {
						retained = staged
						switch mode {
						case "dependency":
							return failure
						case "cancel":
							cancel()
						case "physical":
							return staged.Exec("UPDATE wiki_pages SET title='changed' WHERE id='page'").Error
						case "epoch":
							return staged.Exec("UPDATE document_access_epochs SET generation=2").Error
						case "panic":
							panic(failure)
						}
						return nil
					})
				})
			}
			if mode == "panic" {
				require.PanicsWithValue(t, failure, func() { _ = invoke() })
			} else {
				err := invoke()
				require.Error(t, err)
				if mode == "dependency" {
					require.ErrorIs(t, err, failure)
				}
				if mode == "cancel" {
					require.ErrorIs(t, err, context.Canceled)
				}
			}
			require.Error(t, CheckWikiAssetMetadataAttestation(retained, page), "phase deactivates even on error/panic/cancel")
		})
	}
}
