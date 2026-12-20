package service

import (
	"context"
	"errors"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	fixture "github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type b2ACountedEnterpriseBase struct {
	inner *portalEnterpriseDocumentBaseRead
	calls int
}

func (r *b2ACountedEnterpriseBase) CheckEnterpriseDocumentBase(ctx context.Context, tenant uint64, kb string) error {
	if r == nil {
		panic("typed-nil enterprise collaborator must never be invoked")
	}
	r.calls++
	return r.inner.CheckEnterpriseDocumentBase(ctx, tenant, kb)
}

func TestB2AEnterpriseBaseActualTypedLegacyParity(t *testing.T) {
	for _, path := range []string{"typed", "legacy"} {
		for _, mode := range []string{"healthy", "resource_mismatch", "withdrawn", "dependency", "canceled", "membership", "key", "missing_kb", "file"} {
			t.Run(path+"/"+mode, func(t *testing.T) {
				f := fixture.New(t)
				f.PreparePublished(t)
				s := publishedServiceM7(t, f)
				require.NotNil(t, s)
				public := s.Resolver.Public
				typed := &b2ACountedEnterpriseBase{inner: &portalEnterpriseDocumentBaseRead{public: public}}
				legacyCalls := 0
				base := &access.LiveDocumentBaseVerifier{Members: publishedMembersM7{repo: repository.NewTenantMemberRepository(f.DB)}, Keys: repository.NewTenantAPIKeyRepository(f.DB).(interfaces.UserMCPAPIKeyRepository), KBs: repository.NewKnowledgeBaseRepository(f.DB)}
				if path == "typed" {
					base.EnterpriseBase = typed
				} else {
					// Exact previous production closure, preserving real authority.
					base.EnterpriseScope = func(ctx context.Context, tenant uint64, kb string) error {
						legacyCalls++
						grant, err := public.Authorize(ctx, kb)
						if err != nil {
							return err
						}
						if !grant.ResourceMatches(tenant, kb) {
							return access.ErrForbidden
						}
						return nil
					}
				}
				ctx := fixture.Key("A", 1, 1, true)
				cause := errors.New("B2-A actual snapshot dependency")
				dependencyFired := 0
				operation, kb := types.DocumentRead, "public-kb"
				switch mode {
				case "resource_mismatch":
					// Directly compare the fixed body with the old closure below;
					// the base's earlier KB-tenant check must also stay authoritative.
					require.ErrorIs(t, typed.inner.CheckEnterpriseDocumentBase(ctx, 1, kb), access.ErrForbidden)
				case "withdrawn":
					require.NoError(t, f.DB.Exec("UPDATE tenant_portal_configs SET status='draft' WHERE tenant_id=99").Error)
				case "dependency":
					require.NoError(t, f.DB.Callback().Query().Before("gorm:query").Register("test:b2a_snapshot_dependency", func(tx *gorm.DB) {
						if typed.calls+legacyCalls == 1 && tx.Statement.Table == "tenant_api_keys" {
							dependencyFired++
							_ = tx.AddError(cause)
						}
					}))
				case "canceled":
					canceled, cancel := context.WithCancel(ctx)
					cancel()
					ctx = canceled
				case "membership":
					require.NoError(t, f.DB.Exec("UPDATE tenant_members SET status='revoked' WHERE user_id='A' AND tenant_id=1").Error)
				case "key":
					require.NoError(t, f.DB.Exec("DELETE FROM api_key_tenant_scopes WHERE api_key_id=1 AND tenant_id=1").Error)
				case "missing_kb":
					kb = "missing-kb"
				case "file":
					operation = types.DocumentFile
				}
				err := base.CheckDocumentReadBase(ctx, 99, kb, operation, true)
				if mode == "healthy" || mode == "resource_mismatch" {
					require.NoError(t, err)
				} else {
					require.Error(t, err)
				}
				if mode == "dependency" {
					require.ErrorIs(t, err, cause)
					require.Equal(t, 1, dependencyFired, "actual downstream snapshot dependency must be reached after dispatch")
				}
				if mode == "canceled" {
					require.ErrorIs(t, err, context.Canceled)
				}
				calls := typed.calls + legacyCalls
				if mode == "healthy" || mode == "resource_mismatch" || mode == "withdrawn" || mode == "dependency" {
					require.Equal(t, 1, calls, "exactly one dispatch, no fallback")
				} else {
					require.Zero(t, calls, "original earlier validation stays first")
				}
			})
		}
	}
}

func TestB2AEnterpriseBaseAmbiguousAndMissingRefuse(t *testing.T) {
	f := fixture.New(t)
	f.PreparePublished(t)
	s := publishedServiceM7(t, f)
	for _, mode := range []string{"both", "missing", "typed_nil", "nil_public", "nil_receiver"} {
		t.Run(mode, func(t *testing.T) {
			counted := &b2ACountedEnterpriseBase{inner: &portalEnterpriseDocumentBaseRead{public: s.Resolver.Public}}
			legacyCalls := 0
			v := &access.LiveDocumentBaseVerifier{Members: publishedMembersM7{repo: repository.NewTenantMemberRepository(f.DB)}, Keys: repository.NewTenantAPIKeyRepository(f.DB).(interfaces.UserMCPAPIKeyRepository), KBs: repository.NewKnowledgeBaseRepository(f.DB)}
			switch mode {
			case "both":
				v.EnterpriseBase = counted
				v.EnterpriseScope = func(context.Context, uint64, string) error {
					legacyCalls++
					t.Fatal("ambiguous callback invoked")
					return nil
				}
			case "typed_nil":
				v.EnterpriseBase = (*b2ACountedEnterpriseBase)(nil)
			case "nil_public":
				v.EnterpriseBase = &portalEnterpriseDocumentBaseRead{}
			case "nil_receiver":
				var absent *portalEnterpriseDocumentBaseRead
				require.ErrorIs(t, absent.CheckEnterpriseDocumentBase(fixture.Key("A", 1, 1, true), 99, "public-kb"), access.ErrForbidden)
			}
			require.ErrorIs(t, v.CheckDocumentReadBase(fixture.Key("A", 1, 1, true), 99, "public-kb", types.DocumentRead, true), access.ErrForbidden)
			require.Zero(t, counted.calls)
			require.Zero(t, legacyCalls)
		})
	}
}

// The public constructor still accepts full enterprise mutation support. Read
// document methods alone must not satisfy its ORIGINAL published full-store gate.
type b2AReadOnlyDocumentPublicStore struct {
	access.EnterprisePolicyStore
	access.DocumentPolicyReadStore
	publishedCalls int
}

func (s *b2AReadOnlyDocumentPublicStore) LoadPublishedDocumentReadSnapshot(context.Context, string, uint64, string) (*types.EnterpriseReadSnapshot, error) {
	s.publishedCalls++
	panic("read-only document store must refuse before optional published load")
}

func TestB2APublishedOrdinaryFullStoreGateRemains(t *testing.T) {
	f := fixture.New(t)
	f.PreparePublished(t)
	s := publishedServiceM7(t, f)
	ctx := fixture.Key("A", 1, 1, true)
	rows, err := s.ReadDocument(ctx, "public-doc")
	require.NoError(t, err, "actual production typed graph remains live")
	require.NotEmpty(t, rows)
	readOnly := &b2AReadOnlyDocumentPublicStore{EnterprisePolicyStore: f.Store, DocumentPolicyReadStore: f.Store}
	public := access.NewEnterprisePublicReader(access.EnterprisePublicOptions{Enabled: true, PortalPublishedDefault: true}, readOnly, &repository.KnowHubPersonalUserVerifier{DB: f.DB}, repository.NewChunkRepository(f.DB))
	_, err = public.Authorize(ctx, "public-kb")
	require.ErrorIs(t, err, access.ErrForbidden)
	require.Zero(t, readOnly.publishedCalls)
	require.NoError(t, f.DB.Exec("UPDATE tenant_portal_configs SET status='draft' WHERE tenant_id=99").Error)
	_, err = s.ReadDocument(ctx, "public-doc")
	require.Error(t, err, "typed production graph retains live withdrawal")
}
