package repository

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// Backend-specific real managed publication test. This exercises bounded
// channel transport and actual ORIGINAL PG source proof at both edges, not
// the SQLite-only owner constructor, a new verified guard, or a final bridge.
func TestWikiOriginalManagedChannelTuplePostgres(t *testing.T) {
	for _, mode := range []string{"current", "duplicate_current_generation", "genuine_republish", "config_drift"} {
		t.Run(mode, func(t *testing.T) {
			f := wikiNativeManagedPublicationPG(t)
			ctx := types.WithCaller(context.Background(), types.Caller{TenantID: f.tenant, UserID: "native-channel-reader", Role: types.TenantRoleViewer})
			ctx = types.WithExecutionTenant(types.WithPrincipal(ctx, types.Principal{Type: types.PrincipalWebUser, ID: "native-channel-reader"}), f.tenant)
			ctx = types.WithAssetReadScope(ctx)
			var ds types.DataSource
			require.NoError(t, f.db.Where("id=? AND tenant_id=? AND knowledge_base_id=?", f.source, f.tenant, f.kb).Take(&ds).Error)
			var syncLog types.SyncLog
			require.NoError(t, f.db.Where("data_source_id=? AND tenant_id=?", f.source, f.tenant).Take(&syncLog).Error)
			var active types.FeishuLegacyAttempt
			require.NoError(t, f.db.Where("id=? AND resource_id=?", f.resource.ActiveAttempt, f.resource.ID).Take(&active).Error)
			require.Equal(t, "published", active.Status)
			var seal WikiMCPProvenance
			require.NoError(t, f.db.Where("page_id=?", f.root.ID).Take(&seal).Error)
			var sources map[string]string
			require.NoError(t, json.Unmarshal([]byte(seal.SourceVersions), &sources))
			require.Len(t, sources, 1)
			require.NotEmpty(t, sources[f.resource.KnowledgeID])
			verify := func(tx *gorm.DB) (*wikiGenerationProof, error) {
				if err := types.CheckLegacySourceRead(tx, f.resource.KnowledgeID, f.kb); err != nil {
					return nil, err
				}
				proof, err := wikiPageReadProof(tx, f.kb, f.root)
				if err != nil {
					return nil, err
				}
				return proof, verifyWikiSourceProof(tx, f.root, proof, true, map[string]bool{f.resource.KnowledgeID: true})
			}
			require.NoError(t, f.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
				beforeProof, err := verify(tx)
				if err != nil {
					return err
				}
				// The transport-only PG comparison uses its fixed 16MiB counter.
				// It does not fabricate the SQLite metadata/snapshot owner. Actual
				// private SQLite observations additionally charge their real owner.
				transport := &wikiNativeChannelTransport{}
				before, err := transport.bindings(tx, f.tenant, f.kb, sources)
				if err != nil {
					return err
				}
				switch mode {
				case "duplicate_current_generation", "genuine_republish":
					updated, err := time.Parse(time.RFC3339Nano, f.resource.SourceRevision)
					if err != nil {
						return err
					}
					publishCtx := types.WithSyncExecution(context.Background(), types.SyncExecution{
						DataSourceID: ds.ID, SyncLogID: syncLog.ID, TenantID: f.tenant, Generation: syncLog.ExecutionGeneration,
					})
					// Never assign active_attempt: Begin/Prepare/Publish own all
					// positive publication state and the genuine new attempt ID.
					sourceHash := active.SourceHash
					var manifest types.FeishuLegacyManifest
					if mode == "genuine_republish" {
						require.NoError(t, json.Unmarshal(active.Manifest, &manifest))
						manifest.Knowledge.FileHash += " republished-current-bytes"
						for _, chunk := range manifest.Chunks {
							previousID := chunk.ID
							chunk.ID = uuid.NewString()
							chunk.Content += " republished-current-bytes"
							if header, ok := manifest.ChunkHeaders[previousID]; ok {
								delete(manifest.ChunkHeaders, previousID)
								manifest.ChunkHeaders[chunk.ID] = header
							}
						}
						sum := sha256.Sum256([]byte(manifest.Knowledge.FileHash))
						sourceHash = hex.EncodeToString(sum[:])
						manifest.Knowledge.FileHash = sourceHash
					}
					next, attempt, err := NewFeishuLegacyStore(f.db).Begin(publishCtx, &ds, &types.FetchedItem{
						ExternalID: f.resource.ExternalID, UpdatedAt: updated.Add(time.Second),
					}, sourceHash)
					if err != nil {
						return err
					}
					if mode == "genuine_republish" {
						require.NotEqual(t, active.ID, attempt.ID)
						store := NewFeishuLegacyStore(f.db)
						require.Len(t, manifest.Knowledge.FileHash, 64, "knowledges.file_hash is VARCHAR(64); supply the republished source digest")
						require.NoError(t, store.Prepare(publishCtx, &ds, attempt, manifest, [][]float32{{1, 0, 0}}))
						receipt, err := store.Publish(publishCtx, &ds, attempt)
						if err != nil {
							return err
						}
						require.Equal(t, attempt.ID, receipt.AttemptID)
						require.NoError(t, f.db.Where("id=?", next.ID).Take(next).Error)
						require.Equal(t, attempt.ID, next.ActiveAttempt)
					} else {
						// Duplicate active bytes may advance just the resource
						// watermark while source/content/epoch stamps stay equal.
						require.Equal(t, active.ID, attempt.ID)
						require.Equal(t, active.ID, next.ActiveAttempt)
					}
					require.NotEqual(t, f.resource.SourceRevision, next.SourceRevision)
				case "config_drift":
					// Adversarial configuration drift only, not a new positive
					// publication or substituted authority protocol.
					if err := tx.Exec("UPDATE data_sources SET config=? WHERE id=? AND tenant_id=? AND knowledge_base_id=?", `{"binding_drift":true}`, ds.ID, f.tenant, f.kb).Error; err != nil {
						return err
					}
				}
				afterProof, err := verify(tx)
				if mode == "genuine_republish" {
					require.ErrorIs(t, err, ErrWikiMCPUnverified, "real new source bytes must invalidate the old page seal")
				} else {
					if err != nil {
						return err
					}
					require.Equal(t, beforeProof.Sources, afterProof.Sources)
					require.Equal(t, beforeProof.Epochs, afterProof.Epochs)
					require.Equal(t, beforeProof.InputStamps, afterProof.InputStamps,
						"the missing channel tuple must detect drift even when existing source proof stamps stay equal")
				}
				after, err := transport.bindings(tx, f.tenant, f.kb, sources)
				if err != nil {
					return err
				}
				if mode == "current" {
					require.Equal(t, before, after)
				} else {
					require.NotEqual(t, before, after)
				}
				require.Positive(t, transport.charged)
				return nil
			}))
		})
	}
}
