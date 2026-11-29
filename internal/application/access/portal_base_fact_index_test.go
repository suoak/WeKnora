package access

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

type baseFactMembers struct {
	calls atomic.Int32
	row   *types.TenantMember
	err   error
}

func (s *baseFactMembers) GetMembership(context.Context, string, uint64) (*types.TenantMember, error) {
	s.calls.Add(1)
	return s.row, s.err
}

type baseFactKeys struct {
	calls atomic.Int32
	row   *types.APIKeyTenantScope
	err   error
}

func (s *baseFactKeys) GetUserMCPTenantScope(context.Context, uint64, uint64) (*types.APIKeyTenantScope, error) {
	s.calls.Add(1)
	return s.row, s.err
}

type baseFactKBs struct {
	calls atomic.Int32
	row   *types.KnowledgeBase
	err   error
}

func (s *baseFactKBs) GetKnowledgeBaseByID(context.Context, string) (*types.KnowledgeBase, error) {
	s.calls.Add(1)
	return s.row, s.err
}

func baseFactFixture() (context.Context, *baseFactMembers, *baseFactKeys, *baseFactKBs) {
	ctx, _ := candidateIdentityFixture()
	members := &baseFactMembers{
		row: &types.TenantMember{
			UserID:   "employee",
			TenantID: 1,
			Status:   types.TenantMemberStatusActive,
			Role:     types.TenantRoleViewer,
		},
	}
	pin := "exact-share"
	keys := &baseFactKeys{
		row: &types.APIKeyTenantScope{
			APIKeyID:    7,
			TenantID:    1,
			KBScopeMode: types.APIKeyKBScopeSelected,
			KnowledgeBases: []types.APIKeyKnowledgeBaseScope{
				{
					APIKeyID:        7,
					TenantID:        1,
					KnowledgeBaseID: "kb",
					SourceType:      types.APIKeyKBSourceShared,
					KBShareID:       &pin,
				},
			},
		},
	}
	kbs := &baseFactKBs{row: &types.KnowledgeBase{ID: "kb", TenantID: 1}}
	return ctx, members, keys, kbs
}

func TestPortalSetProofBaseIndexMergesReadsAndOwnsCopies(t *testing.T) {
	ctx, members, keys, kbs := baseFactFixture()
	ctx = WithPortalSnapshotReads(WithPortalSetProof(ctx))
	var wg sync.WaitGroup
	for range 24 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			m, err := portalBaseMember(ctx, members, "employee", 1)
			require.NoError(t, err)
			m.Role = types.TenantRoleOwner
			k, err := portalBaseKeyScope(ctx, keys, 7, 1)
			require.NoError(t, err)
			*k.KnowledgeBases[0].KBShareID = "mutated"
			k.KnowledgeBases = nil
			kb, err := portalBaseKB(ctx, kbs, "kb")
			require.NoError(t, err)
			kb.TenantID = 99
		}()
	}
	wg.Wait()
	require.EqualValues(t, 1, members.calls.Load())
	require.EqualValues(t, 1, keys.calls.Load())
	require.EqualValues(t, 1, kbs.calls.Load())
	require.Equal(t, types.TenantRoleViewer, members.row.Role)
	require.Equal(t, "exact-share", *keys.row.KnowledgeBases[0].KBShareID)
	require.EqualValues(t, 1, kbs.row.TenantID)
	for _, fresh := range []context.Context{
		WithoutPortalSnapshotReads(ctx),
		WithPortalSnapshotReads(WithoutPortalSnapshotReads(ctx)),
	} {
		_, err := portalBaseMember(fresh, members, "employee", 1)
		require.NoError(t, err)
		_, err = portalBaseKeyScope(fresh, keys, 7, 1)
		require.NoError(t, err)
		_, err = portalBaseKB(fresh, kbs, "kb")
		require.NoError(t, err)
	}
	require.EqualValues(t, 3, members.calls.Load())
	require.EqualValues(t, 3, keys.calls.Load())
	require.EqualValues(t, 3, kbs.calls.Load())
}

func TestPortalSetProofBaseIndexPreservesControlAndNeverCachesPrivateOwnersOrErrors(t *testing.T) {
	ctx, members, keys, kbs := baseFactFixture()
	control := WithPortalSnapshotReads(ctx)
	for range 2 {
		_, err := portalBaseKB(control, kbs, "kb")
		require.NoError(t, err)
	}
	require.EqualValues(t, 2, kbs.calls.Load())
	ctx = WithPortalSnapshotReads(WithPortalSetProof(ctx))
	kbs.row.PrivateOwnerID = "employee"
	for range 2 {
		_, err := portalBaseKB(ctx, kbs, "kb")
		require.NoError(t, err)
	}
	require.EqualValues(t, 4, kbs.calls.Load(), "positive private owner must retain its uncached guard design")
	kbs.err = errors.New("source unavailable")
	for range 2 {
		_, err := portalBaseKB(ctx, kbs, "kb")
		require.ErrorIs(t, err, kbs.err)
	}
	require.EqualValues(t, 6, kbs.calls.Load())
	members.row.Status = types.TenantMemberStatusSuspended
	keys.err = errors.New("database unavailable")
	for range 2 {
		_, err := portalBaseMember(ctx, members, "employee", 1)
		require.NoError(t, err)
		_, err = portalBaseKeyScope(ctx, keys, 7, 1)
		require.ErrorIs(t, err, keys.err)
	}
	require.EqualValues(t, 2, members.calls.Load())
	require.EqualValues(t, 2, keys.calls.Load())
}

func TestPortalSetProofBaseIndexBindsCallerKeyAndStore(t *testing.T) {
	ctx, _, _, kbs := baseFactFixture()
	ctx = WithPortalSnapshotReads(WithPortalSetProof(ctx))
	_, err := portalBaseKB(ctx, kbs, "kb")
	require.NoError(t, err)
	otherStore := &baseFactKBs{row: kbs.row}
	_, err = portalBaseKB(ctx, otherStore, "kb")
	require.NoError(t, err)
	require.EqualValues(t, 1, otherStore.calls.Load())
	key, _ := types.TenantAPIKeyScopeFromContext(ctx)
	key.KeyID++
	_, err = portalBaseKB(types.WithTenantAPIKeyScope(ctx, key), kbs, "kb")
	require.NoError(t, err)
	caller := types.CallerFromContext(ctx)
	caller.TenantID = 99
	_, err = portalBaseKB(types.WithCaller(ctx, caller), kbs, "kb")
	require.NoError(t, err)
	require.EqualValues(t, 3, kbs.calls.Load())
}

func TestPortalSetProofBaseIndexDoesNotChangeFileContainment(t *testing.T) {
	ctx, members, keys, kbs := baseFactFixture()
	ctx = WithPortalSnapshotReads(WithPortalSetProof(ctx))
	v := &LiveDocumentBaseVerifier{Members: members, Keys: keys, KBs: kbs}
	for range 2 {
		require.ErrorIs(t, v.CheckDocumentReadBase(ctx, 1, "kb", types.DocumentFile, false), ErrForbidden)
	}
	require.EqualValues(t, 2, members.calls.Load())
	require.EqualValues(t, 2, keys.calls.Load())
	require.EqualValues(t, 2, kbs.calls.Load())
}
