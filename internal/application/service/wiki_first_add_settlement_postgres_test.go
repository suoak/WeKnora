package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/common/redislock"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// This is the successful-Reduce branch missing from the retained-Reduce test:
// original content/result are fully persisted, but publication has not completed.
func seedFirstAddPublicationDraft(t *testing.T, f *abortProgressFixture) types.TaskPendingOp {
	t.Helper()
	op := f.enqueue("abort-next")
	p, remove := f.publicationFault(errors.New("synthetic publication unavailable"), false)
	require.NoError(t, f.db.Exec(`CREATE FUNCTION reject_first_add_handoff() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN IF NEW.task_type='wiki:finalize' THEN RAISE EXCEPTION 'synthetic first-add handoff unavailable';
 END IF; RETURN NEW; END $$;
 CREATE TRIGGER reject_first_add_handoff BEFORE INSERT OR UPDATE ON task_pending_ops
 FOR EACH ROW EXECUTE FUNCTION reject_first_add_handoff()`).Error)
	require.ErrorContains(t, f.run(), "synthetic first-add handoff unavailable")
	require.NoError(t, f.db.Exec("DROP TRIGGER reject_first_add_handoff ON task_pending_ops").Error)
	remove()
	require.EqualValues(t, 1, p.hits.Load())
	f.assertRetained(op, 0)
	require.Positive(t, f.healthyRequests.Load())
	require.Zero(t, f.paidRequests.Load())
	return op
}

func firstAddPublicationCycle(t *testing.T, baseline bool) {
	t.Helper()
	f := newAbortProgressFixture(t)
	op := seedFirstAddPublicationDraft(t, f)
	next := f.enqueue("abort-later")
	before := f.healthyRequests.Load()
	var receiptBefore string
	require.NoError(t, f.db.Raw(`SELECT md5(string_agg(checkpoint_key||':'||COALESCE(result_sha256,''),','
 ORDER BY checkpoint_key)) FROM wiki_generation_checkpoints
 WHERE page_slug='concept/healthy-progress' AND state='persisted'`).Scan(&receiptBefore).Error)
	require.NotEmpty(t, receiptBefore)
	p, remove := f.publicationFault(nil, true)
	err := f.run()
	if baseline {
		var ownership *wikiOwnershipReadError
		require.ErrorAs(t, err, &ownership)
		require.ErrorIs(t, ownership.Cause(), context.DeadlineExceeded)
		require.Contains(t, f.logs.text(), fmt.Sprintf("stage=first_add_postprocess operation_id=%d ", op.ID))
		f.assertRetained(op, 0)
	} else {
		require.NoError(t, err, "expired publication must settle the original retained source")
		f.assertRetained(op, 1)
	}
	require.EqualValues(t, 1, p.hits.Load(), "exercise actual publication FOR UPDATE, not a synthetic ownership error")
	require.True(t, p.timedOut)
	require.GreaterOrEqual(t, p.remaining, 32*time.Second-time.Second)
	require.True(t, p.state.hasFailure())
	f.assertRetained(next, 0)
	require.Equal(
		t,
		before,
		f.healthyRequests.Load(),
		"already persisted paid page output must not invoke the model again",
	)
	require.Zero(t, f.paidRequests.Load(), "the missing historical paid request is never sent")
	var receiptAfter string
	require.NoError(t, f.db.Raw(`SELECT md5(string_agg(checkpoint_key||':'||COALESCE(result_sha256,''),','
 ORDER BY checkpoint_key)) FROM wiki_generation_checkpoints
 WHERE page_slug='concept/healthy-progress' AND state='persisted'`).Scan(&receiptAfter).Error)
	require.Equal(t, receiptBefore, receiptAfter)
	if baseline {
		return
	}
	remove()
	require.NoError(t, f.run())
	var doc types.Knowledge
	require.NoError(t, f.db.First(&doc, "id='abort-later'").Error)
	require.Equal(t, types.ParseStatusCompleted, doc.ParseStatus)
	require.Zero(t, doc.PendingSubtasksCount)
	require.NoError(t, f.svc.ProcessWikiFinalize(f.ctx, asynq.NewTask(types.TypeWikiFinalize, f.payload)))
	lane, err := f.svc.pendingRepo.PendingCount(f.ctx, wikiFinalizeTaskType, wikiTaskScope, "public-two")
	require.NoError(t, err)
	require.Zero(t, lane)
	page, err := f.svc.wikiService.GetPageBySlug(f.ctx, "public-two", "concept/healthy-later")
	require.NoError(t, err)
	require.Contains(t, []string(page.SourceRefs), "abort-later")
	require.Contains(t, []string(page.InLinks), "summary/abort-later")
	summary, err := f.svc.wikiService.GetPageBySlug(f.ctx, "public-two", "summary/abort-later")
	require.NoError(t, err)
	require.Contains(t, []string(summary.OutLinks), page.Slug)
	var seals int64
	require.NoError(t, f.db.Model(&repository.WikiMCPProvenance{}).Where("page_id=?", page.ID).Count(&seals).Error)
	require.EqualValues(t, 1, seals)
	hits, err := f.svc.wikiService.SearchPages(f.ctx, "public-two", "Healthy Later", 10)
	require.NoError(t, err)
	found := false
	for _, hit := range hits {
		found = found || hit.ID == page.ID
	}
	require.True(t, found)
	f.assertRetained(op, 1)
}

func TestWikiFirstAddPublicationBaselinePostgres(t *testing.T) {
	if os.Getenv("WIKI_FIRST_ADD_PINNED_BASELINE") != "1" {
		t.Skip("requires explicit 6993 production file")
	}
	firstAddPublicationCycle(t, true)
}

func TestWikiFirstAddPublicationProgressPostgres(t *testing.T) {
	firstAddPublicationCycle(t, false)
}

func TestWikiFirstAddSettlementFencesPostgres(t *testing.T) {
	for _, scenario := range []string{
		"source_epoch", "source_disabled", "source_revoked", "claim_changed", "lease_lost",
	} {
		t.Run(scenario, func(t *testing.T) {
			f := newAbortProgressFixture(t)
			_, guardErr := types.EnableAssetLifecycleGuards(f.db)
			require.NoError(t, guardErr)
			op := f.enqueue("abort-next")
			_, _ = f.publicationFault(errors.New("synthetic publication unavailable"), false)
			const callback = "test:first_add_settlement_fence"
			var once sync.Once
			mutated := false
			const alien = "synthetic-replacement-owner"
			require.NoError(t, f.db.Callback().Query().Before("gorm:query").Register(callback, func(tx *gorm.DB) {
				state, post := tx.Statement.Context.Value(wikiPostErrorsKey{}).(*wikiPostErrors)
				if !post || !state.hasFailure() || tx.Statement.Table != "knowledges" {
					return
				}
				once.Do(func() {
					mutated = true
					switch scenario {
					case "source_epoch":
						require.NoError(
							t,
							f.db.Exec(
								"UPDATE chunks SET content='new fenced source input' WHERE knowledge_id='abort-next'",
							).Error,
						)
					case "source_disabled":
						require.NoError(
							t,
							f.db.Exec("UPDATE knowledges SET enable_status='disabled' WHERE id='abort-next'").Error,
						)
					case "source_revoked":
						require.NoError(t, f.db.Exec(`INSERT INTO knowledge_asset_lifecycles
      (tenant_id,knowledge_id,state,version,updated_at) VALUES(1,'abort-next','revoked',1,CURRENT_TIMESTAMP)`).Error)
					case "claim_changed":
						require.NoError(
							t,
							f.db.Exec(
								"UPDATE task_pending_ops SET claimed_at=claimed_at+INTERVAL '1 second' WHERE id=?",
								op.ID,
							).Error,
						)
					case "lease_lost":
						require.NoError(
							t,
							f.svc.redisClient.Set(
								context.Background(), "wiki:proof:generation:public-two", alien, time.Minute,
							).Err(),
						)
					}
				})
			}))
			t.Cleanup(func() {
				require.NoError(t, f.db.Callback().Query().Remove(callback))
				if scenario == "lease_lost" {
					require.NoError(
						t,
						f.svc.redisClient.Eval(context.Background(), `if redis.call('GET',KEYS[1])==ARGV[1] then
 return redis.call('DEL',KEYS[1]) end return 0`,
							[]string{"wiki:proof:generation:public-two"}, alien).
							Err(),
					)
				}
			})
			err := f.run()
			require.Error(t, err, "changed source/claim/lease must not be treated as a publication retry")
			require.True(t, mutated)
			if scenario == "claim_changed" {
				require.ErrorIs(t, err, types.ErrWikiClaimChanged)
			} else {
				var ownership *wikiOwnershipReadError
				require.ErrorAs(t, err, &ownership, "fail at the actual guarded ownership phase")
				if scenario == "lease_lost" {
					require.ErrorIs(t, ownership.Cause(), redislock.ErrLockOwnershipLost)
				}
				if scenario == "source_epoch" {
					require.ErrorIs(t, ownership.Cause(), repository.ErrWikiMCPInputsChanged)
				}
			}
			var saved types.TaskPendingOp
			require.NoError(t, f.db.First(&saved, op.ID).Error)
			require.Zero(t, saved.FailCount)
			require.JSONEq(t, string(op.Payload), string(saved.Payload))
			if scenario == "claim_changed" {
				require.NotNil(t, saved.ClaimedAt, "never release another claimant")
			} else {
				require.Nil(t, saved.ClaimedAt)
			}
			sqlDB, sqlErr := f.db.DB()
			require.NoError(t, sqlErr)
			var status string
			var pending int
			require.NoError(
				t,
				sqlDB.QueryRowContext(context.Background(),
					"SELECT parse_status,pending_subtasks_count FROM knowledges WHERE id='abort-next'",
				).
					Scan(&status, &pending),
			)
			require.Equal(t, types.ParseStatusFinalizing, status)
			require.Equal(t, 1, pending)
			require.Zero(t, f.paidRequests.Load())
		})
	}
}
