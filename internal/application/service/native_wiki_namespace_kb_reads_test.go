package service

import (
	"context"
	"errors"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

type k1OriginalRead struct {
	interfaces.KnowledgeBaseRepository
	row   *types.KnowledgeBase
	err   error
	ctx   context.Context
	calls int
}

func (r *k1OriginalRead) GetKnowledgeBaseByID(ctx context.Context, _ string) (*types.KnowledgeBase, error) {
	r.ctx = ctx
	r.calls++
	return r.row, r.err
}

func TestNativeWikiK1OriginalServiceBodyKeepsErrorsAndDefaults(t *testing.T) {
	ctx := context.WithValue(context.Background(), struct{}{}, "unchanged context")
	cause := errors.New("ordinary original KB read failure")
	read := &k1OriginalRead{err: cause}
	s := &knowledgeBaseService{repo: read}
	row, err := s.GetKnowledgeBaseByIDOnly(ctx, "kb")
	require.Nil(t, row)
	require.Same(t, cause, err)
	require.Same(t, ctx, read.ctx)
	before := read.calls
	_, err = s.GetKnowledgeBaseByIDOnly(ctx, "")
	require.EqualError(t, err, "knowledge base ID cannot be empty")
	require.Equal(t, before, read.calls)
	read.err = nil
	read.row = &types.KnowledgeBase{ID: "kb", Type: types.KnowledgeBaseTypeFAQ}
	row, err = s.GetKnowledgeBaseByIDOnly(ctx, "kb")
	require.NoError(t, err)
	require.Same(t, read.row, row)
	require.NotNil(t, row.FAQConfig)
	require.NotEmpty(t, row.FAQConfig.IndexMode)
	read.row = nil
	row, err = s.GetKnowledgeBaseByIDOnly(ctx, "kb")
	require.NoError(t, err)
	require.Nil(t, row, "original EnsureDefaults is nil-safe; no invented panic")
}

func k1ErrorOccurrences(err, target error) int {
	if err == nil {
		return 0
	}
	n := 0
	if err == target {
		n++
	}
	switch e := err.(type) {
	case interface{ Unwrap() []error }:
		for _, child := range e.Unwrap() {
			n += k1ErrorOccurrences(child, target)
		}
	case interface{ Unwrap() error }:
		n += k1ErrorOccurrences(e.Unwrap(), target)
	}
	return n
}

func TestNativeWikiK1FinalizerUsesCompleteFinishResultOnce(t *testing.T) {
	cause := errors.New("native original finalizer cause")
	row := &types.KnowledgeBase{ID: "discard"}
	err := error(cause)
	// The actual nil-call Finish branch joins a distinct lifecycle cleanup
	// cause. No fabricated success/callback or error-string deduplication.
	finishNativeKBRead(nil, &row, &err)
	require.Nil(t, row)
	require.ErrorIs(t, err, cause)
	require.ErrorIs(t, err, access.ErrNativeWikiNamespaceExpired)
	require.Equal(t, 1, k1ErrorOccurrences(err, cause))
	require.Equal(t, 1, k1ErrorOccurrences(err, access.ErrNativeWikiNamespaceExpired))
}

func TestNativeWikiK1FinalizerPreservesPanicAndDistinctCleanup(t *testing.T) {
	value := &struct{ n int }{1}
	cause := errors.New("native cause before panic")
	row := &types.KnowledgeBase{ID: "discard"}
	err := error(cause)
	func() {
		defer func() { require.Same(t, value, recover()) }()
		defer finishNativeKBRead(nil, &row, &err)
		panic(value)
	}()
	require.Nil(t, row)
	for _, expected := range []error{cause, access.ErrNativeWikiNamespacePanic, access.ErrNativeWikiNamespaceExpired} {
		require.ErrorIs(t, err, expected)
		require.Equal(t, 1, k1ErrorOccurrences(err, expected))
	}
}
