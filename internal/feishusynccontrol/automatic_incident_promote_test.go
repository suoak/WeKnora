package feishusynccontrol

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/feishusafety"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/google/uuid"
	"github.com/hibiken/asynq"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// Full-series integration fixture: real SQL claim, staging and atomic Publish,
// native Redis/Asynq health, synthetic bytes/vector. This is not a remote Feishu
// ACL/model-quality test and must run only with owned test services.
func incidentPublishedHold(t *testing.T, handlers ...asynq.Handler) (automaticAuthorityFixture, *RecoveryManager,
	ed25519.PrivateKey, context.Context,
) {
	t.Helper()
	f, m, private, web := prepareIncidentLifecycleTest(t, handlers...)
	s := m.system
	ctx := context.Background()
	prior := feishusafety.Default()
	feishusafety.InstallDefault(m.controller.Guard) // Fixture boot wiring only, never production recovery.
	t.Cleanup(func() { feishusafety.InstallDefault(prior) })
	model := types.Model{
		ID: uuid.NewString(), TenantID: f.tenant.ID,
		Name: "synthetic-incident-vector", Type: types.ModelTypeEmbedding,
	}
	require.NoError(t, f.db.Create(&model).Error)
	var kb types.KnowledgeBase
	require.NoError(t, f.db.First(&kb, "id=?", f.source.KnowledgeBaseID).Error)
	require.NoError(t, f.db.Model(&kb).Update("embedding_model_id", model.ID).Error)
	require.NoError(t, f.db.First(&kb, "id=?", kb.ID).Error)
	index := "incident_hnsw3_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	require.NoError(t, f.db.Exec("CREATE INDEX "+index+" ON embeddings USING hnsw "+
		"((embedding::halfvec(3)) halfvec_cosine_ops) WHERE dimension=3").Error)
	t.Cleanup(func() { require.NoError(t, f.db.Exec("DROP INDEX IF EXISTS "+index).Error) })
	nativeAutomaticStable(t, s)
	plan, err := m.PlanIncidentAck(web, f.source.ID, f.owner.ID)
	require.NoError(t, err)
	digest, err := RecoveryDigest(plan)
	require.NoError(t, err)
	approval := incidentApprovalForTest(t, private, m, plan, "feishu_automatic_incident_ack_v1", digest)
	require.NoError(t, m.AcknowledgeIncident(web, plan, approval, f.owner.ID))
	step := func() {
		require.Eventually(t, func() bool { return m.controller.Step(ctx) == nil },
			5*time.Second, 100*time.Millisecond)
	}
	step()
	logs := repository.NewSyncLogRepository(f.db)
	executionRepo := logs.(interfaces.SyncExecutionRepository)
	log := &types.SyncLog{
		DataSourceID: f.source.ID, TenantID: f.tenant.ID,
		Trigger: "manual", Status: types.SyncLogStatusRunning, StartedAt: time.Now().UTC(),
	}
	admission := BindAutomaticSyncLogAdmission(web, f.source.ID, f.config, false)
	created, err := logs.CreateIfNoRunning(admission, log)
	require.NoError(t, err)
	require.True(t, created)
	step()
	work, handled, err := PrepareAutomaticSourceExecution(ctx, f.source.ID, log.ID, f.tenant.ID)
	require.NoError(t, err)
	require.True(t, handled)
	owner, claimed, err := executionRepo.ClaimExecution(work, f.source.ID, log.ID, f.tenant.ID)
	require.NoError(t, err)
	require.True(t, claimed)
	require.EqualValues(t, 1, owner.Generation)
	work = types.WithLegacyReceiptSet(types.WithSyncExecution(work, owner))
	work = feishusafety.WithRecoveryExecution(work, f.config, log.ID, owner.Generation)
	work, err = s.bindSource(work, f.source.ID, f.config)
	require.NoError(t, err)
	work = feishusafety.WithScope(work, f.source.ID)
	step()
	require.NoError(t, m.controller.Guard.Check(work))
	body := []byte("Synthetic incident canary publication; no enterprise document content.")
	original := filepath.Join(t.TempDir(), "synthetic-incident.md")
	require.NoError(t, os.WriteFile(original, body, 0o600))
	hash := sha256.Sum256(body)
	sourceHash := hex.EncodeToString(hash[:])
	store := repository.NewFeishuLegacyStore(f.db)
	stamp, err := store.ModelStamp(work, model.ID)
	require.NoError(t, err)
	item := &types.FetchedItem{
		ExternalID: "synthetic-incident-item", UpdatedAt: time.Now().UTC(),
		Content: body, FileName: "synthetic-incident.md",
	}
	resource, attempt, err := store.Begin(work, &f.source, item, sourceHash)
	require.NoError(t, err)
	metadata, err := json.Marshal(map[string]string{
		"datasource_id": f.source.ID, "external_id": item.ExternalID, "source_resource_id": "fixture-root",
	})
	require.NoError(t, err)
	chunk := &types.Chunk{
		ID: uuid.NewString(), TenantID: f.tenant.ID, KnowledgeBaseID: kb.ID,
		KnowledgeID: resource.KnowledgeID, Content: string(body), IsEnabled: true, IndexStatus: "ready",
		ChunkType: "text", RelationChunks: types.JSON(`[]`), IndirectRelationChunks: types.JSON(`[]`),
		Metadata: types.JSON(`{}`),
	}
	manifest := types.FeishuLegacyManifest{
		Knowledge: types.Knowledge{
			ID: resource.KnowledgeID, TenantID: f.tenant.ID,
			KnowledgeBaseID: kb.ID, Title: "Synthetic incident", Type: "file", Channel: "feishu",
			FileName: item.FileName, FileType: "md", FilePath: original, FileHash: sourceHash,
			Metadata: types.JSON(metadata),
		},
		Chunks: []*types.Chunk{chunk}, EmbeddingModelID: model.ID,
		KBConfigSHA256: repository.LegacyKBConfigHash(&kb), ModelStamp: stamp, Dimension: 3,
	}
	step()
	require.NoError(t, store.Prepare(work, &f.source, attempt, manifest, [][]float32{{1, 0, 0}}))
	step()
	publication := publishWithCanaryObservation(work, t, s, f.db, store, &f.source, attempt)
	require.EqualValues(t, 1, publication.Chunks)
	require.EqualValues(t, 1, publication.Vectors)
	types.AddLegacyReceipt(work, *publication)
	finished := time.Now().UTC()
	log.Status, log.FinishedAt = types.SyncLogStatusSuccess, &finished
	written, err := executionRepo.WriteExecution(work, owner, &f.source, log, true)
	require.NoError(t, err)
	require.True(t, written)
	state, raw, err := s.current(ctx)
	require.NoError(t, err)
	require.NoError(t, s.advanceCanary(ctx, state, raw))
	held, _, err := s.current(ctx)
	require.NoError(t, err)
	require.Equal(t, "blocked", held.Phase)
	require.NotEmpty(t, held.CanaryProofSHA256)
	require.Equal(t, "operator_canary_verified_hold", s.c.Client.Get(ctx, s.c.prefix+"trip").Val())
	require.Zero(t, s.c.Client.Exists(ctx, s.c.Guard.PermitKey()).Val())
	return f, m, private, web
}

func signScopedForTest(t *testing.T, m *RecoveryManager, private ed25519.PrivateKey,
	plan ScopedPromotePlan,
) AutomaticIncidentApproval {
	t.Helper()
	digest, err := RecoveryDigest(plan)
	require.NoError(t, err)
	return incidentApprovalForTest(t, private, m, plan.IncidentAckPlan,
		"feishu_automatic_scoped_promote_v1", digest)
}

func TestIncidentPromoteRealPublicationClearsCanaryAndUsesFreshMembership(t *testing.T) {
	f, m, private, web := incidentPublishedHold(t)
	require.NoError(t, m.controller.Client.Set(web, m.controller.prefix+"membership_revision", "808", 0).Err())
	nativeAutomaticStable(t, m.system)
	plan, err := m.PlanScopedPromote(web, f.source.ID, f.owner.ID)
	require.NoError(t, err)
	require.Equal(t, "808", plan.MembershipRevision)
	require.NoError(t, m.PromoteScopedService(web, plan, signScopedForTest(t, m, private, plan), f.owner.ID))
	state, _, err := m.system.current(context.Background())
	require.NoError(t, err)
	require.Equal(t, "scoped_normal", state.Phase)
	require.Equal(t, plan.Epoch, state.Epoch)
	require.Equal(t, plan.WorkerValue, state.WorkerValue)
	require.Equal(t, plan.MembershipRevision, state.MembershipRevision)
	require.Equal(t, plan.ConsumerServerID, state.ConsumerServerID)
	require.Empty(t, state.CanarySourceID)
	require.Empty(t, state.CanaryRunID)
	require.Zero(t, state.CanaryStartedMS)
	require.Empty(t, state.CanaryProofSHA256)
	require.Equal(t, []string{f.source.ID}, state.AllowedSourceIDs)
	require.Equal(t, scopedServiceMarker, m.controller.Client.Get(web, m.controller.prefix+"trip").Val())
}

func TestIncidentPromoteRejectsTamperNewHardEventAndChangedIdentity(t *testing.T) {
	for _, fault := range []string{"scope", "witness", "domain", "identity", "hard_event", "local_stop"} {
		t.Run(fault, func(t *testing.T) {
			f, m, private, web := incidentPublishedHold(t)
			plan, err := m.PlanScopedPromote(web, f.source.ID, f.owner.ID)
			require.NoError(t, err)
			switch fault {
			case "scope":
				plan.AllowedSourceIDs = []string{uuid.NewString()}
			case "witness":
				plan.CanaryWitnessSHA256 = strings.Repeat("0", 64)
			case "identity":
				require.NoError(
					t, m.controller.Client.Set(web, m.controller.prefix+"membership_revision", "909", 0).Err(),
				)
				nativeAutomaticStable(t, m.system)
			case "hard_event":
				require.NoError(t, m.controller.Client.XAdd(web, &redis.XAddArgs{
					Stream: m.controller.prefix + "control_audit",
					Values: map[string]any{"event": "feishu_safety_stop", "reason": "new_hard_failure"},
				}).Err())
			case "local_stop":
				m.controller.Guard.CloseLocal()
			}
			approval := signScopedForTest(t, m, private, plan)
			if fault == "domain" {
				approval.Domain = "feishu_automatic_incident_ack_v1"
			}
			require.Error(t, m.PromoteScopedService(web, plan, approval, f.owner.ID))
			require.Equal(t, "operator_canary_verified_hold",
				m.controller.Client.Get(web, m.controller.prefix+"trip").Val())
			require.Zero(t, m.controller.Client.Exists(web, m.controller.Guard.PermitKey()).Val())
		})
	}
}

func TestIncidentPromoteBothSplitFailuresRequireExactLookupOrFreshPlan(t *testing.T) {
	for _, failure := range []string{"before_redis", "sql_ack"} {
		t.Run(failure, func(t *testing.T) {
			f, m, private, web := incidentPublishedHold(t)
			plan, err := m.PlanScopedPromote(web, f.source.ID, f.owner.ID)
			require.NoError(t, err)
			approval := signScopedForTest(t, m, private, plan)
			if failure == "before_redis" {
				hook := &failOneIncidentCASHook{}
				hook.fail.Store(true)
				m.controller.Client.(*redis.Client).AddHook(hook)
			} else {
				var once atomic.Bool
				once.Store(true)
				const callback = "test:fail_scoped_active_ack"
				require.NoError(t, f.db.Callback().Update().Before("gorm:update").Register(callback, func(tx *gorm.DB) {
					if values, ok := tx.Statement.Dest.(map[string]interface{}); ok {
						if raw, ok := values["value"].(types.JSON); ok &&
							strings.Contains(string(raw), `"phase":"active"`) &&
							strings.Contains(string(raw), `"incident_operation":"scoped_promote"`) &&
							once.CompareAndSwap(true, false) {
							_ = tx.AddError(errors.New("controlled scoped SQL ack failure"))
						}
					}
				}))
				t.Cleanup(func() { require.NoError(t, f.db.Callback().Update().Remove(callback)) })
			}
			require.Error(t, m.PromoteScopedService(web, plan, approval, f.owner.ID))
			receipt, err := readSystemReceipt(web, f.db)
			require.NoError(t, err)
			require.Equal(t, "prepared", receipt.Phase)
			if failure == "before_redis" {
				nativeAutomaticStable(t, m.system)
				next, err := m.PlanScopedPromote(web, f.source.ID, f.owner.ID)
				require.NoError(t, err)
				require.Equal(t, receipt.Epoch, next.SupersededPreparedEpoch)
				require.NoError(t, m.PromoteScopedService(web, next,
					signScopedForTest(t, m, private, next), f.owner.ID))
			} else {
				nativeAutomaticStable(t, m.system)
				_ = m.controller.Step(context.Background())
				active, err := readSystemReceipt(web, f.db)
				require.NoError(t, err)
				require.Equal(t, "active", active.Phase)
				require.Equal(t, receipt.Epoch, active.Epoch)
			}
		})
	}
}
