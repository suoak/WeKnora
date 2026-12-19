package service

import (
	"context"
	"github.com/Tencent/WeKnora/internal/application/access"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/types"
)

type nativeEnabledKnowledge struct {
	composition *nativeEnabledDocumentComposition
	core        knowledgeNamespaceReadCore
}

func (r *nativeEnabledKnowledge) GetKnowledgeByIDOnly(ctx context.Context, id string) (*types.Knowledge, error) {
	if r == nil || r.composition == nil || r.composition.service == nil {
		return nil, access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	// Original identities are checked again by the owner before each actual
	// repository admission; the original shared core retains all policy order.
	return r.core.get(ctx, id)
}

// Private acceptance/integration seam only. Ordinary public dispatch is
// unchanged; every issued native failure refuses rather than falling back.
func (s *knowledgeService) readNativeEnabledKnowledgeByID(ctx context.Context, id string) (*types.Knowledge, error) {
	composition, err := newNativeEnabledDocumentComposition(s)
	if err != nil {
		return nil, err
	}
	return repository.ReadNativeEnabledKnowledgeByID(ctx, s.repo, composition, id)
}

// readNativeEnabledKnowledgeByIDWithLedger runs the same fixed entry and
// returns a scalar-only ledger snapshot accessor for acceptance telemetry.
func (s *knowledgeService) readNativeEnabledKnowledgeByIDWithLedger(ctx context.Context, id string) (*types.Knowledge, func() access.NativeEnabledLedgerSnapshot, error) {
	composition, err := newNativeEnabledDocumentComposition(s)
	if err != nil {
		return nil, nil, err
	}
	return repository.ReadNativeEnabledKnowledgeByIDWithLedger(ctx, s.repo, composition, id)
}
