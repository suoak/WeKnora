package service

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	fixture "github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// Real migrated canonical approvals, actual original enabled reader/base and
// named production dependencies. The desired healthy assertion remains unmet
// until final release/fresh/output completion is genuinely implemented.
func b2bActualEnabledFixture(t *testing.T) (*knowledgeService, *gorm.DB, context.Context) {
	t.Helper()
	f := fixture.New(t)
	f.Portal(t)
	db, err := types.EnableAssetLifecycleGuards(types.EnablePrivateKBGuards(types.EnableLegacyReadGuards(f.DB)))
	require.NoError(t, err)
	store := repository.NewEnterpriseAccessRepository(db)
	account := &repository.KnowHubPersonalUserVerifier{DB: db}
	public := access.NewEnterprisePublicReader(access.EnterprisePublicOptions{Enabled: true, PortalPublishedDefault: true}, store, account, repository.NewChunkRepository(db))
	base := &access.LiveDocumentBaseVerifier{Members: &tenantMemberService{repo: repository.NewTenantMemberRepository(db)}, Keys: repository.NewTenantAPIKeyRepository(db).(interfaces.UserMCPAPIKeyRepository), KBs: repository.NewKnowledgeBaseRepository(db), EnterpriseBase: &portalEnterpriseDocumentBaseRead{public: public}}
	reader := access.NewDocumentReader(true, store, base, account)
	s := &knowledgeService{repo: repository.NewKnowledgeRepository(db), documentACL: NewDocumentReadPolicy(true, reader)}
	ctx := context.WithValue(fixture.Key("A", 1, 1, true), types.UserIDContextKey, "A")
	ctx = types.WithLegacyReadScope(ctx)
	return s, db, ctx
}

func TestB2BActualEnabledSameTenantMetadata(t *testing.T) {
	s, db, ctx := b2bActualEnabledFixture(t)
	// The original enabled service must succeed under exactly this authority
	// before its owned counterpart may count as a healthy control.
	original, err := s.GetKnowledgeByIDOnly(ctx, "public-two-doc")
	require.NoError(t, err)
	require.NotNil(t, original)
	pool, err := db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	t.Cleanup(func() { require.Zero(t, pool.Stats().InUse) })
	var totalQueries, freshQueries int
	require.NoError(t, db.Callback().Query().After("gorm:query").Register("test:b2b_count_plain", func(work *gorm.DB) {
		totalQueries++
		if work.Statement != nil && types.NativeEnabledFreshChargeOf(work.Statement.Context) != nil {
			freshQueries++
		}
	}))
	require.NoError(t, db.Callback().Raw().After("gorm:raw").Register("test:b2b_count_plain_r", func(work *gorm.DB) {
		totalQueries++
		if work.Statement != nil && types.NativeEnabledFreshChargeOf(work.Statement.Context) != nil {
			freshQueries++
		}
	}))
	defer func() { t.Logf("PLAIN QUERY COUNTS total=%d fresh=%d", totalQueries, freshQueries) }()
	actual, err := s.readNativeEnabledKnowledgeByID(ctx, "public-two-doc")
	if err != nil {
		t.Logf("bounded fresh err=%v", err)
	}
	require.NoError(t, err)
	require.Equal(t, original, actual)
	require.Zero(t, pool.Stats().InUse)
}

func TestB2BEnabledOutputBoundaryRetainedAndAtomicMerge(t *testing.T) {
	s, db, base := b2bActualEnabledFixture(t)
	original, err := s.GetKnowledgeByIDOnly(base, "public-two-doc")
	require.NoError(t, err)
	require.NotNil(t, original)
	ctx, finalize, err := access.WithDocumentReadOutput(base)
	require.NoError(t, err)
	ctx = types.WithLegacyReadScope(ctx)
	types.RecordLegacyCandidateRead(ctx, "preexisting-unrelated-kb")
	var totalQueries, freshQueries, rawQueries int
	require.NoError(t, db.Callback().Query().After("gorm:query").Register("test:b2b_count_q", func(work *gorm.DB) {
		totalQueries++
		if work.Statement != nil && types.NativeEnabledFreshChargeOf(work.Statement.Context) != nil {
			freshQueries++
		}
	}))
	require.NoError(t, db.Callback().Raw().After("gorm:raw").Register("test:b2b_count_r", func(work *gorm.DB) {
		totalQueries++
		rawQueries++
		if work.Statement != nil && types.NativeEnabledFreshChargeOf(work.Statement.Context) != nil {
			freshQueries++
		}
	}))
	defer func() { t.Logf("QUERY COUNTS total=%d fresh=%d raw=%d", totalQueries, freshQueries, rawQueries) }()
	beforeCount, _, err := types.CheckNativeWikiNamespaceD1PlainObservations(ctx)
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	t.Cleanup(func() { require.Zero(t, pool.Stats().InUse) })
	counter := &countingFreshCharge{}
	ctx = types.WithNativeEnabledFreshCharge(ctx, counter)
	actual, err := s.readNativeEnabledKnowledgeByID(ctx, "public-two-doc")
	require.NoError(t, err)
	t.Logf("after read: phase attempts=%d totalQueries=%d", counter.n, totalQueries)
	require.Equal(t, original, actual)
	require.Zero(t, pool.Stats().InUse)
	// The single original-root retained closure revalidates the fresh grant.
	require.NoError(t, finalize())
	t.Logf("after finalize: phase attempts=%d totalQueries=%d", counter.n, totalQueries)
	afterCount, _, err := types.CheckNativeWikiNamespaceD1PlainObservations(ctx)
	require.NoError(t, err)
	require.Greater(t, afterCount, beforeCount, "merged request observations include the read and preexisting obligation")
}

func TestB2BEnabledMissingDocumentRefusesWithoutOutputOrMerge(t *testing.T) {
	s, db, ctx := b2bActualEnabledFixture(t)
	beforeCount, beforeBytes, err := types.CheckNativeWikiNamespaceD1PlainObservations(ctx)
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	t.Cleanup(func() { require.Zero(t, pool.Stats().InUse) })
	actual, err := s.readNativeEnabledKnowledgeByID(ctx, "missing-b2b-doc")
	require.Error(t, err)
	require.Nil(t, actual)
	require.Zero(t, pool.Stats().InUse)
	afterCount, afterBytes, err := types.CheckNativeWikiNamespaceD1PlainObservations(ctx)
	require.NoError(t, err)
	require.Equal(t, beforeCount, afterCount)
	require.Equal(t, beforeBytes, afterBytes)
}

func TestB2BEnabledParentDeadlineCoversFreshPhase(t *testing.T) {
	s, db, base := b2bActualEnabledFixture(t)
	ctx, finalize, err := access.WithDocumentReadOutput(base)
	require.NoError(t, err)
	ctx = types.WithLegacyReadScope(ctx)
	beforeCount, beforeBytes, err := types.CheckNativeWikiNamespaceD1PlainObservations(ctx)
	require.NoError(t, err)
	deadline, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	// Simulate a fresh original-root attempt that runs past the remaining
	// parent deadline: the fresh phase runs only after the frame released.
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register("test:b2b_fresh_delay", func(work *gorm.DB) {
		if work.Statement != nil && types.NativeEnabledFreshChargeOf(work.Statement.Context) != nil {
			time.Sleep(1600 * time.Millisecond)
		}
	}))
	pool, err := db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	t.Cleanup(func() { require.Zero(t, pool.Stats().InUse) })
	actual, err := s.readNativeEnabledKnowledgeByID(deadline, "public-two-doc")
	require.Error(t, err)
	require.Nil(t, actual)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Zero(t, pool.Stats().InUse)
	require.ErrorIs(t, finalize(), access.ErrForbidden, "no retained closure or observations are published on parent timeout")
	afterCount, afterBytes, checkErr := types.CheckNativeWikiNamespaceD1PlainObservations(ctx)
	require.NoError(t, checkErr)
	require.Equal(t, beforeCount, afterCount)
	require.Equal(t, beforeBytes, afterBytes)
}

func TestB2BEnabledCancelDuringFreshPhaseSuppressesOutput(t *testing.T) {
	s, db, base := b2bActualEnabledFixture(t)
	ctx, finalize, err := access.WithDocumentReadOutput(base)
	require.NoError(t, err)
	ctx = types.WithLegacyReadScope(ctx)
	beforeCount, beforeBytes, err := types.CheckNativeWikiNamespaceD1PlainObservations(ctx)
	require.NoError(t, err)
	cancelCtx, cancel := context.WithCancel(ctx)
	started := make(chan struct{}, 1)
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register("test:b2b_fresh_cancel", func(work *gorm.DB) {
		if work.Statement != nil && types.NativeEnabledFreshChargeOf(work.Statement.Context) != nil {
			select {
			case started <- struct{}{}:
			default:
			}
		}
	}))
	go func() {
		<-started
		cancel()
	}()
	pool, err := db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	actual, err := s.readNativeEnabledKnowledgeByID(cancelCtx, "public-two-doc")
	require.Error(t, err)
	require.Nil(t, actual)
	require.ErrorIs(t, err, context.Canceled)
	// A canceled driver connection is closed asynchronously by database/sql;
	// wait a bounded time for the pool to report zero in-use connections.
	deadline := time.Now().Add(2 * time.Second)
	for pool.Stats().InUse != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	require.Zero(t, pool.Stats().InUse)
	t.Cleanup(func() { require.Zero(t, pool.Stats().InUse) })
	require.ErrorIs(t, finalize(), access.ErrForbidden)
	afterCount, afterBytes, checkErr := types.CheckNativeWikiNamespaceD1PlainObservations(ctx)
	require.NoError(t, checkErr)
	require.Equal(t, beforeCount, afterCount)
	require.Equal(t, beforeBytes, afterBytes)
}

func TestB2BEnabledRetainedFinalizerRefusesDriftAfterCommit(t *testing.T) {
	s, db, base := b2bActualEnabledFixture(t)
	ctx, finalize, err := access.WithDocumentReadOutput(base)
	require.NoError(t, err)
	ctx = types.WithLegacyReadScope(ctx)
	pool, err := db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	t.Cleanup(func() { require.Zero(t, pool.Stats().InUse) })
	actual, err := s.readNativeEnabledKnowledgeByID(ctx, "public-two-doc")
	require.NoError(t, err)
	require.NotNil(t, actual)
	require.Zero(t, pool.Stats().InUse)
	// Drift the credential or user activity after the read committed; the
	// retained closure revalidates through the fixed bounded fresh lease and
	// must refuse rather than trust the earlier authorization.
	require.NoError(t, db.Exec(`UPDATE users SET is_active=false WHERE id='A'`).Error)
	require.Error(t, finalize())
	require.Zero(t, pool.Stats().InUse)
}

func TestB2BEnabledMissingKnowledgeBaseRefusesWithoutOutput(t *testing.T) {
	s, db, base := b2bActualEnabledFixture(t)
	require.NoError(t, db.Exec(`INSERT INTO knowledges(id,tenant_id,knowledge_base_id,type,title,source,file_name,parse_status,enable_status,channel) VALUES('orphan-doc',1,'missing-kb','file','orphan','synthetic-local','orphan.txt','completed','enabled','web')`).Error)
	ctx, finalize, err := access.WithDocumentReadOutput(base)
	require.NoError(t, err)
	ctx = types.WithLegacyReadScope(ctx)
	beforeCount, beforeBytes, err := types.CheckNativeWikiNamespaceD1PlainObservations(ctx)
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	t.Cleanup(func() { require.Zero(t, pool.Stats().InUse) })
	// A document whose KB row is absent is refused before any KB material scan
	// (the policy snapshot anchor cannot resolve the missing KB). The zero-row
	// readD1KB empty branch is separately guarded in enabledKBOptionsLocked.
	actual, err := s.readNativeEnabledKnowledgeByID(ctx, "orphan-doc")
	require.Error(t, err)
	require.Nil(t, actual)
	require.NotErrorIs(t, err, types.ErrNativeWikiNamespaceD1)
	require.Zero(t, pool.Stats().InUse)
	require.ErrorIs(t, finalize(), access.ErrForbidden)
	afterCount, afterBytes, checkErr := types.CheckNativeWikiNamespaceD1PlainObservations(ctx)
	require.NoError(t, checkErr)
	require.Equal(t, beforeCount, afterCount)
	require.Equal(t, beforeBytes, afterBytes)
}

// Real cumulative parent-ledger telemetry on the healthy path: actual queries,
// driver attempts, registered Rows, bytes/copies and per-kind header/material
// tallies measured through the shared parent ledger (no inferred counters).
func TestB2BEnabledActualLedgerTelemetry(t *testing.T) {
	s, db, base := b2bActualEnabledFixture(t)
	original, err := s.GetKnowledgeByIDOnly(base, "public-two-doc")
	require.NoError(t, err)
	require.NotNil(t, original)
	pool, err := db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	t.Cleanup(func() { require.Zero(t, pool.Stats().InUse) })
	actual, snapFn, err := s.readNativeEnabledKnowledgeByIDWithLedger(base, "public-two-doc")
	require.NoError(t, err)
	require.Equal(t, original, actual)
	require.Zero(t, pool.Stats().InUse)
	tel := snapFn()
	require.Equal(t, tel.Queries, tel.DriverQueries, "ledger queries equal actual driver attempts")
	require.Equal(t, tel.DriverQueries, tel.RegisteredRows, "actual driver attempts equal registered Rows")
	require.Positive(t, tel.Rows)
	require.Positive(t, tel.Raw)
	require.Positive(t, tel.Encoded)
	// Without an output boundary only the frame and the fresh lease are
	// opened; the finalizer lease belongs to the retained-output path.
	require.Equal(t, uint8(2), tel.Lifetimes)
	require.LessOrEqual(t, tel.Queries, uint64(512))
	require.Positive(t, tel.Headers[types.NativeWikiNamespaceD1Document])
	require.Positive(t, tel.Headers[types.NativeWikiNamespaceD1AssetVersion])
	require.Positive(t, tel.Headers[types.NativeWikiNamespaceD1PrivateOwner])
	require.Positive(t, tel.Materials[types.NativeWikiNamespaceD1Document])
	require.Positive(t, tel.Materials[types.NativeWikiNamespaceD1AssetVersion])
	t.Logf("LEDGER %+v", tel)
}

// Real-lease negatives: a same-SQL released scalar query with a wrong bound
// value must be refused before the driver, leaving no output and no merge.
func TestB2BEnabledReleasedSameSQLWrongBoundValueRefusesBeforeDriver(t *testing.T) {
	s, db, base := b2bActualEnabledFixture(t)
	beforeCount, beforeBytes, err := types.CheckNativeWikiNamespaceD1PlainObservations(base)
	require.NoError(t, err)
	var tampered int
	require.NoError(t, db.Callback().Row().Before("gorm:row").Register("test:b2b_released_tamper", func(work *gorm.DB) {
		if work.Statement == nil || types.NativeEnabledReleasedTokenOf(work.Statement.Context) == nil {
			return
		}
		if len(work.Statement.Vars) == 0 {
			return
		}
		// Only mutate the exact KB identity argument ("public-two"); other
		// values are left untouched so the refusal is attributable.
		if v, ok := work.Statement.Vars[0].(string); ok && v == "public-two" {
			tampered++
			vars := append([]any(nil), work.Statement.Vars...)
			vars[0] = "tampered-wrong-kb"
			work.Statement.Vars = vars
		}
	}))
	pool, err := db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	t.Cleanup(func() { require.Zero(t, pool.Stats().InUse) })
	actual, snapFn, err := s.readNativeEnabledKnowledgeByIDWithLedger(base, "public-two-doc")
	require.Error(t, err)
	require.Nil(t, actual)
	t.Logf("tamper err=%v tampered=%d errIsUnsupportedTerminal=%v", err, tampered, errors.Is(err, access.ErrNativeWikiNamespaceUnsupportedTerminal))
	require.Positive(t, tampered, "the tampering callback must have fired on a released query")
	require.Zero(t, pool.Stats().InUse)
	tel := snapFn()
	t.Logf("tamper ledger queries=%d driver=%d rows=%d", tel.Queries, tel.DriverQueries, tel.RegisteredRows)
	afterCount, afterBytes, checkErr := types.CheckNativeWikiNamespaceD1PlainObservations(base)
	require.NoError(t, checkErr)
	require.Equal(t, beforeCount, afterCount)
	require.Equal(t, beforeBytes, afterBytes)
}

// Cancel during the released walk must fire once inside the released call and
// settle cleanly with context.Canceled, no output and no merge.
func TestB2BEnabledCancelDuringReleasedWalk(t *testing.T) {
	s, db, base := b2bActualEnabledFixture(t)
	beforeCount, beforeBytes, err := types.CheckNativeWikiNamespaceD1PlainObservations(base)
	require.NoError(t, err)
	cancelCtx, cancel := context.WithCancel(base)
	var fired int
	require.NoError(t, db.Callback().Row().Before("gorm:row").Register("test:b2b_released_cancel", func(work *gorm.DB) {
		if work.Statement == nil || types.NativeEnabledReleasedTokenOf(work.Statement.Context) == nil {
			return
		}
		if strings.Contains(work.Statement.SQL.String(), "FROM feishu_private_kbs") {
			fired++
			if fired == 1 {
				cancel()
			}
		}
	}))
	pool, err := db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	t.Cleanup(func() { require.Zero(t, pool.Stats().InUse) })
	actual, snapFn, err := s.readNativeEnabledKnowledgeByIDWithLedger(cancelCtx, "public-two-doc")
	t.Logf("walk cancel err=%v fired=%d", err, fired)
	require.Error(t, err, "cancel during released walk must fail")
	require.ErrorIs(t, err, context.Canceled, "released walk cancellation preserves context.Canceled")
	require.Nil(t, actual)
	require.GreaterOrEqual(t, fired, 1, "callback must have fired inside the released walk")
	tel := snapFn()
	t.Logf("walk cancel ledger queries=%d driver=%d rows=%d", tel.Queries, tel.DriverQueries, tel.RegisteredRows)
	require.Zero(t, pool.Stats().InUse)
	afterCount, afterBytes, checkErr := types.CheckNativeWikiNamespaceD1PlainObservations(base)
	require.NoError(t, checkErr)
	require.Equal(t, beforeCount, afterCount)
	require.Equal(t, beforeBytes, afterBytes)
}

// H2 real-lease negative: inside an active released walk, a guard invoked on
// an arbitrary caller-copied Session (same token-bearing context and plugins,
// but not an issued guard view) must be refused before the driver; the
// genuine released walk continues on its issued guard views and completes.
func TestB2BEnabledReleasedCopiedSessionRefusesBeforeDriver(t *testing.T) {
	s, db, base := b2bActualEnabledFixture(t)
	beforeCount, beforeBytes, err := types.CheckNativeWikiNamespaceD1PlainObservations(base)
	require.NoError(t, err)
	var copiedAttempts, copiedDriverQueries int
	var copiedErr error
	require.NoError(t, db.Callback().Row().Before("gorm:row").Register("test:b2b_copied_released_view", func(work *gorm.DB) {
		if work.Statement == nil || types.NativeEnabledReleasedTokenOf(work.Statement.Context) == nil || copiedAttempts != 0 {
			return
		}
		// First released scalar owner guard query which starts the released
		// walk: call PrivateKBOwner on a copied Session sharing the exact
		// sealed context and plugin map (same Config/Statement clone as an
		// ordinary Session), which the private issuance protocol never issued.
		if !strings.Contains(work.Statement.SQL.String(), "SELECT EXISTS(SELECT 1 FROM knowledge_bases WHERE id=? AND deleted_at IS NULL)") {
			return
		}
		copiedAttempts++
		copied := work.Session(&gorm.Session{NewDB: true, Context: work.Statement.Context})
		if copied != nil && copied.Statement != nil && copied.Statement.Context == work.Statement.Context &&
			copied.Config != nil && copied.Config.Plugins["knowhub.feishu_legacy_read_guard"] != nil {
			_, copiedErr = types.PrivateKBOwner(copied, "public-two")
		}
		if strings.Contains(work.Statement.SQL.String(), "SELECT owner_id FROM feishu_private_kbs") {
			copiedDriverQueries++
		}
	}))
	pool, err := db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	t.Cleanup(func() { require.Zero(t, pool.Stats().InUse) })
	actual, _, err := s.readNativeEnabledKnowledgeByIDWithLedger(base, "public-two-doc")
	require.Equal(t, 1, copiedAttempts, "copied-view attempt must run inside the live released walk")
	require.ErrorIs(t, copiedErr, types.ErrNativeWikiNamespaceD1, "copied released Session is refused before any driver call")
	require.Zero(t, copiedDriverQueries, "refused copied view issues no data SQL")
	// The genuine issued guards on the same walk still complete.
	require.NoError(t, err)
	require.NotNil(t, actual)
	require.Zero(t, pool.Stats().InUse)
	afterCount, afterBytes, checkErr := types.CheckNativeWikiNamespaceD1PlainObservations(base)
	require.NoError(t, checkErr)
	require.Equal(t, beforeCount, afterCount)
	require.Equal(t, beforeBytes, afterBytes)
}

// Output-boundary ledger: cumulative counters include the finalizer lease.
func TestB2BEnabledOutputBoundaryLedgerIncludesFinalizer(t *testing.T) {
	s, db, base := b2bActualEnabledFixture(t)
	original, err := s.GetKnowledgeByIDOnly(base, "public-two-doc")
	require.NoError(t, err)
	require.NotNil(t, original)
	ctx, finalize, err := access.WithDocumentReadOutput(base)
	require.NoError(t, err)
	ctx = types.WithLegacyReadScope(ctx)
	pool, err := db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	t.Cleanup(func() { require.Zero(t, pool.Stats().InUse) })
	actual, snapFn, err := s.readNativeEnabledKnowledgeByIDWithLedger(ctx, "public-two-doc")
	require.NoError(t, err)
	require.Equal(t, original, actual)
	require.Zero(t, pool.Stats().InUse)
	pre := snapFn()
	require.NoError(t, finalize())
	require.Zero(t, pool.Stats().InUse)
	post := snapFn()
	require.Equal(t, post.Queries, post.DriverQueries)
	require.Equal(t, post.DriverQueries, post.RegisteredRows)
	require.LessOrEqual(t, post.Queries, uint64(512))
	require.LessOrEqual(t, post.Lifetimes, uint8(3))
	require.Greater(t, post.Queries, pre.Queries, "finalizer lease adds queries")
	t.Logf("boundary ledger pre=%d/%d/%d post=%d/%d/%d lifetimes=%d/%d", pre.Queries, pre.DriverQueries, pre.RegisteredRows, post.Queries, post.DriverQueries, post.RegisteredRows, pre.Lifetimes, post.Lifetimes)
}

// These are earlier selector/exact-pool refusals. The context/config mutations
// below do not independently reach the native enrollment identity checks: the
// fresh Session already fails exact-frame selection. Direct enrollment mutation
// coverage remains NOT_PROVEN without an existing valid owner/inventory seam.
func TestB2BEnabledSelectorClonesAndCanceledReplayRefuseBeforeDataSQL(t *testing.T) {
	for _, mode := range []string{"selector_session_clone", "selector_context_clone", "selector_config_clone", "selector_pool_mismatch"} {
		t.Run(mode, func(t *testing.T) {
			s, db, ctx := b2bActualEnabledFixture(t)
			original, err := s.GetKnowledgeByIDOnly(ctx, "public-two-doc")
			require.NoError(t, err)
			require.NotNil(t, original)
			pool, err := db.DB()
			require.NoError(t, err)
			pool.SetMaxOpenConns(1)
			beforeCount, beforeBytes, err := types.CheckNativeWikiNamespaceD1PlainObservations(ctx)
			require.NoError(t, err)
			var retained *gorm.DB
			var retainedContext context.Context
			var refusal error
			attempts := 0
			require.NoError(t, db.Callback().Row().Before("gorm:row").Register("test:b2b_unissued_view", func(work *gorm.DB) {
				if !strings.Contains(work.Statement.SQL.String(), "FROM knowledges WHERE id=? AND deleted_at IS NULL") || attempts != 0 {
					return
				}
				attempts++
				read := work.Statement.Context
				clone := work.Session(&gorm.Session{NewDB: true, Context: read})
				switch mode {
				case "selector_context_clone":
					read = context.WithValue(read, types.UserIDContextKey, "B")
					clone = clone.WithContext(read)
				case "selector_config_clone":
					clone = clone.Session(&gorm.Session{QueryFields: true})
				case "selector_pool_mismatch":
					clone.Config.ConnPool = pool
					clone.Statement.ConnPool = pool
				}
				retained, retainedContext = clone, read
				_, refusal = types.NativeWikiNamespaceD1Selected(clone, read)
				if refusal != nil {
					_ = work.AddError(refusal)
				}
			}))
			actual, err := s.readNativeEnabledKnowledgeByID(ctx, "public-two-doc")
			require.Error(t, err)
			require.Nil(t, actual)
			require.Equal(t, 1, attempts, "negative must execute inside the actual issued first identity read")
			require.ErrorIs(t, refusal, types.ErrNativeWikiNamespaceD1, "earlier selector/exact-pool guard refuses this unissued view")
			require.ErrorIs(t, err, types.ErrNativeWikiNamespaceD1)
			require.ErrorIs(t, err, access.ErrNativeWikiNamespaceUnsupportedTerminal)
			require.Contains(t, err.Error(), "enabled diagnostic stage=5 ", "outer failure is the genuine first identity-read settlement")
			require.Contains(t, err.Error(), "ledger=2 driver=2 Rows=2", "only actual profile consumers ran; failed view admits no data SQL")
			require.Zero(t, pool.Stats().InUse)
			afterCount, afterBytes, checkErr := types.CheckNativeWikiNamespaceD1PlainObservations(ctx)
			require.NoError(t, checkErr)
			require.Equal(t, beforeCount, afterCount)
			require.Equal(t, beforeBytes, afterBytes)
			require.NotNil(t, retained)
			_, stale := types.NativeWikiNamespaceD1Selected(retained, retainedContext)
			require.ErrorIs(t, stale, context.Canceled, "cancellation evidence only: ctx.Err refuses before enrollment after real settlement")
			require.Equal(t, 1, attempts, "retained context/view replay performs no query")
		})
	}
}

// countingFreshCharge is observational only: it records the number of
// trusted-filter fresh-phase attempts without refusing or charging.
type countingFreshCharge struct{ n int }

func (c *countingFreshCharge) NativeEnabledFreshAttempt(ctx context.Context) error {
	c.n++
	return nil
}
