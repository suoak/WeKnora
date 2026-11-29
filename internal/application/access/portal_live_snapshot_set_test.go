package access

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

type liveSetStore struct {
	DocumentPolicyStore
	EnterprisePolicyStore
	rows         map[string]*types.EnterpriseReadSnapshot
	sets, atomic int
	err          error
	setErr       error
}

func (s *liveSetStore) LoadPublishedDocumentReadSnapshot(
	ctx context.Context,
	user string,
	key uint64,
	kb string,
) (*types.EnterpriseReadSnapshot, error) {
	return ReadPortalSnapshot(ctx, s, user, key, kb, false, true, func() (*types.EnterpriseReadSnapshot, error) {
		s.atomic++
		return clonePortalSnapshot(s.rows[kb]), s.err
	})
}

func (s *liveSetStore) LoadPublishedDocumentReadSnapshots(
	_ context.Context,
	_ string,
	_ uint64,
	ids []string,
) (map[string]*types.EnterpriseReadSnapshot, error) {
	s.sets++
	rows := map[string]*types.EnterpriseReadSnapshot{}
	for _, id := range ids {
		rows[id] = clonePortalSnapshot(s.rows[id])
	}
	if s.setErr != nil {
		return nil, s.setErr
	}
	return rows, s.err
}

type liveSetEmployee struct{}

func (liveSetEmployee) IsEnterpriseEmployee(context.Context, string) (bool, error) { return true, nil }

type liveSetBase struct {
	calls int
	deny  bool
}

func (b *liveSetBase) CheckDocumentReadBase(context.Context, uint64, string, types.DocumentOperation, bool) error {
	b.calls++
	if b.deny {
		return ErrForbidden
	}
	return nil
}

func liveSetFixture(t *testing.T) (context.Context, *liveSetStore, *liveSetBase, []*PortalKBTarget) {
	t.Helper()
	ctx, seed := candidateIdentityFixture()
	store := &liveSetStore{rows: map[string]*types.EnterpriseReadSnapshot{}}
	base := &liveSetBase{}
	reader := NewEnterprisePublicReader(
		EnterprisePublicOptions{Enabled: true, PortalPublishedDefault: true},
		store,
		liveSetEmployee{},
		nil,
	)
	resolver := &PortalMCPResolver{
		Enabled:           true,
		PublishedDefaults: true,
		Store:             store,
		Public:            reader,
		Employees:         liveSetEmployee{},
		Documents:         NewDocumentReader(true, store, base, liveSetEmployee{}),
	}
	var targets []*PortalKBTarget
	for _, id := range []string{"kb-a", "kb-b"} {
		owner := "employee"
		store.rows[id] = &types.EnterpriseReadSnapshot{
			UserID:     owner,
			UserActive: true,
			Credential: types.EnterpriseCredential{
				ID:           7,
				OwnerUserID:  &owner,
				ScopeType:    types.APIKeyScopeUserMCP,
				Capabilities: types.StringArray{"retrieve", "enterprise_retrieve"},
			},
			TenantID:        1,
			TenantActive:    true,
			PortalPublished: true,
			KBID:            id,
			KBType:          "document",
			Documents: []types.EnterpriseDocumentState{
				{
					ID:              id + "-doc",
					TenantID:        1,
					KnowledgeBaseID: id,
					Type:            "file",
					ParseStatus:     "completed",
					EnableStatus:    "enabled",
					CurrentVersion:  "published-epoch-v1:old",
				},
			},
		}
		g, err := reader.Authorize(ctx, id)
		require.NoError(t, err)
		targets = append(
			targets,
			&PortalKBTarget{
				descriptor: PortalKBDescriptor{TenantID: 1, ID: id},
				resolver:   resolver,
				principal:  seed.principal,
				caller:     seed.caller,
				credential: seed.credential,
				public:     g,
			},
		)
	}
	store.atomic = 0
	return ctx, store, base, targets
}

func TestPortalSetProofIsFreshAndStillRunsOriginalEvaluators(t *testing.T) {
	ctx, store, base, targets := liveSetFixture(t)
	ctx = WithPortalSetProof(WithPortalSnapshotReads(ctx))
	require.NoError(t, RevalidatePortalTargets(ctx, targets))
	require.Equal(t, 1, store.sets)
	require.Zero(t, store.atomic)
	require.Equal(t, 4, base.calls, "both read and search bases remain authoritative for every KB")
	base.deny = true
	require.ErrorIs(
		t,
		RevalidatePortalTargets(ctx, targets),
		ErrForbidden,
		"new membership/key/share denies must not be cached",
	)
	require.Equal(t, 2, store.sets)
}

func TestPortalSetProofNeverUsesCandidateAuthorityAtFinalBoundary(t *testing.T) {
	mutations := map[string]func(*types.EnterpriseReadSnapshot){
		"credential":  func(s *types.EnterpriseReadSnapshot) { now := time.Now(); s.Credential.RevokedAt = &now },
		"publication": func(s *types.EnterpriseReadSnapshot) { s.PortalPublished = false },
		"source-version": func(s *types.EnterpriseReadSnapshot) {
			s.Documents[0].CurrentVersion = "published-epoch-v1:new"
		},
		"source-policy": func(s *types.EnterpriseReadSnapshot) {
			s.Documents[0].Policy = types.EnterprisePolicyMCPBlocked
		},
		"space":   func(s *types.EnterpriseReadSnapshot) { s.TenantID = 99 },
		"kb":      func(s *types.EnterpriseReadSnapshot) { s.Documents[0].KnowledgeBaseID = "sibling" },
		"account": func(s *types.EnterpriseReadSnapshot) { s.UserActive = false },
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			ctx, store, _, targets := liveSetFixture(t)
			ctx = WithPortalSetProof(WithPortalSnapshotReads(ctx))
			_, err := store.LoadPublishedDocumentReadSnapshot(ctx, "employee", 7, "kb-a")
			require.NoError(t, err)
			mutate(store.rows["kb-a"])
			require.Error(t, RevalidatePortalTargets(ctx, targets))
			require.Equal(t, 1, store.sets)
		})
	}
}

func TestPortalSetProofControlAndErrors(t *testing.T) {
	ctx, store, _, targets := liveSetFixture(t)
	require.NoError(t, RevalidatePortalTargets(ctx, targets))
	require.Zero(t, store.sets)
	require.Equal(t, 2, store.atomic)
	store.setErr = ErrPortalSetProofCapacity
	require.NoError(
		t,
		RevalidatePortalTargets(WithPortalSetProof(ctx), targets),
		"capacity must retain the full original proof path",
	)
	require.Equal(t, 4, store.atomic)
	store.setErr = nil
	store.err = errors.New("database unavailable")
	require.ErrorIs(t, RevalidatePortalTargets(WithPortalSetProof(ctx), targets), store.err)
	other := types.WithPrincipal(ctx, types.Principal{Type: types.PrincipalWebUser, ID: "other"})
	require.ErrorIs(t, RevalidatePortalTargets(WithPortalSetProof(other), targets), ErrUnauthorized)
}
