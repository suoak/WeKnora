package service

import (
	"context"
	"errors"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

// Five exact native factories. These allocate readonly fixed-method facades;
// they install no callbacks, probe no schema, and copy no service or mutex.
func (s *userService) CheckNativeWikiNamespaceNRoot(root *gorm.DB) error {
	if s == nil {
		return access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	return repository.CheckNativeWikiNamespaceA0UserRoot(s.userRepo, root)
}

func (s *userService) NativeWikiNamespaceNUsers(frame *gorm.DB) (access.WebUserLookup, error) {
	if err := access.CheckNativeWikiNamespaceNService(frame, access.NativeWikiNamespaceA0Users, s, true); err != nil {
		return nil, err
	}
	read, err := repository.NewNativeWikiNamespaceNUserRead(s.userRepo, frame)
	if err != nil {
		return nil, err
	}
	return &nativeNUsers{original: s, originalRepo: s.userRepo, read: read, frame: frame}, nil
}

type nativeNUsers struct {
	original     *userService
	originalRepo any
	read         access.WebUserLookup
	frame        *gorm.DB
}

func (s *tenantMemberService) CheckNativeWikiNamespaceNRoot(root *gorm.DB) error {
	if s == nil {
		return access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	return repository.CheckNativeWikiNamespaceA0MemberRoot(s.repo, root)
}

func (s *tenantMemberService) NativeWikiNamespaceNMembers(frame *gorm.DB) (access.WebMembershipLookup, error) {
	if err := access.CheckNativeWikiNamespaceNService(frame, access.NativeWikiNamespaceA0Members, s, true); err != nil {
		return nil, err
	}
	read, err := repository.NewNativeWikiNamespaceNMemberRead(s.repo, frame)
	if err != nil {
		return nil, err
	}
	return &nativeNMembers{original: s, originalRepo: s.repo, read: read, frame: frame}, nil
}

type nativeNMembers struct {
	original     *tenantMemberService
	originalRepo any
	read         repository.NativeWikiNamespaceA0MemberRead
	frame        *gorm.DB
}

func (s *tenantService) CheckNativeWikiNamespaceNRoot(root *gorm.DB) error {
	if s == nil {
		return access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	return repository.CheckNativeWikiNamespaceA0TenantRoot(s.repo, root)
}

func (s *tenantService) NativeWikiNamespaceNTenants(frame *gorm.DB) (access.WebTenantLookup, error) {
	if err := access.CheckNativeWikiNamespaceNService(frame, access.NativeWikiNamespaceA0Tenants, s, true); err != nil {
		return nil, err
	}
	read, err := repository.NewNativeWikiNamespaceNTenantRead(s.repo, frame)
	if err != nil {
		return nil, err
	}
	return &nativeNTenants{original: s, originalRepo: s.repo, read: read, frame: frame}, nil
}

type nativeNTenants struct {
	original     *tenantService
	originalRepo any
	read         access.WebTenantLookup
	frame        *gorm.DB
}

func (s *knowledgeBaseService) CheckNativeWikiNamespaceNRoot(root *gorm.DB) error {
	if s == nil {
		return access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	return repository.CheckNativeWikiNamespaceKBRoot(s.repo, root)
}

func (s *knowledgeBaseService) NativeWikiNamespaceNKBs(frame *gorm.DB) (access.WebKnowledgeLookup, error) {
	if err := access.CheckNativeWikiNamespaceNService(frame, access.NativeWikiNamespaceKBs, s, true); err != nil {
		return nil, err
	}
	read, err := repository.NewNativeWikiNamespaceNKBRead(s.repo, frame)
	if err != nil {
		return nil, err
	}
	return &nativeNKBs{original: s, originalRepo: s.repo, read: read, frame: frame}, nil
}

type nativeNKBs struct {
	original     *knowledgeBaseService
	originalRepo any
	read         repository.NativeWikiNamespaceKBRead
	frame        *gorm.DB
}

func (s *knowledgeService) CheckNativeWikiNamespaceNRoot(root *gorm.DB) error {
	if s == nil {
		return access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	if s.documentACL == nil || s.documentACL.enabled || s.personalRecovery != nil {
		return access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	return repository.CheckNativeWikiNamespaceNDocumentRoot(s.repo, root)
}

func (s *knowledgeService) NativeWikiNamespaceNDocuments(frame *gorm.DB) (access.WebDocumentLookup, error) {
	if err := access.CheckNativeWikiNamespaceNService(frame, access.NativeWikiNamespaceDocuments, s, true); err != nil {
		return nil, err
	}
	read, err := repository.NewNativeWikiNamespaceNDocumentRead(s.repo, frame)
	if err != nil {
		return nil, err
	}
	return &nativeNDocuments{original: s, originalRepo: s.repo, read: read, frame: frame, policy: s.documentACL, reader: s.documentACL.reader}, nil
}

type nativeNDocuments struct {
	original     *knowledgeService
	originalRepo any
	read         repository.NativeWikiNamespaceNDocumentRows
	frame        *gorm.DB
	policy       *DocumentReadPolicy
	reader       *access.DocumentReader
}

func finishNativeNRead[T any](call *access.NativeWikiNamespaceA0Call, result *T, err *error) {
	value := recover()
	cause := *err
	if value != nil {
		cause = errors.Join(cause, access.ErrNativeWikiNamespacePanic)
	}
	*err = access.CompleteNativeWikiNamespaceNFacadeRead(call, cause)
	if *err != nil || value != nil {
		var empty T
		*result = empty
	}
	if value != nil {
		panic(value)
	}
}

func (f *nativeNUsers) GetUserByID(ctx context.Context, id string) (result *types.User, err error) {
	if ctx == nil {
		return result, access.ErrNativeWikiNamespaceNilContext
	}
	if err = ctx.Err(); err != nil {
		return result, err
	}
	if f == nil || f.original == nil || f.original.userRepo != f.originalRepo {
		return result, access.ErrNativeWikiNamespaceUnsupportedProfile
	}

	call, err := access.BeginNativeWikiNamespaceNFacadeRead(f.frame, ctx, access.NativeWikiNamespaceA0Users, f.original, id)
	if err != nil {
		return result, err
	}
	defer finishNativeNRead(call, &result, &err)
	result, err = nativeA0GetUser(call.ReadContext(), f.read, id)
	if err == nil {
		err = access.CheckNativeWikiNamespaceNResult(f.frame, call.ReadContext(), access.NativeWikiNamespaceA0Users, id, result)
	}
	err = errors.Join(err, access.CheckNativeWikiNamespaceNService(f.frame, access.NativeWikiNamespaceA0Users, f.original, false))
	if f.original.userRepo != f.originalRepo {
		err = errors.Join(err, access.ErrNativeWikiNamespaceUnsupportedProfile)
	}
	return
}

func (f *nativeNMembers) GetMembership(ctx context.Context, user string, tenant uint64) (result *types.TenantMember, err error) {
	if ctx == nil {
		return result, access.ErrNativeWikiNamespaceNilContext
	}
	if err = ctx.Err(); err != nil {
		return result, err
	}
	if f == nil || f.original == nil || f.original.repo != f.originalRepo {
		return result, access.ErrNativeWikiNamespaceUnsupportedProfile
	}

	call, err := access.BeginNativeWikiNamespaceNFacadeRead(f.frame, ctx, access.NativeWikiNamespaceA0Members, f.original, user)
	if err != nil {
		return result, err
	}
	defer finishNativeNRead(call, &result, &err)
	result, err = nativeA0GetMembership(call.ReadContext(), f.read, user, tenant)
	if err == nil {
		err = access.CheckNativeWikiNamespaceNResult(f.frame, call.ReadContext(), access.NativeWikiNamespaceA0Members, user, result)
	}
	err = errors.Join(err, access.CheckNativeWikiNamespaceNService(f.frame, access.NativeWikiNamespaceA0Members, f.original, false))
	if f.original.repo != f.originalRepo {
		err = errors.Join(err, access.ErrNativeWikiNamespaceUnsupportedProfile)
	}
	return
}

func (f *nativeNMembers) ListByUser(ctx context.Context, user string) (result []*types.TenantMember, err error) {
	if ctx == nil {
		return result, access.ErrNativeWikiNamespaceNilContext
	}
	if err = ctx.Err(); err != nil {
		return result, err
	}
	if f == nil || f.original == nil || f.original.repo != f.originalRepo {
		return result, access.ErrNativeWikiNamespaceUnsupportedProfile
	}

	call, err := access.BeginNativeWikiNamespaceNFacadeRead(f.frame, ctx, access.NativeWikiNamespaceA0Members, f.original, user)
	if err != nil {
		return result, err
	}
	defer finishNativeNRead(call, &result, &err)
	result, err = nativeA0ListMemberships(call.ReadContext(), f.read, user)
	if err == nil {
		err = access.CheckNativeWikiNamespaceNResult(f.frame, call.ReadContext(), access.NativeWikiNamespaceA0Members, user, result)
	}
	err = errors.Join(err, access.CheckNativeWikiNamespaceNService(f.frame, access.NativeWikiNamespaceA0Members, f.original, false))
	if f.original.repo != f.originalRepo {
		err = errors.Join(err, access.ErrNativeWikiNamespaceUnsupportedProfile)
	}
	return
}

func (f *nativeNTenants) GetTenantsByIDs(ctx context.Context, ids []uint64) (result map[uint64]*types.Tenant, err error) {
	if ctx == nil {
		return result, access.ErrNativeWikiNamespaceNilContext
	}
	if err = ctx.Err(); err != nil {
		return result, err
	}
	if f == nil || f.original == nil || f.original.repo != f.originalRepo {
		return result, access.ErrNativeWikiNamespaceUnsupportedProfile
	}

	call, err := access.BeginNativeWikiNamespaceNFacadeRead(f.frame, ctx, access.NativeWikiNamespaceA0Tenants, f.original, "")
	if err != nil {
		return result, err
	}
	defer finishNativeNRead(call, &result, &err)
	result, err = nativeA0GetTenants(call.ReadContext(), f.read, ids)
	if err == nil {
		err = access.CheckNativeWikiNamespaceNResult(f.frame, call.ReadContext(), access.NativeWikiNamespaceA0Tenants, "", result)
	}
	err = errors.Join(err, access.CheckNativeWikiNamespaceNService(f.frame, access.NativeWikiNamespaceA0Tenants, f.original, false))
	if f.original.repo != f.originalRepo {
		err = errors.Join(err, access.ErrNativeWikiNamespaceUnsupportedProfile)
	}
	return
}

func (f *nativeNKBs) GetKnowledgeBaseByIDOnly(ctx context.Context, id string) (result *types.KnowledgeBase, err error) {
	if ctx == nil {
		return result, access.ErrNativeWikiNamespaceNilContext
	}
	if err = ctx.Err(); err != nil {
		return result, err
	}
	if f == nil || f.original == nil || f.original.repo != f.originalRepo {
		return result, access.ErrNativeWikiNamespaceUnsupportedProfile
	}

	call, err := access.BeginNativeWikiNamespaceNFacadeRead(f.frame, ctx, access.NativeWikiNamespaceKBs, f.original, id)
	if err != nil {
		return result, err
	}
	defer finishNativeNRead(call, &result, &err)
	result, err = nativeKBGetByIDOnly(call.ReadContext(), f.read, id)
	if err == nil {
		err = access.CheckNativeWikiNamespaceNResult(f.frame, call.ReadContext(), access.NativeWikiNamespaceKBs, id, result)
	}
	err = errors.Join(err, access.CheckNativeWikiNamespaceNService(f.frame, access.NativeWikiNamespaceKBs, f.original, false))
	if f.original.repo != f.originalRepo {
		err = errors.Join(err, access.ErrNativeWikiNamespaceUnsupportedProfile)
	}
	return
}

func (f *nativeNDocuments) GetKnowledgeByIDOnly(ctx context.Context, id string) (result *types.Knowledge, err error) {
	if ctx == nil {
		return result, access.ErrNativeWikiNamespaceNilContext
	}
	if err = ctx.Err(); err != nil {
		return result, err
	}
	if f == nil || f.original == nil || f.original.repo != f.originalRepo {
		return result, access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	if f.original.documentACL != f.policy || f.policy != nil && f.policy.reader != f.reader || f.policy == nil || f.policy.enabled || f.original.personalRecovery != nil || types.IsKnowledgeProcessingMetadata(ctx, id) || types.IsKnowledgeDeletionMetadata(ctx, id) {
		return nil, access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	call, err := access.BeginNativeWikiNamespaceNFacadeRead(f.frame, ctx, access.NativeWikiNamespaceDocuments, f.original, id)
	if err != nil {
		return result, err
	}
	defer finishNativeNRead(call, &result, &err)
	result, err = (knowledgeNamespaceReadCore{rows: f.read, policy: f.policy}).get(call.ReadContext(), id)
	if err == nil {
		err = access.CheckNativeWikiNamespaceNResult(f.frame, call.ReadContext(), access.NativeWikiNamespaceDocuments, id, result)
	}
	err = errors.Join(err, access.CheckNativeWikiNamespaceNService(f.frame, access.NativeWikiNamespaceDocuments, f.original, false))
	if f.original.repo != f.originalRepo {
		err = errors.Join(err, access.ErrNativeWikiNamespaceUnsupportedProfile)
	}
	return
}

func (f *nativeNUsers) CheckNativeWikiNamespaceNOriginalProfile(root *gorm.DB) error {
	if f == nil || f.original == nil || f.original.userRepo != f.originalRepo {
		return access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	return repository.CheckNativeWikiNamespaceNOriginalReadProfile(f.read, root)
}

func (f *nativeNMembers) CheckNativeWikiNamespaceNOriginalProfile(root *gorm.DB) error {
	if f == nil || f.original == nil || f.original.repo != f.originalRepo {
		return access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	return repository.CheckNativeWikiNamespaceNOriginalReadProfile(f.read, root)
}

func (f *nativeNTenants) CheckNativeWikiNamespaceNOriginalProfile(root *gorm.DB) error {
	if f == nil || f.original == nil || f.original.repo != f.originalRepo {
		return access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	return repository.CheckNativeWikiNamespaceNOriginalReadProfile(f.read, root)
}

func (f *nativeNKBs) CheckNativeWikiNamespaceNOriginalProfile(root *gorm.DB) error {
	if f == nil || f.original == nil || f.original.repo != f.originalRepo {
		return access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	return repository.CheckNativeWikiNamespaceNOriginalReadProfile(f.read, root)
}

func (f *nativeNDocuments) CheckNativeWikiNamespaceNOriginalProfile(root *gorm.DB) error {
	if f == nil || f.original == nil || f.original.repo != f.originalRepo {
		return access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	if f.original.documentACL != f.policy || f.policy == nil || f.policy.enabled || f.policy.reader != f.reader || f.original.personalRecovery != nil {
		return access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	return repository.CheckNativeWikiNamespaceNOriginalReadProfile(f.read, root)
}
