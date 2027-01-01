package repository

import (
	"context"
	"errors"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

type NativeWikiNamespaceKBRead interface {
	GetKnowledgeBaseByID(context.Context, string) (*types.KnowledgeBase, error)
}

func CheckNativeWikiNamespaceKBRoot(original any, root *gorm.DB) error {
	r, ok := original.(*knowledgeBaseRepository)
	if !ok || r == nil {
		return access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	return nativeA0RepositoryRoot(r.db, root)
}

type nativeKBRead struct {
	original                   *knowledgeBaseRepository
	native                     *knowledgeBaseRepository
	frame                      *gorm.DB
	clocks, documents, entries bool
}

// Deny-only exact native binding check, also used after service EnsureDefaults.
// No optional method promotion, read callback, DB getter or approval is exposed.
func CheckNativeWikiNamespaceKBReadBinding(read NativeWikiNamespaceKBRead, ctx context.Context) error {
	if ctx == nil {
		return access.ErrNativeWikiNamespaceNilContext
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	r, ok := read.(*nativeKBRead)
	if !ok || r == nil || r.original == nil {
		return access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	if r.original.contentClocks != r.clocks || r.original.contentDocuments != r.documents || r.original.contentEntries != r.entries {
		return access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	return access.CheckNativeWikiNamespaceA0RepositoryRead(r.frame, ctx, access.NativeWikiNamespaceKBs, r.original.db)
}

func NewNativeWikiNamespaceKBRead(original any, frame *gorm.DB) (NativeWikiNamespaceKBRead, error) {
	r, ok := original.(*knowledgeBaseRepository)
	if !ok || r == nil {
		return nil, access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	if err := access.CheckNativeWikiNamespaceA0RepositoryFactory(frame, r.db); err != nil {
		return nil, err
	}
	return &nativeKBRead{original: r, frame: frame, clocks: r.contentClocks, documents: r.contentDocuments, entries: r.contentEntries, native: &knowledgeBaseRepository{db: frame, contentClocks: r.contentClocks, contentDocuments: r.contentDocuments, contentEntries: r.contentEntries}}, nil
}

func (r *nativeKBRead) GetKnowledgeBaseByID(
	ctx context.Context, id string,
) (result *types.KnowledgeBase, resultErr error) {
	defer func() { resultErr = access.RequireStreamProofReadObservation(resultErr) }()
	if ctx == nil {
		return nil, access.ErrNativeWikiNamespaceNilContext
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r == nil || r.original == nil {
		return nil, access.ErrNativeWikiNamespaceExpired
	}
	if err := CheckNativeWikiNamespaceKBReadBinding(r, ctx); err != nil {
		return nil, err
	}
	row, err := r.native.GetKnowledgeBaseByID(ctx, id)
	if checkErr := CheckNativeWikiNamespaceKBReadBinding(r, ctx); checkErr != nil {
		return nil, errors.Join(err, checkErr)
	}
	return row, err
}
