package service

import (
	"context"
	"errors"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

// Unchanged native forwarding bodies shared by the original methods and A0.
func nativeA0GetUser(ctx context.Context, read access.WebUserLookup, id string) (*types.User, error) {
	return read.GetUserByID(ctx, id)
}

func nativeA0GetMembership(ctx context.Context, read repository.NativeWikiNamespaceA0MemberRead, user string, tenant uint64) (*types.TenantMember, error) {
	return read.Get(ctx, user, tenant)
}

func nativeA0ListMemberships(ctx context.Context, read repository.NativeWikiNamespaceA0MemberRead, user string) ([]*types.TenantMember, error) {
	return read.ListByUser(ctx, user)
}

func nativeA0GetTenants(ctx context.Context, read access.WebTenantLookup, ids []uint64) (map[uint64]*types.Tenant, error) {
	return read.GetTenantsByIDs(ctx, ids)
}

func (s *userService) CheckNativeWikiNamespaceA0UsersRoot(root *gorm.DB) error {
	if s == nil {
		return access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	return repository.CheckNativeWikiNamespaceA0UserRoot(s.userRepo, root)
}

func (s *tenantMemberService) CheckNativeWikiNamespaceA0MembersRoot(root *gorm.DB) error {
	if s == nil {
		return access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	return repository.CheckNativeWikiNamespaceA0MemberRoot(s.repo, root)
}

func (s *tenantService) CheckNativeWikiNamespaceA0TenantsRoot(root *gorm.DB) error {
	if s == nil {
		return access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	return repository.CheckNativeWikiNamespaceA0TenantRoot(s.repo, root)
}

func (s *userService) NativeWikiNamespaceA0Users(frame *gorm.DB) (access.WebUserLookup, error) {
	if s == nil {
		return nil, access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	if err := access.CheckNativeWikiNamespaceA0ServiceFactory(frame, access.NativeWikiNamespaceA0Users, s); err != nil {
		return nil, err
	}
	read, err := repository.NewNativeWikiNamespaceA0UserRead(s.userRepo, frame)
	if err != nil {
		return nil, err
	}
	return &nativeA0Users{original: s, originalRepo: s.userRepo, read: read, frame: frame}, nil
}

// The access factory predicate checks the service nominal identity; the exact
// repository dispatcher checks the original root privately. No DB getter is
// available from service/repository: service factory only needs its frame and
// actual service identity, so root checking belongs to its repository factory.

func (s *tenantMemberService) NativeWikiNamespaceA0Members(frame *gorm.DB) (access.WebMembershipLookup, error) {
	if s == nil {
		return nil, access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	if err := access.CheckNativeWikiNamespaceA0ServiceFactory(frame, access.NativeWikiNamespaceA0Members, s); err != nil {
		return nil, err
	}
	read, err := repository.NewNativeWikiNamespaceA0MemberRead(s.repo, frame)
	if err != nil {
		return nil, err
	}
	return &nativeA0Members{original: s, originalRepo: s.repo, read: read, frame: frame}, nil
}

func (s *tenantService) NativeWikiNamespaceA0Tenants(frame *gorm.DB) (access.WebTenantLookup, error) {
	if s == nil {
		return nil, access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	if err := access.CheckNativeWikiNamespaceA0ServiceFactory(frame, access.NativeWikiNamespaceA0Tenants, s); err != nil {
		return nil, err
	}
	read, err := repository.NewNativeWikiNamespaceA0TenantRead(s.repo, frame)
	if err != nil {
		return nil, err
	}
	return &nativeA0Tenants{original: s, originalRepo: s.repo, read: read, frame: frame}, nil
}

func finishNativeA0Read[T any](call *access.NativeWikiNamespaceA0Call, result *T, err *error) {
	panicked := recover()
	cause := *err
	if panicked != nil {
		cause = errors.Join(cause, access.ErrNativeWikiNamespacePanic)
	}
	*err = errors.Join(*err, call.Finish(cause))
	if *err != nil || panicked != nil {
		var empty T
		*result = empty
	}
	if panicked != nil {
		panic(panicked)
	}
}

type nativeA0Users struct {
	original     *userService
	originalRepo any
	read         access.WebUserLookup
	frame        *gorm.DB
}

func (f *nativeA0Users) GetUserByID(ctx context.Context, id string) (result *types.User, err error) {
	if ctx == nil {
		return nil, access.ErrNativeWikiNamespaceNilContext
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if f == nil || f.original == nil {
		return nil, access.ErrNativeWikiNamespaceExpired
	}
	if f.original.userRepo != f.originalRepo {
		return nil, access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	if err := access.CheckNativeWikiNamespaceA0ServiceRead(f.frame, access.NativeWikiNamespaceA0Users, f.original); err != nil {
		return nil, err
	}
	call, err := access.BeginNativeWikiNamespaceA0FacadeRead(f.frame, ctx, access.NativeWikiNamespaceA0Users)
	if err != nil {
		return nil, err
	}
	defer finishNativeA0Read(call, &result, &err)
	result, err = nativeA0GetUser(call.ReadContext(), f.read, id)
	err = errors.Join(err, access.CheckNativeWikiNamespaceA0ServiceRead(f.frame, access.NativeWikiNamespaceA0Users, f.original))
	if f.original.userRepo != f.originalRepo {
		err = errors.Join(err, access.ErrNativeWikiNamespaceUnsupportedProfile)
	}
	return
}

type nativeA0Members struct {
	original     *tenantMemberService
	originalRepo any
	read         repository.NativeWikiNamespaceA0MemberRead
	frame        *gorm.DB
}

func (f *nativeA0Members) GetMembership(ctx context.Context, user string, tenant uint64) (result *types.TenantMember, err error) {
	if ctx == nil {
		return nil, access.ErrNativeWikiNamespaceNilContext
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if f == nil || f.original == nil {
		return nil, access.ErrNativeWikiNamespaceExpired
	}
	if f.original.repo != f.originalRepo {
		return nil, access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	if err := access.CheckNativeWikiNamespaceA0ServiceRead(f.frame, access.NativeWikiNamespaceA0Members, f.original); err != nil {
		return nil, err
	}
	call, err := access.BeginNativeWikiNamespaceA0FacadeRead(f.frame, ctx, access.NativeWikiNamespaceA0Members)
	if err != nil {
		return nil, err
	}
	defer finishNativeA0Read(call, &result, &err)
	result, err = nativeA0GetMembership(call.ReadContext(), f.read, user, tenant)
	err = errors.Join(err, access.CheckNativeWikiNamespaceA0ServiceRead(f.frame, access.NativeWikiNamespaceA0Members, f.original))
	if f.original.repo != f.originalRepo {
		err = errors.Join(err, access.ErrNativeWikiNamespaceUnsupportedProfile)
	}
	return
}

func (f *nativeA0Members) ListByUser(ctx context.Context, user string) (result []*types.TenantMember, err error) {
	if ctx == nil {
		return nil, access.ErrNativeWikiNamespaceNilContext
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if f == nil || f.original == nil {
		return nil, access.ErrNativeWikiNamespaceExpired
	}
	if f.original.repo != f.originalRepo {
		return nil, access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	if err := access.CheckNativeWikiNamespaceA0ServiceRead(f.frame, access.NativeWikiNamespaceA0Members, f.original); err != nil {
		return nil, err
	}
	call, err := access.BeginNativeWikiNamespaceA0FacadeRead(f.frame, ctx, access.NativeWikiNamespaceA0Members)
	if err != nil {
		return nil, err
	}
	defer finishNativeA0Read(call, &result, &err)
	result, err = nativeA0ListMemberships(call.ReadContext(), f.read, user)
	err = errors.Join(err, access.CheckNativeWikiNamespaceA0ServiceRead(f.frame, access.NativeWikiNamespaceA0Members, f.original))
	if f.original.repo != f.originalRepo {
		err = errors.Join(err, access.ErrNativeWikiNamespaceUnsupportedProfile)
	}
	return
}

type nativeA0Tenants struct {
	original     *tenantService
	originalRepo any
	read         access.WebTenantLookup
	frame        *gorm.DB
}

func (f *nativeA0Tenants) GetTenantsByIDs(ctx context.Context, ids []uint64) (result map[uint64]*types.Tenant, err error) {
	if ctx == nil {
		return nil, access.ErrNativeWikiNamespaceNilContext
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if f == nil || f.original == nil {
		return nil, access.ErrNativeWikiNamespaceExpired
	}
	if f.original.repo != f.originalRepo {
		return nil, access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	if err := access.CheckNativeWikiNamespaceA0ServiceRead(f.frame, access.NativeWikiNamespaceA0Tenants, f.original); err != nil {
		return nil, err
	}
	call, err := access.BeginNativeWikiNamespaceA0FacadeRead(f.frame, ctx, access.NativeWikiNamespaceA0Tenants)
	if err != nil {
		return nil, err
	}
	defer finishNativeA0Read(call, &result, &err)
	result, err = nativeA0GetTenants(call.ReadContext(), f.read, ids)
	err = errors.Join(err, access.CheckNativeWikiNamespaceA0ServiceRead(f.frame, access.NativeWikiNamespaceA0Tenants, f.original))
	if f.original.repo != f.originalRepo {
		err = errors.Join(err, access.ErrNativeWikiNamespaceUnsupportedProfile)
	}
	return
}
