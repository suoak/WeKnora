package repository

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// Formal PG and the same established local CURRENT producer, real Trash and
// parsed reconstruction issuer as the SQLite owner controls. The unrelated
// managed Feishu browser Trash40001 repro remains completely unchanged.
func TestWikiGenerationMetadataPostgresOwnerControls(t *testing.T) {
	db, original, page := wikiGenerationMetadataFixtureBackend(t, true)
	healthy := t.Run("healthy", func(t *testing.T) {
		// Fixture preparation already requires actual successful fresh restart with
		// zero duplicate target; repeat the exact owner and final capture paths.
		require.NoError(t, db.WithContext(original).Transaction(func(tx *gorm.DB) error {
			_, proof, err := selectWikiGenerationInputs(tx, page.KnowledgeBaseID, page.TenantID)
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
			owner := newNativeWikiGenerationMetadataOwner(capture, page)
			if err := checkSettledGeneratedWikiMetadata(tx, page, owner); err != nil {
				return err
			}
			require.False(t, owner.active.Load())
			require.Nil(t, owner.capture)
			require.Nil(t, owner.pg.original)
			require.False(t, types.WikiVerifiedReadActive(original))
			require.False(t, types.LocalSourceContentRead(original))
			require.ErrorIs(t, types.CheckLegacySourceRead(tx, "b", page.KnowledgeBaseID), types.ErrLegacySourceRestricted, "proof cannot grant original source reads")
			if err := capture.verify(page, nil); err != nil {
				return err
			}
			return capture.finish()
		}))
	})
	if !healthy {
		t.Fatal("genuine PG issuance/restart/owner boundary must pass before negatives count")
	}
	for _, mode := range []string{"nil", "foreign", "promoted", "copied", "expired", "replay", "wrong_pool", "wrong_authority", "wrong_capture", "wrong_page", "missing_receipt", "corrupt_receipt", "source", "private", "source_lifecycle", "epoch", "incarnation", "parent_source", "parent_hold", "unresolved_hold", "operational", "cancel", "operational_cancel", "seal_growth"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(original)
			defer cancel()
			rollback := errors.New("rollback PG generation control")
			failure := errors.New("actual original PG generation source dependency")
			reached, grew, bounded := false, false, false
			sqlCalls, transported := 0, 0
			noSQL := mode == "nil" || mode == "foreign" || mode == "promoted" || mode == "copied" || mode == "expired" || mode == "replay" || mode == "wrong_pool" || mode == "wrong_authority" || mode == "wrong_capture" || mode == "wrong_page" || mode == "cancel"
			outer := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
				_, proof, err := selectWikiGenerationInputs(tx, page.KnowledgeBaseID, page.TenantID)
				if err != nil {
					return err
				}
				capture, err := newWikiSelectedCapture(tx, proof)
				if err != nil {
					return err
				}
				require.NoError(t, capture.enter())
				owner := newNativeWikiGenerationMetadataOwner(capture, page)
				actual := *page
				query := tx
				switch mode {
				case "copied":
					owner = &nativeWikiGenerationMetadataOwner{self: owner, pg: owner.pg, capture: owner.capture, root: owner.root}
				case "expired":
					owner.started.Store(true)
				case "replay":
					require.NoError(t, checkSettledGeneratedWikiMetadata(tx, page, owner))
				case "wrong_pool":
					query = db.WithContext(ctx)
				case "wrong_authority":
					query = tx.WithContext(types.WithExecutionTenant(ctx, 2))
				case "wrong_capture":
					other := *capture
					owner.capture = &other
				case "wrong_page":
					actual.Version++
				case "missing_receipt":
					require.NoError(t, tx.Exec("DELETE FROM task_pending_ops WHERE scope=?", types.WikiAssetMetadataAttestationScope).Error)
				case "corrupt_receipt":
					require.NoError(t, tx.Exec("UPDATE task_pending_ops SET payload='{}' WHERE scope=?", types.WikiAssetMetadataAttestationScope).Error)
				case "source":
					require.NoError(t, tx.Exec("UPDATE chunks SET content='ACTUAL_SOURCE_DRIFT' WHERE knowledge_id='b'").Error)
				case "private":
					// PrivateOwnerID is a hydrated model field, not a persisted KB
					// column. Exercise the actual migrated private-owner relation.
					require.NoError(t, tx.Exec("INSERT INTO feishu_private_kbs(kb_id,owner_id) VALUES(?,'owner')", page.KnowledgeBaseID).Error)
				case "source_lifecycle":
					require.NoError(t, tx.Exec(`INSERT INTO knowledge_asset_lifecycles(tenant_id,knowledge_id,state,version,updated_at)
 VALUES(1,'b','revoked',1,CURRENT_TIMESTAMP) ON CONFLICT(tenant_id,knowledge_id) DO UPDATE SET state='revoked',version=knowledge_asset_lifecycles.version+1`).Error)
				case "epoch":
					require.NoError(t, tx.Exec("UPDATE document_access_epochs SET generation=generation+1 WHERE knowledge_id='b'").Error)
				case "incarnation":
					require.NoError(t, tx.Exec("UPDATE document_access_epochs SET incarnation=? WHERE knowledge_id='b'", strings.Repeat("f", 32)).Error)
				case "parent_source":
					require.NoError(t, tx.Exec("UPDATE wiki_mcp_provenance SET source_versions='{}' WHERE page_id='generation-parent'").Error)
				case "parent_hold":
					require.NoError(t, tx.Exec(`INSERT INTO knowledge_asset_wiki_holds(tenant_id,page_id,page_version,trash_record_id,knowledge_id,created_at)
 SELECT tenant_id,'generation-parent',1,trash_record_id,knowledge_id,created_at FROM knowledge_asset_wiki_holds WHERE page_id=?`, page.ID).Error)
				case "unresolved_hold":
					require.NoError(t, tx.Exec("UPDATE knowledge_asset_wiki_holds SET resolved_at=NULL WHERE page_id=?", page.ID).Error)
				case "cancel":
					cancel()
				}
				const count = "test:pg_generation_control_count"
				if noSQL {
					require.NoError(t, tx.Callback().Row().Before("gorm:row").Register(count, func(*gorm.DB) { sqlCalls++ }))
					defer tx.Callback().Row().Remove(count)
					require.NoError(t, tx.Callback().Query().Before("gorm:query").Register(count, func(*gorm.DB) { sqlCalls++ }))
					defer tx.Callback().Query().Remove(count)
				}
				if mode == "operational" || mode == "operational_cancel" {
					const hook = "test:pg_generation_source_dependency"
					require.NoError(t, tx.Callback().Query().Before("gorm:query").Register(hook, func(q *gorm.DB) {
						if q.Statement.Table == "knowledges" {
							reached = true
							if mode == "operational_cancel" {
								cancel()
							}
							_ = q.AddError(failure)
						}
					}))
					defer tx.Callback().Query().Remove(hook)
				}
				if mode == "seal_growth" {
					const before = "test:pg_generation_seal_growth"
					const after = "test:pg_generation_seal_transport"
					require.NoError(t, tx.Callback().Query().Before("gorm:query").Register(before, func(q *gorm.DB) {
						if q.Statement.Table != "wiki_mcp_provenance" || grew {
							return
						}
						changed := tx.Exec("UPDATE wiki_mcp_provenance SET source_versions=repeat(' ',262145)||source_versions WHERE page_id=?", page.ID)
						require.NoError(t, changed.Error)
						require.EqualValues(t, 1, changed.RowsAffected)
						grew = true
					}))
					defer tx.Callback().Query().Remove(before)
					require.NoError(t, tx.Callback().Query().After("gorm:query").Register(after, func(q *gorm.DB) {
						if q.Statement.Table != "wiki_mcp_provenance" || !grew {
							return
						}
						if seal, ok := q.Statement.Dest.(*WikiMCPProvenance); ok {
							transported = len(seal.SourceVersions)
						}
						bounded = errors.Is(q.Error, gorm.ErrRecordNotFound) && q.RowsAffected == 0
					}))
					defer tx.Callback().Query().Remove(after)
				}
				var checkErr error
				switch mode {
				case "nil":
					checkErr = checkSettledGeneratedWikiMetadata(query, &actual, nil)
				case "foreign":
					checkErr = types.VerifyWikiGenerationMetadata(query, query, &actual, &foreignWikiGenerationMetadataOwner{})
				case "promoted":
					checkErr = types.VerifyWikiGenerationMetadata(query, query, &actual, &promotedWikiGenerationMetadataOwner{owner})
				default:
					checkErr = checkSettledGeneratedWikiMetadata(query, &actual, owner)
				}
				require.Error(t, checkErr)
				if noSQL {
					require.Zero(t, sqlCalls, "bad owner/pool/page/authority must refuse before SQL")
				}
				if mode == "cancel" || mode == "operational_cancel" {
					require.ErrorIs(t, checkErr, context.Canceled)
				}
				if mode == "operational" || mode == "operational_cancel" {
					require.True(t, reached)
					require.ErrorIs(t, checkErr, failure)
				}
				if mode == "private" {
					require.ErrorIs(t, checkErr, types.ErrPrivateKnowledgeBase)
				}
				if mode == "seal_growth" {
					require.True(t, grew)
					require.True(t, bounded)
					require.Zero(t, transported)
				}
				require.False(t, types.WikiVerifiedReadActive(ctx))
				require.False(t, types.LocalSourceContentRead(ctx))
				return rollback
			})
			require.ErrorIs(t, outer, rollback)
		})
	}
}
