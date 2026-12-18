package service

import (
	"context"
	"strings"
	"testing"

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
	actual, err := s.readNativeEnabledKnowledgeByID(ctx, "public-two-doc")
	require.NoError(t, err)
	require.Equal(t, original, actual)
	require.Zero(t, pool.Stats().InUse)
}

func TestB2BEnabledUnissuedViewsRefuseBeforeDataSQL(t *testing.T) {
	for _, mode := range []string{"equivalent_session", "wrong_context", "wrong_config", "wrong_pool"} {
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
				case "wrong_context":
					read = context.WithValue(read, types.UserIDContextKey, "B")
					clone = clone.WithContext(read)
				case "wrong_config":
					clone = clone.Session(&gorm.Session{QueryFields: true})
				case "wrong_pool":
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
			require.Error(t, refusal, "an equivalent unissued view must never gain selection")
			require.Contains(t, err.Error(), "ledger=2 driver=2 Rows=2", "only actual profile consumers ran; failed view admits no data SQL")
			require.Zero(t, pool.Stats().InUse)
			afterCount, afterBytes, checkErr := types.CheckNativeWikiNamespaceD1PlainObservations(ctx)
			require.NoError(t, checkErr)
			require.Equal(t, beforeCount, afterCount)
			require.Equal(t, beforeBytes, afterBytes)
			require.NotNil(t, retained)
			_, stale := types.NativeWikiNamespaceD1Selected(retained, retainedContext)
			require.ErrorIs(t, stale, context.Canceled, "actual issued call context expires at its real settlement")
			require.Equal(t, 1, attempts, "retained context/view replay performs no query")
		})
	}
}
