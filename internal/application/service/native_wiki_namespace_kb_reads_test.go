package service

import (
	"context"
	"errors"
	"testing"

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
