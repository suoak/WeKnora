package repository_test

import (
	"context"
	"errors"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// Starts only after the lifecycle fixture's actual private issuer publishes a
// valid fresh B row. No synthetic seal, old receipt or copied proof can make
// the positive transfer succeed. The conflict injection is explicitly hostile
// disposable-DB data inside the failing transaction, never positive evidence.
func wikiMetadataGenuineTransferBoundary(t *testing.T, mode string, db *gorm.DB,
	repo interfaces.WikiPageRepository, read context.Context, page, sibling *types.WikiPage,
) {
	t.Helper()
	linker := repo.(interface {
		UpdateBacklink(context.Context, string, string, string, bool) error
	})
	physical := func() string {
		t.Helper()
		digest, err := types.WikiAssetMetadataPhysicalDigest(db, "page", page.ID, 1, "public-two")
		require.NoError(t, err)
		return digest
	}
	count := func() int64 {
		t.Helper()
		var n int64
		require.NoError(t, db.Raw(`SELECT count(*) FROM task_pending_ops
 WHERE tenant_id=1 AND scope=? AND scope_id='public-two' AND payload->>'page_id'=?`,
			types.WikiAssetMetadataAttestationScope, page.ID).Scan(&n).Error)
		return n
	}
	before, receipts := physical(), count()
	require.Positive(t, receipts)
	var originalSeal repository.WikiMCPProvenance
	require.NoError(t, db.Where("page_id=?", page.ID).Take(&originalSeal).Error)
	write := types.WithLegacyReadScope(read)
	failure := errors.New("synthetic genuine transfer receipt failure")
	injected := false
	registered := false
	const hook = "test:genuine_metadata_transfer_boundary"
	if mode != "transfer_missing_endpoint" {
		require.NoError(t, db.Callback().Create().Before("gorm:create").Register(hook, func(tx *gorm.DB) {
			op, ok := tx.Statement.Dest.(*types.TaskPendingOp)
			if !ok || op.Scope != types.WikiAssetMetadataAttestationScope || injected {
				return
			}
			injected = true
			if mode == "transfer_rollback" {
				_ = tx.AddError(failure)
				return
			}
			// task_pending_ops has ONLY an id primary key, no dedup UNIQUE.
			// Reserve and assign a fresh real sequence id to the pending issuer
			// object, then inject exactly that PK inside this failing transaction.
			// This proves DB-PK rollback, not business-key race protection against
			// privileged SQL that ignores the existing KB serialization.
			clean := tx.Session(&gorm.Session{NewDB: true, Context: tx.Statement.Context, Initialized: true}).Session(&gorm.Session{})
			var reserved int64
			if err := clean.Raw("SELECT nextval(pg_get_serial_sequence('task_pending_ops','id'))").Scan(&reserved).Error; err != nil {
				_ = tx.AddError(err)
				return
			}
			if reserved <= 0 {
				_ = tx.AddError(errors.New("test PK reservation returned no id"))
				return
			}
			op.ID = reserved
			_ = tx.AddError(clean.Exec(`INSERT INTO task_pending_ops
 (id,tenant_id,task_type,scope,scope_id,dedup_key,op,payload,fail_count,enqueued_at)
 VALUES(?,?,?,?,?,?,?,'{}'::jsonb,0,?)`, op.ID, op.TenantID, op.TaskType, op.Scope, op.ScopeID, op.DedupKey,
				op.Op, op.EnqueuedAt).Error)
		}))
		registered = true
		t.Cleanup(func() {
			if registered {
				_ = db.Callback().Create().Remove(hook)
			}
		})
	}
	source := sibling.Slug
	if mode == "transfer_missing_endpoint" {
		source = "concept/missing-current-endpoint"
	}
	err := linker.UpdateBacklink(write, "public-two", page.Slug, source, true)
	require.Error(t, err)
	switch mode {
	case "transfer_rollback":
		require.True(t, injected)
		require.ErrorIs(t, err, failure)
	case "transfer_primary_key_conflict":
		require.True(t, injected)
		var sqlState interface{ SQLState() string }
		require.ErrorAs(t, err, &sqlState)
		require.Equal(t, "23505", sqlState.SQLState(), "real PRIMARY KEY conflict must propagate and roll back")
	case "transfer_missing_endpoint":
		require.ErrorIs(t, err, repository.ErrWikiPageConflict)
	}
	if mode != "transfer_missing_endpoint" {
		require.NoError(t, db.Callback().Create().Remove(hook))
		registered = false
	}
	require.Equal(t, before, physical(), "failed receipt transfer rolls back the bookkeeping row")
	require.Equal(t, receipts, count(), "neither forged conflict nor partial receipt may commit")
	var afterSeal repository.WikiMCPProvenance
	require.NoError(t, db.Where("page_id=?", page.ID).Take(&afterSeal).Error)
	require.Equal(t, originalSeal, afterSeal)
	// The same genuine current receipt remains usable after the refusal. A
	// legitimate same-version maintenance write must transfer it successfully.
	require.NoError(t, linker.UpdateBacklink(types.WithLegacyReadScope(read), "public-two", page.Slug, sibling.Slug, true))
	require.Greater(t, count(), receipts)
	current, err := repo.GetBySlug(types.WithLegacyReadScope(read), "public-two", page.Slug)
	require.NoError(t, err)
	require.Equal(t, page.Version, current.Version)
	require.Equal(t, page.Content, current.Content)
	require.Equal(t, page.Aliases, current.Aliases)
	require.Contains(t, current.InLinks, sibling.Slug)
	require.NoError(t, linker.UpdateBacklink(types.WithLegacyReadScope(read), "public-two", page.Slug, sibling.Slug, false))
}
