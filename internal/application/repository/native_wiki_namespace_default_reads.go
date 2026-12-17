package repository

import (
	"context"
	"errors"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

type NativeWikiNamespaceNDocumentRows interface {
	GetKnowledgeByIDOnly(context.Context, string) (*types.Knowledge, error)
	GetKnowledgeByID(context.Context, uint64, string) (*types.Knowledge, error)
}

func CheckNativeWikiNamespaceNDocumentRoot(original any, root *gorm.DB) error {
	r, ok := original.(*knowledgeRepository)
	if !ok || r == nil {
		return access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	return nativeA0RepositoryRoot(r.db, root)
}

type (
	nativeNUserRead struct {
		original *userRepository
		native   *userRepository
		frame    *gorm.DB
	}
	nativeNMemberRead struct {
		original *tenantMemberRepository
		native   *tenantMemberRepository
		frame    *gorm.DB
	}
	nativeNTenantRead struct {
		original *tenantRepository
		native   *tenantRepository
		frame    *gorm.DB
	}
	nativeNKBRead struct {
		original                   *knowledgeBaseRepository
		native                     *knowledgeBaseRepository
		frame                      *gorm.DB
		clocks, documents, entries bool
	}
	nativeNDocumentRead struct {
		original *knowledgeRepository
		native   *knowledgeRepository
		frame    *gorm.DB
	}
)

func NewNativeWikiNamespaceNUserRead(original any, frame *gorm.DB) (access.WebUserLookup, error) {
	r, ok := original.(*userRepository)
	if !ok || r == nil {
		return nil, access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	if err := access.CheckNativeWikiNamespaceNRepositoryFactory(frame, r.db); err != nil {
		return nil, err
	}
	return &nativeNUserRead{r, &userRepository{db: frame}, frame}, nil
}

func NewNativeWikiNamespaceNMemberRead(original any, frame *gorm.DB) (NativeWikiNamespaceA0MemberRead, error) {
	r, ok := original.(*tenantMemberRepository)
	if !ok || r == nil {
		return nil, access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	if err := access.CheckNativeWikiNamespaceNRepositoryFactory(frame, r.db); err != nil {
		return nil, err
	}
	return &nativeNMemberRead{r, &tenantMemberRepository{db: frame}, frame}, nil
}

func NewNativeWikiNamespaceNTenantRead(original any, frame *gorm.DB) (access.WebTenantLookup, error) {
	r, ok := original.(*tenantRepository)
	if !ok || r == nil {
		return nil, access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	if err := access.CheckNativeWikiNamespaceNRepositoryFactory(frame, r.db); err != nil {
		return nil, err
	}
	return &nativeNTenantRead{r, &tenantRepository{db: frame}, frame}, nil
}

func NewNativeWikiNamespaceNKBRead(original any, frame *gorm.DB) (NativeWikiNamespaceKBRead, error) {
	r, ok := original.(*knowledgeBaseRepository)
	if !ok || r == nil {
		return nil, access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	if err := access.CheckNativeWikiNamespaceNRepositoryFactory(frame, r.db); err != nil {
		return nil, err
	}
	return &nativeNKBRead{r, &knowledgeBaseRepository{db: frame, contentClocks: r.contentClocks, contentDocuments: r.contentDocuments, contentEntries: r.contentEntries}, frame, r.contentClocks, r.contentDocuments, r.contentEntries}, nil
}

func NewNativeWikiNamespaceNDocumentRead(original any, frame *gorm.DB) (NativeWikiNamespaceNDocumentRows, error) {
	r, ok := original.(*knowledgeRepository)
	if !ok || r == nil {
		return nil, access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	if err := access.CheckNativeWikiNamespaceNRepositoryFactory(frame, r.db); err != nil {
		return nil, err
	}
	return &nativeNDocumentRead{r, &knowledgeRepository{db: frame}, frame}, nil
}

func (r *nativeNUserRead) GetUserByID(ctx context.Context, id string) (*types.User, error) {
	if err := nativeNReadShape(r); err != nil {
		return nil, err
	}

	if err := access.CheckNativeWikiNamespaceNRepositoryRead(r.frame, ctx, access.NativeWikiNamespaceA0Users, r.original.db); err != nil {
		return nil, err
	}
	selected, err := types.NativeWikiNamespaceD1Selected(r.frame, ctx)
	if err != nil {
		return nil, err
	}
	var row *types.User
	if selected {
		row, err = readD1UserByID(r.frame, ctx, id)
	} else {
		row, err = r.native.GetUserByID(ctx, id)
	}
	if check := access.CheckNativeWikiNamespaceNRepositoryRead(r.frame, ctx, access.NativeWikiNamespaceA0Users, r.original.db); check != nil {
		return nil, errors.Join(err, check)
	}
	return row, err
}

func (r *nativeNMemberRead) Get(ctx context.Context, user string, tenant uint64) (*types.TenantMember, error) {
	if err := nativeNReadShape(r); err != nil {
		return nil, err
	}

	if err := access.CheckNativeWikiNamespaceNRepositoryRead(r.frame, ctx, access.NativeWikiNamespaceA0Members, r.original.db); err != nil {
		return nil, err
	}
	selected, err := types.NativeWikiNamespaceD1Selected(r.frame, ctx)
	if err != nil {
		return nil, err
	}
	var row *types.TenantMember
	if selected {
		row, err = readD1Member(r.frame, ctx, user, tenant)
	} else {
		row, err = r.native.Get(ctx, user, tenant)
	}
	if check := access.CheckNativeWikiNamespaceNRepositoryRead(r.frame, ctx, access.NativeWikiNamespaceA0Members, r.original.db); check != nil {
		return nil, errors.Join(err, check)
	}
	return row, err
}

func (r *nativeNMemberRead) ListByUser(ctx context.Context, user string) ([]*types.TenantMember, error) {
	if err := nativeNReadShape(r); err != nil {
		return nil, err
	}

	if err := access.CheckNativeWikiNamespaceNRepositoryRead(r.frame, ctx, access.NativeWikiNamespaceA0Members, r.original.db); err != nil {
		return nil, err
	}
	selected, err := types.NativeWikiNamespaceD1Selected(r.frame, ctx)
	if err != nil {
		return nil, err
	}
	var rows []*types.TenantMember
	if selected {
		rows, err = readD1MembersByUser(r.frame, ctx, user)
	} else {
		rows, err = r.native.ListByUser(ctx, user)
	}
	if check := access.CheckNativeWikiNamespaceNRepositoryRead(r.frame, ctx, access.NativeWikiNamespaceA0Members, r.original.db); check != nil {
		return nil, errors.Join(err, check)
	}
	return rows, err
}

func (r *nativeNTenantRead) GetTenantsByIDs(ctx context.Context, ids []uint64) (map[uint64]*types.Tenant, error) {
	if err := nativeNReadShape(r); err != nil {
		return nil, err
	}

	if err := access.CheckNativeWikiNamespaceNRepositoryRead(r.frame, ctx, access.NativeWikiNamespaceA0Tenants, r.original.db); err != nil {
		return nil, err
	}
	selected, err := types.NativeWikiNamespaceD1Selected(r.frame, ctx)
	if err != nil {
		return nil, err
	}
	var rows map[uint64]*types.Tenant
	if selected {
		rows, err = readD1TenantsByIDs(r.frame, ctx, ids)
	} else {
		rows, err = r.native.GetTenantsByIDs(ctx, ids)
	}
	if check := access.CheckNativeWikiNamespaceNRepositoryRead(r.frame, ctx, access.NativeWikiNamespaceA0Tenants, r.original.db); check != nil {
		return nil, errors.Join(err, check)
	}
	return rows, err
}

func (r *nativeNKBRead) GetKnowledgeBaseByID(ctx context.Context, id string) (*types.KnowledgeBase, error) {
	if err := nativeNReadShape(r); err != nil {
		return nil, err
	}

	if r.original.contentClocks != r.clocks || r.original.contentDocuments != r.documents || r.original.contentEntries != r.entries {
		return nil, access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	if err := access.CheckNativeWikiNamespaceNRepositoryRead(r.frame, ctx, access.NativeWikiNamespaceKBs, r.original.db); err != nil {
		return nil, err
	}
	selected, err := types.NativeWikiNamespaceD1Selected(r.frame, ctx)
	if err != nil {
		return nil, err
	}
	var row *types.KnowledgeBase
	if selected {
		row, err = r.readD1KB(ctx, id)
	} else {
		row, err = r.native.GetKnowledgeBaseByID(ctx, id)
	}
	if check := access.CheckNativeWikiNamespaceNRepositoryRead(r.frame, ctx, access.NativeWikiNamespaceKBs, r.original.db); check != nil {
		return nil, errors.Join(err, check)
	}
	return row, err
}

func (r *nativeNDocumentRead) GetKnowledgeByIDOnly(ctx context.Context, id string) (*types.Knowledge, error) {
	if err := nativeNReadShape(r); err != nil {
		return nil, err
	}

	if err := access.CheckNativeWikiNamespaceNRepositoryRead(r.frame, ctx, access.NativeWikiNamespaceDocuments, r.original.db); err != nil {
		return nil, err
	}
	selected, err := types.NativeWikiNamespaceD1Selected(r.frame, ctx)
	if err != nil {
		return nil, err
	}
	var row *types.Knowledge
	if selected {
		row, err = r.readD1Document(ctx, id, nil)
	} else {
		row, err = r.native.GetKnowledgeByIDOnly(ctx, id)
	}
	if check := access.CheckNativeWikiNamespaceNRepositoryRead(r.frame, ctx, access.NativeWikiNamespaceDocuments, r.original.db); check != nil {
		return nil, errors.Join(err, check)
	}
	return row, err
}

func (r *nativeNDocumentRead) GetKnowledgeByID(ctx context.Context, tenant uint64, id string) (*types.Knowledge, error) {
	if err := nativeNReadShape(r); err != nil {
		return nil, err
	}

	if err := access.CheckNativeWikiNamespaceNRepositoryRead(r.frame, ctx, access.NativeWikiNamespaceDocuments, r.original.db); err != nil {
		return nil, err
	}
	selected, err := types.NativeWikiNamespaceD1Selected(r.frame, ctx)
	if err != nil {
		return nil, err
	}
	var row *types.Knowledge
	if selected {
		row, err = r.readD1Document(ctx, id, &tenant)
	} else {
		row, err = r.native.GetKnowledgeByID(ctx, tenant, id)
	}
	if check := access.CheckNativeWikiNamespaceNRepositoryRead(r.frame, ctx, access.NativeWikiNamespaceDocuments, r.original.db); check != nil {
		return nil, errors.Join(err, check)
	}
	return row, err
}

// Exact native read-shape pin; optional/promoted methods never authorize a DB.
func nativeNReadShape(read any) error {
	switch r := read.(type) {
	case *nativeNUserRead:
		if r == nil || r.original == nil || r.native == nil || r.native.db != r.frame {
			return access.ErrNativeWikiNamespaceUnsupportedProfile
		}
	case *nativeNMemberRead:
		if r == nil || r.original == nil || r.native == nil || r.native.db != r.frame {
			return access.ErrNativeWikiNamespaceUnsupportedProfile
		}
	case *nativeNTenantRead:
		if r == nil || r.original == nil || r.native == nil || r.native.db != r.frame {
			return access.ErrNativeWikiNamespaceUnsupportedProfile
		}
	case *nativeNKBRead:
		if r == nil || r.original == nil || r.native == nil || r.native.db != r.frame || r.original.contentClocks != r.clocks || r.original.contentDocuments != r.documents || r.original.contentEntries != r.entries || r.native.contentClocks != r.clocks || r.native.contentDocuments != r.documents || r.native.contentEntries != r.entries {
			return access.ErrNativeWikiNamespaceUnsupportedProfile
		}
	case *nativeNDocumentRead:
		if r == nil || r.original == nil || r.native == nil || r.native.db != r.frame {
			return access.ErrNativeWikiNamespaceUnsupportedProfile
		}
	default:
		return access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	return nil
}

func CheckNativeWikiNamespaceNOriginalReadProfile(read any, root *gorm.DB) error {
	if err := nativeNReadShape(read); err != nil {
		return err
	}
	switch r := read.(type) {
	case *nativeNUserRead:
		return nativeA0RepositoryRoot(r.original.db, root)
	case *nativeNMemberRead:
		return nativeA0RepositoryRoot(r.original.db, root)
	case *nativeNTenantRead:
		return nativeA0RepositoryRoot(r.original.db, root)
	case *nativeNKBRead:
		return nativeA0RepositoryRoot(r.original.db, root)
	case *nativeNDocumentRead:
		return nativeA0RepositoryRoot(r.original.db, root)
	}
	return access.ErrNativeWikiNamespaceUnsupportedProfile
}
