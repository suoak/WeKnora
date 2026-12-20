package repository_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type selectedPortalManualMembership struct {
	repo interfaces.TenantMemberRepository
}

func (m selectedPortalManualMembership) GetMembership(ctx context.Context, user string, tenant uint64) (*types.TenantMember, error) {
	return m.repo.Get(ctx, user, tenant)
}

func TestWikiSelectedPortalManualBoundary(t *testing.T) {
	for _, mode := range []string{"current", "generated", "no_boundary", "no_target", "tenant", "kb", "credential", "key_type"} {
		t.Run(mode, func(t *testing.T) {
			db, page, base := wikiMetadataManualTransportFixture(t, "public-two")
			if mode == "generated" {
				// Actual selected production and its seal, never a forged manual
				// key or a changed provenance row, exercises the branch refusal.
				f := documentaccess.New(t)
				f.PreparePublished(t)
				var err error
				db, err = types.EnableAssetLifecycleGuards(types.EnablePrivateKBGuards(types.EnableLegacyReadGuards(f.DB)))
				require.NoError(t, err)
				repo := repository.NewWikiPageRepository(db)
				producer, selected, err := repository.BeginWikiDocumentRefreshGeneration(types.WithExecutionTenant(context.Background(), 1), repo, "public-two", "public-two-doc")
				require.NoError(t, err)
				require.True(t, selected.Eligible["public-two-doc"])
				trace, active := repository.StartWikiInputTrace(producer, "public-two-doc")
				require.NotNil(t, active)
				page = &types.WikiPage{ID: "portal-generated", TenantID: 1, KnowledgeBaseID: "public-two", Slug: "concept/portal-generated", Title: "Generated", Content: "GENUINE_SELECTED_INPUT", PageType: "concept", Status: "published", Version: 1, SourceRefs: types.StringArray{"public-two-doc"}, LastEditSource: types.WikiEditSourcePipeline}
				require.NoError(t, repo.Create(trace, page))
				accounts := &repository.KnowHubPersonalUserVerifier{DB: db}
				liveBase := &access.LiveDocumentBaseVerifier{Members: selectedPortalManualMembership{repository.NewTenantMemberRepository(db)}, Keys: repository.NewTenantAPIKeyRepository(db).(interfaces.UserMCPAPIKeyRepository), KBs: repository.NewKnowledgeBaseRepository(db), EnterpriseScope: func(_ context.Context, tenant uint64, kb string) error {
					if tenant == 1 && kb == "public-two" {
						return nil
					}
					return access.ErrForbidden
				}}
				resolver := &access.PortalMCPResolver{Enabled: true, PublishedDefaults: true, Directory: f.Store, Store: f.Store, Documents: access.NewDocumentReader(true, f.Store, liveBase, accounts), Employees: accounts,
					Public: access.NewEnterprisePublicReader(access.EnterprisePublicOptions{Enabled: true, PortalPublishedDefault: true}, f.Store, accounts, repository.NewChunkRepository(db))}
				base = documentaccess.Key("A", 1, 1, true)
				require.NoError(t, liveBase.CheckDocumentReadBase(base, 1, "public-two", types.DocumentRead, true))
				require.ErrorIs(t, liveBase.CheckDocumentReadBase(base, 99, "public-kb", types.DocumentRead, true), access.ErrForbidden, "real existing other target must not inherit this fixture scope")
				targets, err := resolver.Resolve(base, []string{"public-two"})
				require.NoError(t, err)
				require.Len(t, targets, 1)
				base, err = access.PortalWikiContext(base, targets[0])
				require.NoError(t, err)
			}
			finish := func() error { return nil }
			if mode != "no_boundary" && mode != "no_target" {
				var err error
				base, finish, err = access.BeginPortalWikiRead(base, 1, "public-two")
				require.NoError(t, err)
				require.NoError(t, access.CheckPortalWikiReadBinding(base, 1, "public-two"))
			}
			candidate := *page
			switch mode {
			case "no_target":
				base = documentaccess.Key("A", 1, 1, true)
			case "tenant":
				candidate.TenantID = 99
			case "kb":
				candidate.KnowledgeBaseID = "private-home"
			case "credential", "key_type":
				key, ok := types.TenantAPIKeyScopeFromContext(base)
				require.True(t, ok)
				if mode == "credential" {
					key.KeyID++
				} else {
					key.ScopeType = types.APIKeyScopeTenant
				}
				base = types.WithTenantAPIKeyScope(base, key)
			}
			require.Zero(t, types.WorkspaceWebReadTenant(base), "portal repair must not change browser authority")
			headers, generatedMaterial := 0, 0
			require.NoError(t, db.Callback().Row().Before("gorm:row").Register("test:portal_manual_boundary_header", func(work *gorm.DB) {
				if strings.Contains(work.Statement.SQL.String(), "AS versions,") {
					headers++
				}
				if strings.Contains(work.Statement.SQL.String(), "SELECT tenant_id AS tenant FROM knowledges") {
					generatedMaterial++
				}
			}))
			err := repository.WithWikiInteractiveSnapshot(repository.WithWikiInteractiveRead(base), repository.NewWikiPageRepository(db), func(scoped context.Context, _ interfaces.WikiPageRepository, tx *gorm.DB) error {
				return repository.VerifyPrivateSelectedWikiMetadataOrdinaryForTest(tx.WithContext(scoped), &candidate)
			})
			// Revalidate the ORIGINAL authority after the actual owner releases.
			err = errors.Join(err, finish())
			if mode == "current" {
				require.NoError(t, err)
				require.Positive(t, headers, "manual healthy control must run the full verifier")
			} else {
				require.Error(t, err)
				if mode == "generated" {
					require.Positive(t, headers, "actual generated seal must select the refused branch")
				} else {
					require.Zero(t, headers, "invalid binding refuses before seal hydration")
				}
			}
			require.Zero(t, generatedMaterial, "manual-only authority never reads generated source material")
		})
	}
}

func TestWikiSelectedPortalManualExpiredReadBoundary(t *testing.T) {
	f := documentaccess.New(t)
	resolver := f.Portal(t)
	base := documentaccess.Key("A", 1, 1, true)
	targets, err := resolver.Resolve(base, []string{"public-two"})
	require.NoError(t, err)
	require.Len(t, targets, 1)
	var stale context.Context
	err = access.WithPortalWikiSnapshot(base, f.DB, targets, func(scoped context.Context, tx *gorm.DB, bind func(context.Context, *gorm.DB, *access.PortalKBTarget, func(context.Context, *gorm.DB) error) error) error {
		return bind(scoped, tx, targets[0], func(bound context.Context, same *gorm.DB) error {
			return access.WithPortalWikiReadTransaction(bound, same, 1, "public-two", func(read context.Context, _ *gorm.DB) error {
				require.NoError(t, access.CheckPortalWikiReadBinding(read, 1, "public-two"))
				stale = read
				return nil
			})
		})
	})
	require.NoError(t, err)
	require.NotNil(t, stale)
	require.Error(t, access.CheckPortalWikiReadBinding(stale, 1, "public-two"))
	queries := 0
	require.NoError(t, f.DB.Callback().Row().Before("gorm:row").Register("test:expired_portal_manual", func(work *gorm.DB) {
		if strings.Contains(work.Statement.SQL.String(), "AS versions,") || strings.Contains(work.Statement.SQL.String(), "FROM knowledges") {
			queries++
		}
	}))
	err = repository.WithWikiInteractiveSnapshot(repository.WithWikiInteractiveRead(stale), repository.NewWikiPageRepository(f.DB), func(scoped context.Context, _ interfaces.WikiPageRepository, tx *gorm.DB) error {
		return repository.VerifyPrivateSelectedWikiMetadataSourceForTest(tx.WithContext(scoped), &types.WikiPage{ID: "unread", TenantID: 1, KnowledgeBaseID: "public-two"})
	})
	require.Error(t, err)
	require.Zero(t, queries, "a real expired read phase cannot be reused for material or seal reads")
}
