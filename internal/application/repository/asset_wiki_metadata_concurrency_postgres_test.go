package repository_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/assetlifecycle/recycle"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type wikiMetadataConcurrencyActor struct{}

// Genuine fresh receipt and normal lifecycle paths contend on real authority
// locks. pg_locks proves both operations are blocked before release; no timing
// sleep, synthetic seal, retry or replacement writer supplies the result.
func wikiMetadataGenuineConcurrentRevoke(t *testing.T, db *gorm.DB, repo interfaces.WikiPageRepository,
	read context.Context, page, sibling, healthyC *types.WikiPage, sourceB string,
) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	deadline, _ := ctx.Deadline()
	blocker := db.WithContext(ctx).Begin()
	require.NoError(t, blocker.Error)
	defer blocker.Rollback()
	var anchor string
	require.NoError(t, blocker.Raw(`SELECT id FROM knowledge_bases WHERE id='public-two' AND tenant_id=1 FOR UPDATE`).Row().Scan(&anchor))
	require.Equal(t, "public-two", anchor)
	type arrival struct {
		actor string
		pid   int
	}
	type result struct {
		actor string
		err   error
	}
	arrivals, results := make(chan arrival, 2), make(chan result, 2)
	var seen sync.Map
	var workers sync.WaitGroup
	const hook = "test:genuine_metadata_concurrent_authority_lock"
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register(hook, func(tx *gorm.DB) {
		actor, _ := tx.Statement.Context.Value(wikiMetadataConcurrencyActor{}).(string)
		if actor != "backlink" && actor != "revoke" {
			return
		}
		lock, ok := tx.Statement.Clauses["FOR"].Expression.(clause.Locking)
		if !ok || lock.Strength == "" {
			return
		}
		if _, duplicate := seen.LoadOrStore(actor, true); duplicate {
			return
		}
		// Capture the connection BEFORE its first row-locking query, not
		// specifically at KB: source/resource locking can legitimately block
		// either actor before it reaches a later KB query.
		clean := tx.Session(&gorm.Session{NewDB: true, Context: tx.Statement.Context, Initialized: true}).Session(&gorm.Session{})
		var pid int
		if err := clean.Raw("SELECT pg_backend_pid()").Row().Scan(&pid); err != nil {
			_ = tx.AddError(err)
			return
		}
		arrivals <- arrival{actor, pid}
	}))
	defer func() {
		cancel()
		_ = blocker.Rollback().Error
		workers.Wait()
		_ = db.Callback().Query().Remove(hook)
	}()
	var document struct {
		ID        string
		UpdatedAt time.Time
	}
	require.NoError(t, db.Raw(`SELECT id,updated_at FROM knowledges
 WHERE tenant_id=1 AND knowledge_base_id='public-two' AND id=? AND deleted_at IS NULL`, sourceB).Scan(&document).Error)
	require.Equal(t, sourceB, document.ID)
	linker := repo.(interface {
		UpdateBacklink(context.Context, string, string, string, bool) error
	})
	backlinkCtx, backlinkCancel := context.WithDeadline(types.WithLegacyReadScope(read), deadline)
	defer backlinkCancel()
	backlinkCtx = context.WithValue(backlinkCtx, wikiMetadataConcurrencyActor{}, "backlink")
	revokeCtx := context.WithValue(types.WithExecutionTenant(ctx, 1), wikiMetadataConcurrencyActor{}, "revoke")
	workers.Add(2)
	go func() {
		defer workers.Done()
		results <- result{"backlink", linker.UpdateBacklink(backlinkCtx, "public-two", page.Slug, sibling.Slug, true)}
	}()
	go func() {
		defer workers.Done()
		_, err := recycle.New(db).Trash(revokeCtx, recycle.TrashCommand{
			TenantID: 1, KBID: "public-two", ActorID: "A", OperationID: "metadata-concurrent-current-b-trash",
			Items: []recycle.Selection{{ID: document.ID, UpdatedAt: document.UpdatedAt}},
		})
		results <- result{"revoke", err}
	}()
	pids := make([]int, 0, 2)
	for len(pids) < 2 {
		select {
		case at := <-arrivals:
			require.Positive(t, at.pid)
			pids = append(pids, at.pid)
		case early := <-results:
			t.Fatalf("%s ended before reaching an actual authority lock: %v", early.actor, early.err)
		case <-ctx.Done():
			t.Fatal("actual operations did not reach the bounded lock barrier")
		}
	}
	require.NotEqual(t, pids[0], pids[1])
	require.Eventually(t, func() bool {
		var blocked int64
		err := db.WithContext(ctx).Raw(`SELECT count(DISTINCT pid) FROM pg_locks
 WHERE pid IN ? AND NOT granted AND locktype IN ('transactionid','tuple')`, pids).Scan(&blocked).Error
		return err == nil && blocked == 2
	}, 5*time.Second, 15*time.Millisecond, "both real operations must wait, including on earlier authority locks, before KB release")
	require.NoError(t, blocker.Rollback().Error)
	for range 2 {
		select {
		case done := <-results:
			if done.actor == "revoke" {
				require.NoError(t, done.err)
			} else if done.err != nil {
				require.True(t, errors.Is(done.err, types.ErrAssetNotVisible) ||
					errors.Is(done.err, types.ErrLegacySourceRestricted) ||
					errors.Is(done.err, repository.ErrWikiMCPInputsChanged) ||
					errors.Is(done.err, repository.ErrWikiPageConflict) || errors.Is(done.err, gorm.ErrRecordNotFound),
					"only current-authority denial/conflict is allowed; operational/deadlock errors fail: %v", done.err)
			}
		case <-ctx.Done():
			t.Fatal("backlink versus revoke did not finish before deadline")
		}
	}
	_, err := repo.GetBySlug(types.WithLegacyReadScope(read), "public-two", page.Slug)
	require.Error(t, err, "no successful transfer can reauthorize the now-withdrawn B row")
	currentC, err := repo.GetBySlug(types.WithLegacyReadScope(read), "public-two", healthyC.Slug)
	require.NoError(t, err)
	require.Equal(t, healthyC.ID, currentC.ID, "unrelated current C stays available")
}
