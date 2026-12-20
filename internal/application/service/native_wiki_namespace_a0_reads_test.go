package service

import (
	"context"
	"errors"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

type nativeA0OriginalUserRead struct {
	interfaces.UserRepository
	err error
	ctx context.Context
}

func (r *nativeA0OriginalUserRead) GetUserByID(ctx context.Context, _ string) (*types.User, error) {
	r.ctx = ctx
	return nil, r.err
}

type nativeA0OriginalMemberRead struct {
	interfaces.TenantMemberRepository
	err error
	ctx context.Context
}

func (r *nativeA0OriginalMemberRead) Get(ctx context.Context, _ string, _ uint64) (*types.TenantMember, error) {
	r.ctx = ctx
	return nil, r.err
}

func (r *nativeA0OriginalMemberRead) ListByUser(ctx context.Context, _ string) ([]*types.TenantMember, error) {
	r.ctx = ctx
	return nil, r.err
}

type nativeA0OriginalTenantRead struct {
	interfaces.TenantRepository
	err error
	ctx context.Context
}

func (r *nativeA0OriginalTenantRead) GetTenantsByIDs(ctx context.Context, _ []uint64) (map[uint64]*types.Tenant, error) {
	r.ctx = ctx
	return nil, r.err
}

func TestNativeWikiA0OriginalForwardingBodiesKeepErrorsAndContext(t *testing.T) {
	ctx := context.WithValue(context.Background(), struct{}{}, "ordinary-original-context")
	cause := errors.New("unchanged original narrow collaborator error")
	u := &nativeA0OriginalUserRead{err: cause}
	m := &nativeA0OriginalMemberRead{err: cause}
	tenant := &nativeA0OriginalTenantRead{err: cause}
	userService := &userService{userRepo: u}
	members := &tenantMemberService{repo: m}
	tenants := &tenantService{repo: tenant}
	_, err := userService.GetUserByID(ctx, "missing")
	require.Same(t, cause, err)
	require.Same(t, ctx, u.ctx)
	_, err = members.GetMembership(ctx, "missing", 1)
	require.Same(t, cause, err)
	require.Same(t, ctx, m.ctx)
	_, err = members.ListByUser(ctx, "missing")
	require.Same(t, cause, err)
	_, err = tenants.GetTenantsByIDs(ctx, nil)
	require.Same(t, cause, err)
	require.Same(t, ctx, tenant.ctx)
	// Nil/not-found behavior is inherited from the same original repository,
	// not reclassified as an A0 lifetime or permission error by these helpers.
	m.err = nil
	row, err := members.GetMembership(ctx, "missing", 1)
	require.NoError(t, err)
	require.Nil(t, row)
}

func TestNativeWikiA0ServiceFactoriesRequireAttestedConstructingFrame(t *testing.T) {
	root, foreign := nativeNamespaceServiceRoots(t)
	cases := nativeNamespaceServiceCases(root, foreign)
	u := cases[0].service.(*userService)
	m := cases[1].service.(*tenantMemberService)
	tenant := cases[2].service.(*tenantService)
	users, err := u.NativeWikiNamespaceA0Users(root)
	require.Error(t, err)
	require.Nil(t, users)
	members, err := m.NativeWikiNamespaceA0Members(root)
	require.Error(t, err)
	require.Nil(t, members)
	tenants, err := tenant.NativeWikiNamespaceA0Tenants(root)
	require.Error(t, err)
	require.Nil(t, tenants)
}
