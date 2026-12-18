package service

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	fixture "github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

// Real migrated canonical approvals, actual original enabled reader/base and
// named production dependencies. The desired healthy assertion remains unmet
// until final release/fresh/output completion is genuinely implemented.
func TestB2BActualEnabledSameTenantMetadata(t *testing.T) {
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
	// The original enabled service must succeed under exactly this authority
	// before its owned counterpart may count as a healthy control.
	original, err := s.GetKnowledgeByIDOnly(ctx, "public-two-doc")
	require.NoError(t, err)
	require.NotNil(t, original)
	pool, err := db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	actual, err := s.readNativeEnabledKnowledgeByID(ctx, "public-two-doc")
	require.NoError(t, err)
	require.Equal(t, original, actual)
	require.Zero(t, pool.Stats().InUse)
}
