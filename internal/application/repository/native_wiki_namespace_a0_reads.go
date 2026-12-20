package repository

import (
	"context"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

type NativeWikiNamespaceA0MemberRead interface {
	Get(context.Context, string, uint64) (*types.TenantMember, error)
	ListByUser(context.Context, string) ([]*types.TenantMember, error)
}

func CheckNativeWikiNamespaceA0UserRoot(original any, root *gorm.DB) error {
	r, ok := original.(*userRepository)
	if !ok || r == nil {
		return access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	return nativeA0RepositoryRoot(r.db, root)
}

func CheckNativeWikiNamespaceA0MemberRoot(original any, root *gorm.DB) error {
	r, ok := original.(*tenantMemberRepository)
	if !ok || r == nil {
		return access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	return nativeA0RepositoryRoot(r.db, root)
}

func CheckNativeWikiNamespaceA0TenantRoot(original any, root *gorm.DB) error {
	r, ok := original.(*tenantRepository)
	if !ok || r == nil {
		return access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	return nativeA0RepositoryRoot(r.db, root)
}

func nativeA0RepositoryRoot(owned, root *gorm.DB) error {
	if err := nativeWikiNamespaceRootAffinity(owned, root); err != nil {
		return err
	}
	if owned.Config != root.Config || owned.Statement.Context != root.Statement.Context || owned.Statement.SkipHooks || owned.Callback() != root.Callback() {
		return access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	return nil
}

func NewNativeWikiNamespaceA0UserRead(original any, frame *gorm.DB) (access.WebUserLookup, error) {
	r, ok := original.(*userRepository)
	if !ok || r == nil {
		return nil, access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	if err := access.CheckNativeWikiNamespaceA0RepositoryFactory(frame, r.db); err != nil {
		return nil, err
	}
	return &nativeA0UserRead{original: r, frame: frame, native: &userRepository{db: frame}}, nil
}

func NewNativeWikiNamespaceA0MemberRead(original any, frame *gorm.DB) (NativeWikiNamespaceA0MemberRead, error) {
	r, ok := original.(*tenantMemberRepository)
	if !ok || r == nil {
		return nil, access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	if err := access.CheckNativeWikiNamespaceA0RepositoryFactory(frame, r.db); err != nil {
		return nil, err
	}
	return &nativeA0MemberRead{original: r, frame: frame, native: &tenantMemberRepository{db: frame}}, nil
}

func NewNativeWikiNamespaceA0TenantRead(original any, frame *gorm.DB) (access.WebTenantLookup, error) {
	r, ok := original.(*tenantRepository)
	if !ok || r == nil {
		return nil, access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	if err := access.CheckNativeWikiNamespaceA0RepositoryFactory(frame, r.db); err != nil {
		return nil, err
	}
	return &nativeA0TenantRead{original: r, frame: frame, native: &tenantRepository{db: frame}}, nil
}

// No broad repository embedding: these facades expose only the fixed methods.
// All actual predicates/scanners/model hooks/not-found behavior remain in the
// original native repository bodies, running on the private owned frame.
type nativeA0UserRead struct {
	original *userRepository
	frame    *gorm.DB
	native   *userRepository
}

func (r *nativeA0UserRead) GetUserByID(ctx context.Context, id string) (*types.User, error) {
	if r == nil || r.original == nil {
		return nil, access.ErrNativeWikiNamespaceExpired
	}
	if err := access.CheckNativeWikiNamespaceA0RepositoryRead(r.frame, ctx, access.NativeWikiNamespaceA0Users, r.original.db); err != nil {
		return nil, err
	}
	return r.native.GetUserByID(ctx, id)
}

type nativeA0MemberRead struct {
	original *tenantMemberRepository
	frame    *gorm.DB
	native   *tenantMemberRepository
}

func (r *nativeA0MemberRead) Get(ctx context.Context, user string, tenant uint64) (*types.TenantMember, error) {
	if r == nil || r.original == nil {
		return nil, access.ErrNativeWikiNamespaceExpired
	}
	if err := access.CheckNativeWikiNamespaceA0RepositoryRead(r.frame, ctx, access.NativeWikiNamespaceA0Members, r.original.db); err != nil {
		return nil, err
	}
	return r.native.Get(ctx, user, tenant)
}

func (r *nativeA0MemberRead) ListByUser(ctx context.Context, user string) ([]*types.TenantMember, error) {
	if r == nil || r.original == nil {
		return nil, access.ErrNativeWikiNamespaceExpired
	}
	if err := access.CheckNativeWikiNamespaceA0RepositoryRead(r.frame, ctx, access.NativeWikiNamespaceA0Members, r.original.db); err != nil {
		return nil, err
	}
	return r.native.ListByUser(ctx, user)
}

type nativeA0TenantRead struct {
	original *tenantRepository
	frame    *gorm.DB
	native   *tenantRepository
}

func (r *nativeA0TenantRead) GetTenantsByIDs(ctx context.Context, ids []uint64) (map[uint64]*types.Tenant, error) {
	if r == nil || r.original == nil {
		return nil, access.ErrNativeWikiNamespaceExpired
	}
	if err := access.CheckNativeWikiNamespaceA0RepositoryRead(r.frame, ctx, access.NativeWikiNamespaceA0Tenants, r.original.db); err != nil {
		return nil, err
	}
	return r.native.GetTenantsByIDs(ctx, ids)
}
