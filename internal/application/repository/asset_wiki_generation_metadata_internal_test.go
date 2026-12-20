package repository

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/assetlifecycle/recycle"
	"github.com/Tencent/WeKnora/internal/database"
	"github.com/Tencent/WeKnora/internal/testutil/feishulegacy"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// Real migrations, selected producer publication, trash, parsed reconstruction
// and receipt issuer. Only the adversarial cases below edit stored proof data.
func wikiGenerationMetadataFixture(t *testing.T) (*gorm.DB, context.Context, *types.WikiPage) {
	return wikiGenerationMetadataFixtureBackend(t, false)
}

// Same established local-source producer/Trash/real reconstruction recipe on
// formal PG. This does not alter the separate managed-Feishu browser fixture.
func wikiGenerationMetadataFixtureBackend(t *testing.T, nativePG bool) (*gorm.DB, context.Context, *types.WikiPage) {
	t.Helper()
	t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION", "true")
	t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION_KBS", "generation-kb")
	cwd, err := os.Getwd()
	require.NoError(t, err)
	root := cwd
	for {
		if _, err := os.Stat(filepath.Join(root, "go.mod")); err == nil {
			break
		}
		parent := filepath.Dir(root)
		require.NotEqual(t, parent, root)
		root = parent
	}
	var db *gorm.DB
	if nativePG {
		dsn := feishulegacy.PrivateDSN(t)
		require.NoError(t, os.Chdir(root))
		migrationErr := database.RunMigrations(dsn)
		require.NoError(t, os.Chdir(cwd))
		require.NoError(t, migrationErr)
		db, err = gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	} else {
		path := filepath.Join(t.TempDir(), "generation.sqlite")
		require.NoError(t, os.Chdir(root))
		migrationErr := database.RunMigrationsWithOptions("sqlite3://unused", database.MigrationOptions{SQLiteDBPath: path})
		require.NoError(t, os.Chdir(cwd))
		require.NoError(t, migrationErr)
		db, err = gorm.Open(sqlite.Open(path+"?_foreign_keys=on&_busy_timeout=5000"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	}
	require.NoError(t, err)
	connection, err := db.DB()
	require.NoError(t, err)
	connection.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = connection.Close() })
	for _, statement := range []string{
		"INSERT INTO tenants(id,name,business) VALUES(1,'synthetic','synthetic')",
		"INSERT INTO users(id,username,email,password_hash,tenant_id) VALUES('owner','owner','owner@example.invalid','synthetic',1)",
		"INSERT INTO knowledge_bases(id,name,tenant_id,embedding_model_id,summary_model_id,type) VALUES('generation-kb','Subject',1,'synthetic','synthetic','document')",
		"INSERT INTO data_sources(id,tenant_id,knowledge_base_id,name,type,config,status,legacy_access_state) VALUES('withdrawn-source',1,'generation-kb','Synthetic','feishu_drive','{}','active','unmanaged')",
	} {
		require.NoError(t, db.Exec(statement).Error)
	}
	for _, id := range []string{"a", "b"} {
		require.NoError(t, db.Exec(`INSERT INTO knowledges(id,tenant_id,knowledge_base_id,type,title,source,file_name,parse_status,enable_status,channel)
 VALUES(?,1,'generation-kb','file','Subject Parent','synthetic-local',?,'completed','enabled','web')`, id, id+".txt").Error)
		require.NoError(t, db.Exec(`INSERT INTO chunks(id,tenant_id,knowledge_base_id,knowledge_id,content,chunk_type,content_revision,is_enabled,chunk_index,start_at,end_at)
 VALUES(?,1,'generation-kb',?,'Subject Parent CURRENT_B','text',1,true,0,0,100)`, id+"-chunk", id).Error)
	}
	require.NoError(t, db.Exec(`UPDATE knowledges SET metadata='{"datasource_id":"withdrawn-source","external_id":"withdrawn"}' WHERE id='a'`).Error)
	db = types.EnablePrivateKBGuards(types.EnableLegacyReadGuards(db))
	db, err = types.EnableAssetLifecycleGuards(db)
	require.NoError(t, err)
	ctx := types.WithExecutionTenant(context.Background(), 1)
	repo := NewWikiPageRepository(db)
	initial, _, err := BeginWikiDocumentRefreshGeneration(ctx, repo, "generation-kb", "b")
	require.NoError(t, err)
	parent := &types.WikiPage{ID: "generation-parent", TenantID: 1, KnowledgeBaseID: "generation-kb", Slug: "concept/parent", Title: "Parent", Content: "CURRENT_B Parent", PageType: "concept", Status: "published", Version: 1, SourceRefs: types.StringArray{"b"}}
	parentTrace, parentInputs := StartWikiInputTrace(initial, "b")
	require.NotNil(t, parentInputs)
	require.False(t, parentInputs.broad)
	// Match wikiPageService.Create's persisted producer identity fields. These
	// are derived from the genuine operation context, never proof/grant flags.
	parent.LastEditSource = types.WikiEditSourceFromContext(parentTrace)
	parent.LastEditorID, _ = types.UserIDFromContext(parentTrace)
	require.NoError(t, repo.Create(parentTrace, parent))
	require.Equal(t, types.WikiEditSourcePipeline, parent.LastEditSource)
	var parentSeal WikiMCPProvenance
	require.NoError(t, db.Where("page_id=?", parent.ID).Take(&parentSeal).Error)
	var parentVersions map[string]string
	require.NoError(t, json.Unmarshal([]byte(parentSeal.SourceVersions), &parentVersions))
	require.Len(t, parentVersions, 1)
	require.NotEmpty(t, parentVersions["b"])
	initial, _, err = BeginWikiDocumentRefreshGeneration(ctx, repo, "generation-kb", "a", "b")
	require.NoError(t, err)
	page := &types.WikiPage{ID: "generation-page", TenantID: 1, KnowledgeBaseID: "generation-kb", Slug: "concept/subject", Title: "Subject", Content: "OLD_A_AND_B", PageType: "concept", Status: "published", Version: 1, ParentSlug: parent.Slug, SourceRefs: types.StringArray{"a", "b"}}
	childTrace, childInputs := StartWikiInputTrace(initial, "a", "b")
	require.NotNil(t, childInputs)
	require.False(t, childInputs.broad)
	page.LastEditSource = types.WikiEditSourceFromContext(childTrace)
	page.LastEditorID, _ = types.UserIDFromContext(childTrace)
	require.NoError(t, repo.Create(childTrace, page))
	require.Equal(t, types.WikiEditSourcePipeline, page.LastEditSource)
	var source types.Knowledge
	require.NoError(t, db.First(&source, "id='a'").Error)
	_, err = recycle.New(db).Trash(ctx, recycle.TrashCommand{TenantID: 1, KBID: "generation-kb", ActorID: "owner", OperationID: "generation-trash", Items: []recycle.Selection{{ID: "a", UpdatedAt: source.UpdatedAt}}})
	require.NoError(t, err)
	var parentHolds int64
	require.NoError(t, db.Raw("SELECT count(*) FROM knowledge_asset_wiki_holds WHERE page_id=?", parent.ID).Scan(&parentHolds).Error)
	require.Zero(t, parentHolds, "A was never a producer of the independently traced parent")
	require.NoError(t, db.Exec("UPDATE data_sources SET legacy_access_state='revoked' WHERE id='withdrawn-source'").Error)
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error { return QueueAssetWikiRepairs(ctx, tx, 1, "generation-kb", "a") }))
	work, _, err := BeginWikiDocumentRefreshGeneration(ctx, repo, "generation-kb", "b")
	require.NoError(t, err)
	targets := WikiDerivedRefreshTargets(work, "b")
	require.Len(t, targets, 1)
	require.Equal(t, page.ID, targets[0].PageID)
	require.Equal(t, page.Version, targets[0].Version)
	require.True(t, targets[0].AssetReconstruction)
	require.True(t, targets[0].FreshFromVerifiedSource)
	require.Equal(t, []string{"b"}, targets[0].Sources)
	next := *page
	next.SourceRefs = targets[0].SourceRefs
	trace, inputTrace := StartWikiInputTrace(work, "b")
	require.NotNil(t, inputTrace)
	require.False(t, inputTrace.broad)
	next.LastEditSource = types.WikiEditSourceFromContext(trace)
	next.LastEditorID, _ = types.UserIDFromContext(trace)
	output, err := ParseWikiAssetReconstructionOutput(trace, `{"supported":true,"title":"Subject","aliases":[],"summary":"Current B","markdown":"CURRENT_B Subject"}`)
	require.NoError(t, err)
	_, next.Title, next.Aliases, next.Summary, next.Content = output.Values()
	require.True(t, output.matches(&next))
	state := preservingGeneration(trace)
	require.NotNil(t, state)
	require.NotEmpty(t, state.assetRepairs[page.ID])
	trace, err = WithParsedWikiAssetReconstruction(trace, &next, output)
	require.NoError(t, err)
	require.NoError(t, repo.Create(trace, &next))
	require.NoError(t, db.Raw("SELECT * FROM wiki_pages WHERE id=?", page.ID).Scan(page).Error)
	require.Equal(t, 2, page.Version)
	require.Equal(t, types.WikiEditSourcePipeline, page.LastEditSource)
	require.Empty(t, page.LastEditorID)
	var receipts int64
	require.NoError(t, db.Table("task_pending_ops").Where("scope=? AND op='attested'", types.WikiAssetMetadataAttestationScope).Count(&receipts).Error)
	require.Positive(t, receipts, "positive evidence must be issued by the actual producer, not synthetic ledger insertion")
	require.ErrorIs(t, types.CheckLegacySourceRead(db.WithContext(ctx), "b", "generation-kb"), types.ErrLegacySourceRestricted)
	restart, _, err := BeginWikiDocumentRefreshGeneration(ctx, repo, "generation-kb", "b")
	require.NoError(t, err)
	require.Empty(t, WikiDerivedRefreshTargets(restart, "b"))
	return db, ctx, page
}

type foreignWikiGenerationMetadataOwner struct{}

func (*foreignWikiGenerationMetadataOwner) RevalidateWikiGenerationMetadata(*gorm.DB, *types.WikiPage, map[string]string) error {
	return nil
}

type promotedWikiGenerationMetadataOwner struct {
	types.NativeWikiGenerationMetadataOwner
}

func TestWikiGenerationMetadataNativeOwnerControls(t *testing.T) {
	for _, mode := range []string{"healthy", "nil_owner", "foreign_owner", "promoted_owner", "expired_owner", "replay", "pool", "page", "tenant", "kb", "version", "empty_refs", "missing_receipt", "corrupted_receipt", "source", "epoch", "incarnation", "navigation", "parent_source", "parent_hold", "unresolved_hold", "hold_identity", "source_revoked", "source_versions", "source_set", "operational", "cancel", "proof_cancel", "proof_cancel_during_source", "deadline", "parent_oversize_header", "source_asset", "capture_source_asset", "capture_missing_seal", "operational_cancel"} {
		t.Run(mode, func(t *testing.T) {
			db, ctx, page := wikiGenerationMetadataFixture(t)
			failure := errors.New("generation proof operational dependency")
			switch mode {
			case "missing_receipt":
				require.NoError(t, db.Exec("DELETE FROM task_pending_ops WHERE scope=?", types.WikiAssetMetadataAttestationScope).Error)
			case "corrupted_receipt":
				require.NoError(t, db.Exec("UPDATE task_pending_ops SET payload='{}' WHERE scope=?", types.WikiAssetMetadataAttestationScope).Error)
			case "source":
				require.NoError(t, db.Exec("UPDATE chunks SET content='DRIFT' WHERE knowledge_id='b'").Error)
			case "epoch":
				require.NoError(t, db.Exec("UPDATE document_access_epochs SET generation=generation+1 WHERE knowledge_id='b'").Error)
			case "incarnation":
				require.NoError(t, db.Exec("UPDATE document_access_epochs SET incarnation=? WHERE knowledge_id='b'", strings.Repeat("f", 32)).Error)
			case "navigation":
				require.NoError(t, db.Exec("UPDATE wiki_pages SET summary='changed ancestor' WHERE id='generation-parent'").Error)
			case "parent_source":
				require.NoError(t, db.Exec("UPDATE wiki_mcp_provenance SET source_versions='{}' WHERE page_id='generation-parent'").Error)
			case "parent_hold":
				require.NoError(t, db.Exec(`INSERT INTO knowledge_asset_wiki_holds(tenant_id,page_id,page_version,trash_record_id,knowledge_id,created_at)
 SELECT tenant_id,'generation-parent',1,trash_record_id,knowledge_id,created_at FROM knowledge_asset_wiki_holds WHERE page_id=?`, page.ID).Error)
			case "unresolved_hold":
				require.NoError(t, db.Exec("UPDATE knowledge_asset_wiki_holds SET resolved_at=NULL WHERE page_id=?", page.ID).Error)
			case "hold_identity":
				// Corrupt only the already genuinely issued receipt's expected hold
				// digest. Preserve canonical/key consistency so the actual hold
				// verifier is reached; immutable hold evidence stays untouched.
				var op types.TaskPendingOp
				require.NoError(t, db.Where("scope=?", types.WikiAssetMetadataAttestationScope).First(&op).Error)
				receipt, err := types.ParseWikiAssetMetadataReceipt(op.Payload)
				require.NoError(t, err)
				receipt.HoldSHA256 = strings.Repeat("f", 64)
				payload, err := json.Marshal(receipt)
				require.NoError(t, err)
				canonical, key, err := types.CanonicalWikiAssetMetadataPayload(db, payload)
				require.NoError(t, err)
				require.NoError(t, db.Exec("UPDATE task_pending_ops SET payload=?,dedup_key=? WHERE id=?", canonical, key, op.ID).Error)
			}
			requestCtx, requestCancel := context.WithCancel(ctx)
			defer requestCancel()
			err := db.WithContext(types.WithLegacyKBAdminMetadata(requestCtx, "generation-kb")).Transaction(func(tx *gorm.DB) error {
				_, proof, err := selectWikiGenerationInputs(tx, "generation-kb", 1)
				if err != nil {
					return err
				}
				capture, err := newWikiSelectedCapture(tx, proof)
				if err != nil {
					return err
				}
				if err := capture.enter(); err != nil {
					return err
				}
				owner := &nativeWikiGenerationMetadataOwner{capture: capture, root: page}
				actual := *page
				switch mode {
				case "page":
					actual.ID = "generation-parent"
				case "tenant":
					actual.TenantID = 2
				case "kb":
					actual.KnowledgeBaseID = "foreign"
				case "version":
					actual.Version++
				case "empty_refs":
					actual.SourceRefs = nil
				case "source_revoked":
					if err := tx.Exec("UPDATE knowledges SET enable_status='disabled' WHERE id='b'").Error; err != nil {
						return err
					}
				case "source_asset", "capture_source_asset":
					if err := tx.Exec(`INSERT INTO knowledge_asset_lifecycles(tenant_id,knowledge_id,state,version,updated_at)
 VALUES(1,'b','revoked',1,CURRENT_TIMESTAMP) ON CONFLICT(tenant_id,knowledge_id)
 DO UPDATE SET state='revoked',version=version+1,updated_at=CURRENT_TIMESTAMP`).Error; err != nil {
						return err
					}
				case "capture_missing_seal":
					if err := tx.Exec("DELETE FROM wiki_mcp_provenance WHERE page_id=?", page.ID).Error; err != nil {
						return err
					}
				case "operational":
					callback := "generation_metadata_control"
					if err := tx.Callback().Row().Before("gorm:row").Register(callback, func(db *gorm.DB) {
						if strings.Contains(db.Statement.SQL.String(), "wiki_mcp_provenance") {
							db.AddError(failure)
						}
					}); err != nil {
						return err
					}
					defer tx.Callback().Row().Remove(callback)
				}
				if mode == "capture_source_asset" || mode == "capture_missing_seal" {
					return capture.verify(page, nil)
				}
				if mode == "cancel" {
					requestCancel()
					return checkSettledGeneratedWikiMetadata(tx, page, owner)
				}
				if mode == "expired_owner" {
					if err := checkSettledGeneratedWikiMetadata(tx, page, owner); err != nil {
						return err
					}
				}
				if mode == "healthy" || mode == "replay" {
					if err := checkSettledGeneratedWikiMetadata(tx, page, owner); err != nil {
						return err
					}
					if mode == "healthy" {
						return nil
					}
					return checkSettledGeneratedWikiMetadata(tx, page, owner)
				}
				if mode == "nil_owner" || mode == "foreign_owner" || mode == "promoted_owner" || mode == "expired_owner" || mode == "pool" || mode == "cancel" || mode == "proof_cancel" || mode == "deadline" || mode == "empty_refs" || mode == "source_versions" || mode == "source_set" || mode == "proof_cancel_during_source" || mode == "parent_oversize_header" || mode == "operational_cancel" {
					return types.WithWikiAssetMetadataSnapshot(tx.Statement.Context, tx, func(scoped context.Context) error {
						return types.RunWikiMetadataInputProof(tx.WithContext(scoped), func(budget *gorm.DB) error {
							var native types.NativeWikiGenerationMetadataOwner = owner
							switch mode {
							case "nil_owner":
								native = nil
							case "foreign_owner":
								native = &foreignWikiGenerationMetadataOwner{}
							case "promoted_owner":
								native = &promotedWikiGenerationMetadataOwner{owner}
							case "pool":
								owner.active.Store(true)
								defer owner.active.Store(false)
								return owner.RevalidateWikiGenerationMetadata(db.WithContext(budget.Statement.Context), page, nil)
							case "parent_oversize_header":
								owner.active.Store(true)
								defer owner.active.Store(false)
								if err := owner.RevalidateWikiGenerationMetadata(budget, page, nil); err != nil {
									return err
								}
								var parent types.WikiPage
								if err := tx.Raw("SELECT * FROM wiki_pages WHERE id='generation-parent'").Scan(&parent).Error; err != nil {
									return err
								}
								if err := tx.Exec("UPDATE wiki_pages SET id=? WHERE id='generation-parent'", strings.Repeat("p", 256<<10)).Error; err != nil {
									return err
								}
								return owner.RevalidateWikiGenerationMetadata(budget, &parent, nil)
							case "empty_refs", "source_versions", "source_set":
								owner.active.Store(true)
								defer owner.active.Store(false)
								var versions map[string]string
								if mode == "source_versions" {
									versions = map[string]string{"b": strings.Repeat("f", 64)}
								}
								if mode == "source_set" {
									versions = map[string]string{"foreign": strings.Repeat("f", 64)}
								}
								return owner.RevalidateWikiGenerationMetadata(budget, &actual, versions)
							case "proof_cancel_during_source":
								owner.active.Store(true)
								defer owner.active.Store(false)
								proofCtx, cancel := context.WithCancel(budget.Statement.Context)
								defer cancel()
								callback := "generation_proof_cancel"
								if err := tx.Callback().Row().Before("gorm:row").Register(callback, func(db *gorm.DB) {
									if strings.Contains(db.Statement.SQL.String(), "FROM knowledges") {
										cancel()
									}
								}); err != nil {
									return err
								}
								defer tx.Callback().Row().Remove(callback)
								return owner.RevalidateWikiGenerationMetadata(budget.WithContext(proofCtx), page, nil)
							case "operational_cancel":
								owner.active.Store(true)
								defer owner.active.Store(false)
								proofCtx, cancel := context.WithCancel(budget.Statement.Context)
								defer cancel()
								callback := "generation_operational_cancel"
								if err := tx.Callback().Row().Before("gorm:row").Register(callback, func(db *gorm.DB) {
									if strings.Contains(db.Statement.SQL.String(), "wiki_mcp_provenance") {
										cancel()
										db.AddError(errors.Join(failure, context.Canceled))
									}
								}); err != nil {
									return err
								}
								defer tx.Callback().Row().Remove(callback)
								return owner.RevalidateWikiGenerationMetadata(budget.WithContext(proofCtx), page, nil)
							case "cancel", "proof_cancel", "deadline":
								owner.active.Store(true)
								defer owner.active.Store(false)
								var canceled context.Context
								var cancel context.CancelFunc
								if mode == "deadline" {
									canceled, cancel = context.WithDeadline(budget.Statement.Context, time.Now().Add(-time.Second))
								} else {
									canceled, cancel = context.WithCancel(budget.Statement.Context)
								}
								cancel()
								return owner.RevalidateWikiGenerationMetadata(budget.WithContext(canceled), page, nil)
							}
							return types.VerifyWikiGenerationMetadata(budget, capture.db, page, native)
						})
					}, access.WikiReadIdentity)
				}
				return checkSettledGeneratedWikiMetadata(tx, &actual, owner)
			})
			if mode == "healthy" {
				require.NoError(t, err)
			} else {
				require.Error(t, err, "a denied producer/receipt/parent must never attest")
			}
			if mode == "operational" || mode == "operational_cancel" {
				require.ErrorIs(t, err, failure)
			}
			if mode == "empty_refs" {
				require.ErrorIs(t, err, ErrWikiMCPUnverified)
			}
			if mode == "cancel" || mode == "proof_cancel" || mode == "proof_cancel_during_source" || mode == "operational_cancel" {
				require.ErrorIs(t, err, context.Canceled)
			}
			if mode == "deadline" {
				require.ErrorIs(t, err, context.DeadlineExceeded)
			}
			var original types.WikiPageRevision
			require.Error(t, db.WithContext(ctx).First(&original, "page_id=? AND version=1", page.ID).Error)
			require.Empty(t, original.Content)

		})
	}
}
