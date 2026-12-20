package repository

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func pgBrowserCandidateContextWeb(tenant uint64) context.Context {
	ctx := types.WithCaller(context.Background(), types.Caller{
		TenantID: tenant, UserID: "native-reader", Role: types.TenantRoleViewer,
	})
	return types.WithAssetReadScope(types.WithExecutionTenant(
		types.WithPrincipal(ctx, types.Principal{Type: types.PrincipalWebUser, ID: "native-reader"}), tenant))
}

func pgBrowserCandidateContextPage(tenant uint64, kb string) *types.WikiPage {
	return &types.WikiPage{
		ID: "context-page", TenantID: tenant, KnowledgeBaseID: kb, Slug: "concept/context",
		Version: 1, Content: "context proof", PageType: "concept",
		Status: types.WikiPageStatusPublished, SourceRefs: types.StringArray{"context-source"},
	}
}

func pgBrowserCandidateContextDB(t *testing.T, ctx context.Context) (*gorm.DB, sqlmock.Sqlmock) {
	t.Helper()
	pool, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = pool.Close() })
	db, err := gorm.Open(postgres.New(postgres.Config{Conn: pool}), &gorm.Config{
		DisableAutomaticPing: true, SkipDefaultTransaction: true,
		Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)
	mock.ExpectBegin()
	tx := db.WithContext(context.Background()).Begin()
	require.NoError(t, tx.Error)
	tx = tx.WithContext(ctx)
	t.Cleanup(func() {
		mock.ExpectRollback()
		require.NoError(t, tx.Rollback().Error)
	})
	return tx, mock
}

func expiredContext(parent context.Context) context.Context {
	ctx, cancel := context.WithDeadline(parent, time.Unix(0, 0))
	cancel()
	return ctx
}

// Pre-canceled original/work contexts must be classified before authority
// predicates or any SQL attempt. These sqlmock cases are helper-level
// cancellation-classification controls, not genuine PostgreSQL proof.
func TestPGBrowserCandidateContextCancellationRefusesBeforeDriver(t *testing.T) {
	const tenant, kb = uint64(9), "context-kb"
	live := pgBrowserCandidateContextWeb(tenant)
	page := pgBrowserCandidateContextPage(tenant, kb)
	proof := &wikiGenerationProof{Tenant: tenant, KB: kb, SelectedSources: map[string]bool{"context-source": true}}
	selected := map[string]bool{"context-source": true}
	validAuthority, err := types.CaptureWikiReadAuthority(live, access.WikiReadIdentity)
	require.NoError(t, err)

	canceled, cancel := context.WithCancel(live)
	cancel()
	expired := expiredContext(live)

	// A non-canceled control proves the constructor itself is otherwise valid
	// and makes no driver calls on construction.
	t.Run("live_control", func(t *testing.T) {
		tx, mock := pgBrowserCandidateContextDB(t, live)
		owner, err := newNativePGBrowserCandidateOwner(tx, live, page, proof,
			&pgBrowserCandidateBudget{remaining: pgBrowserCandidateRawLimit}, map[string]bool{})
		require.NoError(t, err)
		require.NotNil(t, owner)
		owner.expire()
		require.NoError(t, mock.ExpectationsWereMet())
	})

	for _, tc := range []struct {
		name     string
		original context.Context
		work     context.Context
		want     error
	}{
		{name: "original_canceled", original: canceled, work: live, want: context.Canceled},
		{name: "work_canceled", original: live, work: canceled, want: context.Canceled},
		{name: "original_deadline", original: expired, work: live, want: context.DeadlineExceeded},
		{name: "work_deadline", original: live, work: expired, want: context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Constructor: explicit cancellation/deadline wins over authority
			// predicates and no SQL is issued.
			tx, mock := pgBrowserCandidateContextDB(t, tc.work)
			_, err := newNativePGBrowserCandidateOwner(tx, tc.original, page, proof,
				&pgBrowserCandidateBudget{remaining: pgBrowserCandidateRawLimit}, map[string]bool{})
			require.ErrorIs(t, err, tc.want)
			require.NoError(t, mock.ExpectationsWereMet(), "owner construction must refuse before SQL")

			// Candidate boundary delegates to the same non-SQL preflight.
			candidateTx, candidateMock := pgBrowserCandidateContextDB(t, tc.work)
			err = verifyPGBrowserCandidateWithin(candidateTx, tc.original, page, proof,
				&pgBrowserCandidateBudget{remaining: pgBrowserCandidateRawLimit}, map[string]bool{})
			require.ErrorIs(t, err, tc.want)
			require.NoError(t, candidateMock.ExpectationsWereMet(), "candidate boundary must refuse before SQL")

			// The fixed candidate entry itself must preserve cancellation before
			// selecting any proof/authority path.
			entryTx, entryMock := pgBrowserCandidateContextDB(t, tc.work)
			err = verifyWikiBrowserCandidate(entryTx, tc.original, page, proof)
			require.ErrorIs(t, err, tc.want)
			require.NoError(t, entryMock.ExpectationsWereMet(), "candidate entry must refuse before SQL")

			// Original-source revalidation classifies cancellation before its
			// authority predicate and before any source query.
			workDB, workMock := pgBrowserCandidateContextDB(t, tc.work)
			err = verifyPGBrowserOriginalSources(workDB, tc.original, validAuthority, proof, selected)
			require.ErrorIs(t, err, tc.want)
			require.NoError(t, workMock.ExpectationsWereMet(), "original-source guard must refuse before SQL")
		})
	}

	t.Run("late_cancellation_authority_helper", func(t *testing.T) {
		mismatch := errors.New("authority changed or context cancelled")
		require.ErrorIs(t, pgBrowserAuthorityResult(live, canceled, validAuthority, mismatch), context.Canceled)
		require.ErrorIs(t, pgBrowserAuthorityResult(expired, live, validAuthority, mismatch), context.DeadlineExceeded)
		// A real authority mismatch is preserved (not rewritten into cancellation)
		// when both contexts remain live.
		require.ErrorIs(t, pgBrowserAuthorityResult(live, live, types.WikiReadAuthoritySnapshot{}, mismatch), mismatch)
		// A live authority revalidation succeeds.
		require.NoError(t, pgBrowserAuthorityResult(live, live, validAuthority, mismatch))
	})

	t.Run("verify_candidate_pre_canceled_deadline_before_sql", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			work context.Context
			want error
		}{
			{name: "work_canceled", work: canceled, want: context.Canceled},
			{name: "work_deadline", work: expired, want: context.DeadlineExceeded},
		} {
			t.Run(tc.name, func(t *testing.T) {
				liveTx, liveMock := pgBrowserCandidateContextDB(t, live)
				owner, err := newNativePGBrowserCandidateOwner(liveTx, live, page, proof,
					&pgBrowserCandidateBudget{remaining: pgBrowserCandidateRawLimit}, map[string]bool{})
				require.NoError(t, err)
				owner.state.running.Store(true)
				defer owner.expire()
				tx, mock := pgBrowserCandidateContextDB(t, tc.work)
				err = owner.VerifyNativePGBrowserCandidate(tx, page)
				require.ErrorIs(t, err, tc.want)
				require.NoError(t, mock.ExpectationsWereMet(), "verification must refuse before SQL")
				require.NoError(t, liveMock.ExpectationsWereMet())
			})
		}
		t.Run("original_cancel_after_construct", func(t *testing.T) {
			original, cancel := context.WithCancel(live)
			defer cancel()
			liveTx, liveMock := pgBrowserCandidateContextDB(t, live)
			owner, err := newNativePGBrowserCandidateOwner(liveTx, original, page, proof,
				&pgBrowserCandidateBudget{remaining: pgBrowserCandidateRawLimit}, map[string]bool{})
			require.NoError(t, err)
			owner.state.running.Store(true)
			defer owner.expire()
			cancel()
			tx, mock := pgBrowserCandidateContextDB(t, live)
			err = owner.VerifyNativePGBrowserCandidate(tx, page)
			require.ErrorIs(t, err, context.Canceled)
			require.NoError(t, mock.ExpectationsWereMet(), "verification must refuse before SQL")
			require.NoError(t, liveMock.ExpectationsWereMet())
		})
		t.Run("original_deadline_after_construct", func(t *testing.T) {
			original, cancel := context.WithDeadline(live, time.Now().Add(20*time.Millisecond))
			defer cancel()
			liveTx, liveMock := pgBrowserCandidateContextDB(t, live)
			owner, err := newNativePGBrowserCandidateOwner(liveTx, original, page, proof,
				&pgBrowserCandidateBudget{remaining: pgBrowserCandidateRawLimit}, map[string]bool{})
			require.NoError(t, err)
			owner.state.running.Store(true)
			defer owner.expire()
			<-original.Done()
			tx, mock := pgBrowserCandidateContextDB(t, live)
			err = owner.VerifyNativePGBrowserCandidate(tx, page)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.NoError(t, mock.ExpectationsWereMet(), "verification must refuse before SQL")
			require.NoError(t, liveMock.ExpectationsWereMet())
		})
	})

	t.Run("structural_inputs_fail_closed", func(t *testing.T) {
		require.ErrorIs(t, verifyPGBrowserOriginalSources(nil, live, validAuthority, proof, selected), types.ErrAssetNotVisible)
		require.ErrorIs(t, verifyPGBrowserOriginalSources(&gorm.DB{}, live, validAuthority, proof, selected), types.ErrAssetNotVisible)
		workDB, mock := pgBrowserCandidateContextDB(t, live)
		require.ErrorIs(t, verifyPGBrowserOriginalSources(workDB, nil, validAuthority, proof, selected), types.ErrAssetNotVisible)
		require.ErrorIs(t, verifyPGBrowserOriginalSources(workDB, live, validAuthority, nil, selected), types.ErrAssetNotVisible)
		require.ErrorIs(t, verifyPGBrowserOriginalSources(workDB, live, validAuthority, proof, nil), types.ErrAssetNotVisible)
		require.NoError(t, mock.ExpectationsWereMet())
		_, err := newNativePGBrowserCandidateOwner(nil, live, page, proof,
			&pgBrowserCandidateBudget{remaining: pgBrowserCandidateRawLimit}, map[string]bool{})
		require.ErrorIs(t, err, types.ErrAssetNotVisible)
		require.ErrorIs(t, verifyWikiBrowserCandidate(nil, live, page, proof), types.ErrAssetNotVisible)
	})
}
