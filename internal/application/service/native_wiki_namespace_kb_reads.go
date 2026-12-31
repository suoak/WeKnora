package service

import (
	"context"
	"errors"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

func nativeKBGetByIDOnly(ctx context.Context, read repository.NativeWikiNamespaceKBRead, id string) (*types.KnowledgeBase, error) {
	if id == "" {
		logger.Error(ctx, "Knowledge base ID is empty")
		return nil, errors.New("knowledge base ID cannot be empty")
	}
	kb, err := read.GetKnowledgeBaseByID(ctx, id)
	if err != nil {
		err = access.ObserveStreamProofReadError(err)
		logger.ErrorWithFields(ctx, err, map[string]interface{}{"knowledge_base_id": id})
		return nil, err
	}
	kb.EnsureDefaults()
	return kb, nil
}

func (s *knowledgeBaseService) CheckNativeWikiNamespaceKBRoot(root *gorm.DB) error {
	if s == nil {
		return access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	return repository.CheckNativeWikiNamespaceKBRoot(s.repo, root)
}

func (s *knowledgeBaseService) NativeWikiNamespaceKBs(frame *gorm.DB) (access.WebKnowledgeLookup, error) {
	if s == nil {
		return nil, access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	if err := access.CheckNativeWikiNamespaceKBService(frame, s, true); err != nil {
		return nil, err
	}
	read, err := repository.NewNativeWikiNamespaceKBRead(s.repo, frame)
	if err != nil {
		return nil, err
	}
	return &nativeKBServiceRead{s, s.repo, read, frame}, nil
}

type nativeKBServiceRead struct {
	original     *knowledgeBaseService
	originalRepo any
	read         repository.NativeWikiNamespaceKBRead
	frame        *gorm.DB
}

func finishNativeKBRead(call *access.NativeWikiNamespaceA0Call, result **types.KnowledgeBase, err *error) {
	panicked := recover()
	cause := *err
	if panicked != nil {
		cause = errors.Join(cause, access.ErrNativeWikiNamespacePanic)
	}
	// Finish returns the complete native cause plus its cleanup causes. Joining
	// the input again duplicates it (including the native empty-ID message).
	*err = call.Finish(cause)
	if *err != nil || panicked != nil {
		*result = nil
	}
	if panicked != nil {
		panic(panicked)
	}
}

func (f *nativeKBServiceRead) GetKnowledgeBaseByIDOnly(ctx context.Context, id string) (result *types.KnowledgeBase, err error) {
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
	call, err := access.BeginNativeWikiNamespaceKBFacadeRead(f.frame, ctx, f.original, id)
	if err != nil {
		return nil, err
	}
	defer finishNativeKBRead(call, &result, &err)
	if err = repository.CheckNativeWikiNamespaceKBReadBinding(f.read, call.ReadContext()); err != nil {
		return nil, err
	}
	result, err = nativeKBGetByIDOnly(call.ReadContext(), f.read, id)
	err = errors.Join(err, repository.CheckNativeWikiNamespaceKBReadBinding(f.read, call.ReadContext()))
	err = errors.Join(err, access.CheckNativeWikiNamespaceKBService(f.frame, f.original, false))
	if err == nil {
		err = access.CheckNativeWikiNamespaceKBResult(f.frame, call.ReadContext(), result)
	}
	if f.original.repo != f.originalRepo {
		err = errors.Join(err, access.ErrNativeWikiNamespaceUnsupportedProfile)
	}
	return
}
