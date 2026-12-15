package service

import (
	"context"

	"github.com/Tencent/WeKnora/internal/types"
)

// CheckKnowledgeResourceBinding carries only ownership evidence, never access.
func (s *resourceCatalog) CheckKnowledgeResourceBinding(
	ctx context.Context, tenant uint64, kb, knowledge, resource string,
) (bool, error) {
	if lookup, ok := s.repo.(interface {
		CheckKnowledgeResourceBinding(context.Context, uint64, string, string, string) (bool, error)
	}); ok {
		return lookup.CheckKnowledgeResourceBinding(ctx, tenant, kb, knowledge, resource)
	}
	return false, types.ErrAssetNotVisible
}
