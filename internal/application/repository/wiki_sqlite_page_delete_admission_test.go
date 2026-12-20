package repository

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func wikiDeleteFixtureWeb() context.Context {
	ctx := types.WithCaller(context.Background(), types.Caller{TenantID: 1, UserID: "owner", Role: types.TenantRoleViewer})
	ctx = types.WithPrincipal(ctx, types.Principal{Type: types.PrincipalWebUser, ID: "owner"})
	return types.WithLocalSourceContentRead(types.WithLegacyReadScope(types.WithExecutionTenant(ctx, 1)))
}

func TestWikiSQLiteDeleteGenuineAdmissionAndRollback(t *testing.T) {
	for _, mode := range []string{"healthy", "missing_receipt", "corrupt_receipt", "hold", "source", "epoch", "incarnation", "wrongcaller", "conflict", "etag", "history", "manual", "cancel", "callback_error", "callback_error_cancel", "final_cancel", "final_operational", "final_fence_operational", "final_epoch", "final_incarnation", "final_missing_epoch", "final_source", "final_source_same_epoch", "final_source_revoked", "final_tenant", "final_kb", "inherited_output"} {
		t.Run(mode, func(t *testing.T) {
			db, _, page := wikiGenerationMetadataFixture(t)
			t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION", "false")
			t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION_KBS", "")
			ctx, cancel := context.WithCancel(wikiDeleteFixtureWeb())
			defer cancel()
			expected := *page
			failure := errors.New("delete callback operational failure")
			if mode == "final_tenant" || mode == "final_kb" {
				require.NoError(t, db.Exec("INSERT INTO tenants(id,name,business) VALUES(2,'foreign-negative','synthetic')").Error)
				require.NoError(t, db.Exec("INSERT INTO knowledge_bases(id,name,tenant_id,embedding_model_id,summary_model_id,type) VALUES('foreign-kb','foreign-negative',2,'synthetic','synthetic','document')").Error)
			}
			var originalEpoch int64
			require.NoError(t, db.Raw("SELECT generation FROM document_access_epochs WHERE knowledge_id='b'").Scan(&originalEpoch).Error)
			mutate := func(tx *gorm.DB, kind string) {
				t.Helper()
				switch kind {
				case "missing_receipt":
					require.NoError(t, tx.Exec("DELETE FROM task_pending_ops WHERE scope=?", types.WikiAssetMetadataAttestationScope).Error)
				case "corrupt_receipt":
					require.NoError(t, tx.Exec("UPDATE task_pending_ops SET payload='{}' WHERE scope=?", types.WikiAssetMetadataAttestationScope).Error)
				case "hold":
					require.NoError(t, tx.Exec("UPDATE knowledge_asset_wiki_holds SET resolved_at=NULL WHERE page_id=?", page.ID).Error)
				case "source", "source_same_epoch":
					require.NoError(t, tx.Exec("UPDATE chunks SET content='DRIFTED_B_BYTES' WHERE knowledge_id='b'").Error)
					if kind == "source_same_epoch" {
						require.NoError(t, tx.Exec("UPDATE document_access_epochs SET generation=? WHERE knowledge_id='b'", originalEpoch).Error)
					}
				case "epoch":
					require.NoError(t, tx.Exec("UPDATE document_access_epochs SET generation=generation+1 WHERE knowledge_id='b'").Error)
				case "incarnation":
					require.NoError(t, tx.Exec("UPDATE document_access_epochs SET incarnation=? WHERE knowledge_id='b'", strings.Repeat("f", 32)).Error)
				case "missing_epoch":
					require.NoError(t, tx.Exec("DELETE FROM document_access_epochs WHERE knowledge_id='b'").Error)
				case "source_revoked":
					require.NoError(t, tx.Exec("UPDATE knowledges SET enable_status='disabled' WHERE id='b'").Error)
				case "tenant":
					require.NoError(t, tx.Exec("UPDATE knowledges SET tenant_id=2 WHERE id='b'").Error)
				case "kb":
					require.NoError(t, tx.Exec("UPDATE knowledges SET knowledge_base_id='foreign-kb' WHERE id='b'").Error)
				}
			}
			switch mode {
			case "wrongcaller":
				ctx = types.WithCaller(ctx, types.Caller{TenantID: 2, UserID: "foreign", Role: types.TenantRoleViewer})
			case "conflict":
				expected.Version++
			case "etag":
				expected.Content += "STALE"
			case "history":
				// Existing retained history is immutable. Add adversarial authored
				// evidence rather than rewriting a protected historical row.
				require.NoError(t, db.Create(&types.WikiPageRevision{ID: "authored-delete-control", PageID: page.ID, TenantID: page.TenantID,
					KnowledgeBaseID: page.KnowledgeBaseID, Slug: page.Slug, Version: 99, EditSource: types.WikiEditSourceUser,
					EditorID: "owner", Content: "AUTHORED_CONTROL"}).Error)
			case "manual":
				require.NoError(t, db.Exec("UPDATE wiki_pages SET last_edit_source=?,last_editor_id='owner' WHERE id=?", types.WikiEditSourceUser, page.ID).Error)
			case "cancel":
				cancel()
			case "inherited_output":
				require.NoError(t, types.CheckAssetDocumentRead(db.WithContext(ctx), "b", page.KnowledgeBaseID))
				_, err := NewWikiPageRepository(db).GetBySlug(ctx, page.KnowledgeBaseID, page.Slug)
				require.NoError(t, err)
			default:
				if !strings.HasPrefix(mode, "final_") {
					mutate(db, mode)
				}
			}
			called := 0
			fenceQueries := 0
			err := WithRegenerableWikiPageDelete(ctx, NewWikiPageRepository(db), &expected, func(pages interfaces.WikiPageRepository) error {
				called++
				tx := pages.(*wikiPageRepository).db
				require.Equal(t, ctx, tx.Statement.Context, "removal keeps the exact original caller ledger")
				require.Nil(t, tx.Statement.Context.Value(wikiSQLiteSnapshotKey{}))
				require.False(t, WikiInteractiveReadActive(tx.Statement.Context))
				require.False(t, types.WikiVerifiedReadActive(tx.Statement.Context))
				require.NoError(t, types.CheckWikiOrdinaryReadContext(tx.Statement.Context))
				if err := pages.Delete(ctx, page.KnowledgeBaseID, page.Slug); err != nil {
					return err
				}
				if mode == "callback_error" {
					return failure
				}
				if mode == "callback_error_cancel" {
					cancel()
					return failure
				}
				if mode == "final_cancel" {
					cancel()
				}
				if mode == "final_operational" {
					return tx.AddError(failure)
				}
				if mode == "final_fence_operational" {
					const key = "test:delete_final_epoch_operational"
					require.NoError(t, tx.Callback().Row().Before("gorm:row").Register(key, func(q *gorm.DB) {
						if strings.Contains(q.Statement.SQL.String(), "JOIN document_access_epochs") {
							fenceQueries++
							_ = q.AddError(failure)
						}
					}))
					t.Cleanup(func() { require.NoError(t, tx.Callback().Row().Remove(key)) })
				}
				if strings.HasPrefix(mode, "final_") {
					mutate(tx, strings.TrimPrefix(mode, "final_"))
				}
				return nil
			})
			if mode == "healthy" || mode == "inherited_output" {
				require.NoError(t, err)
				require.Equal(t, 1, called)
			} else {
				require.Error(t, err)
				if strings.HasPrefix(mode, "final_") || strings.HasPrefix(mode, "callback_error") {
					require.Equal(t, 1, called)
				} else {
					require.Zero(t, called)
				}
				if mode == "cancel" || mode == "final_cancel" || mode == "callback_error_cancel" {
					require.ErrorIs(t, err, context.Canceled)
				}
				if strings.HasPrefix(mode, "callback_error") || mode == "final_operational" || mode == "final_fence_operational" {
					require.ErrorIs(t, err, failure)
				}
				if mode == "final_fence_operational" {
					require.Positive(t, fenceQueries)
				}
				if mode == "conflict" || mode == "etag" {
					require.ErrorIs(t, err, ErrWikiPageConflict)
				}
			}
			var live int64
			// Persistence metadata only: ordinary ORM correctly hides affected
			// rows and cannot establish whether a rejected mutation rolled back.
			require.NoError(t, db.Raw("SELECT count(*) FROM wiki_pages WHERE id=? AND deleted_at IS NULL", page.ID).Scan(&live).Error)
			if mode == "healthy" || mode == "inherited_output" {
				require.Zero(t, live)
			} else {
				require.EqualValues(t, 1, live, "all denied mutations must rollback")
			}
			if strings.HasPrefix(mode, "final_") {
				var epoch int64
				require.NoError(t, db.Raw("SELECT generation FROM document_access_epochs WHERE knowledge_id='b'").Scan(&epoch).Error)
				require.Equal(t, originalEpoch, epoch, "callback source/epoch mutations must rollback too")
			}
			if mode == "inherited_output" {
				// SQLite's owner finishes its receipt/epoch proof in the read
				// operation. Preserve the actual original asset/source observation;
				// do not fabricate a persistent metadata epoch observer.
				require.NoError(t, types.CheckLegacyReadScope(db.WithContext(ctx)))
				require.NoError(t, db.Exec("UPDATE knowledges SET deleted_at=CURRENT_TIMESTAMP WHERE id='b'").Error)
				require.ErrorIs(t, types.CheckAssetObservedVersions(db.WithContext(ctx)), types.ErrAssetTaskSuperseded)
				require.ErrorIs(t, types.CheckLegacyReadScope(db.WithContext(ctx)), types.ErrAssetTaskSuperseded)
				require.NoError(t, types.CheckLegacyReadScope(db.WithContext(wikiDeleteFixtureWeb())))
			}
		})
	}
}

func TestWikiSQLiteDeleteGenuineStagedEpochBinding(t *testing.T) {
	for _, mode := range []string{"healthy", "versions", "epochs", "nil", "extra", "wrongpool", "wrongcaller", "expired", "cancel", "operational"} {
		t.Run(mode, func(t *testing.T) {
			db, _, page := wikiGenerationMetadataFixture(t)
			ctx := WithWikiInteractiveRead(wikiDeleteFixtureWeb())
			reached := 0
			var observed error
			var retained *gorm.DB
			var versions map[string]string
			var epochs map[string][4]string
			failure := errors.New("staged epoch operational dependency")
			err := WithWikiInteractiveSnapshot(ctx, NewWikiPageRepository(db), func(scoped context.Context, _ interfaces.WikiPageRepository, tx *gorm.DB) error {
				ordinary := func(work *gorm.DB, current *types.WikiPage) error {
					if err := verifyWikiMetadataSelectionSource(work, current); err != nil {
						return err
					}
					if current.ID != page.ID {
						return nil
					}
					reached++
					_, versions0, err := readWikiMetadataSeal(work, work, current)
					if err != nil {
						return err
					}
					epochs0, err := wikiAssetMetadataEpochs(work, current, versions0)
					if err != nil {
						return err
					}
					versions, epochs = versions0, epochs0
					view := work
					switch mode {
					case "versions":
						versions["b"] = strings.Repeat("f", 64)
					case "epochs":
						epoch := epochs["b"]
						epoch[2] = "999"
						epochs["b"] = epoch
					case "nil":
						versions = nil
					case "extra":
						versions["extra"] = strings.Repeat("f", 64)
						epochs["extra"] = epochs["b"]
					case "wrongpool":
						view = db.WithContext(work.Statement.Context)
					case "wrongcaller":
						view = work.WithContext(types.WithCaller(work.Statement.Context, types.Caller{TenantID: 2, UserID: "foreign", Role: types.TenantRoleViewer}))
					case "expired":
						retained = work
					case "cancel":
						canceled, cancel := context.WithCancel(work.Statement.Context)
						cancel()
						view = work.WithContext(canceled)
					case "operational":
						const key = "test:stage_binding_operational"
						require.NoError(t, db.Callback().Row().Before("gorm:row").Register(key, func(q *gorm.DB) { _ = q.AddError(failure) }))
						defer db.Callback().Row().Remove(key)
					}
					observed = types.CheckWikiMetadataStagedSourceEpochs(view, current, versions, epochs)
					return observed
				}
				prepared, err := types.PrepareWikiAssetMetadataRead(tx.WithContext(types.WithWikiMetadataWriteRead(scoped)).Model(&types.WikiPage{}).Where("id=? AND tenant_id=? AND knowledge_base_id=?", page.ID, page.TenantID, page.KnowledgeBaseID), "wiki_pages", ordinary, ordinary)
				if err != nil {
					return err
				}
				var current types.WikiPage
				return prepared.Take(&current).Error
			})
			require.Positive(t, reached, "real issuer and actual affected stage must be reached")
			if mode == "healthy" || mode == "expired" {
				require.NoError(t, err)
				require.NoError(t, observed)
			} else {
				require.Error(t, observed)
				require.Error(t, err)
			}
			if mode == "expired" {
				require.Error(t, types.CheckWikiMetadataStagedSourceEpochs(retained, page, versions, epochs))
			}
			if mode == "cancel" {
				require.ErrorIs(t, observed, context.Canceled)
			}
			if mode == "operational" {
				require.ErrorIs(t, observed, failure)
				require.ErrorIs(t, err, failure)
			}
		})
	}
}
