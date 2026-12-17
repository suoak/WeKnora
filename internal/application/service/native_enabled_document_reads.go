package service

import (
	"context"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/types"
)

// Private acceptance/integration seam only. Ordinary public dispatch is
// unchanged; every issued native failure refuses rather than falling back.
func (s *knowledgeService) readNativeEnabledKnowledgeByID(ctx context.Context, id string) (*types.Knowledge, error) {
	composition, err := newNativeEnabledDocumentComposition(s)
	if err != nil {
		return nil, err
	}
	return repository.ReadNativeEnabledKnowledgeByID(ctx, s.repo, composition, id)
}
