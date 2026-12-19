package service

import (
	"context"

	"github.com/Tencent/WeKnora/internal/application/access"

	"github.com/Tencent/WeKnora/internal/types"
)

// Only the two original read operations are shared. This is not a repository,
// source capability, callback runner, or a copy of a service containing locks.
type knowledgeNamespaceDocumentRows interface {
	GetKnowledgeByIDOnly(context.Context, string) (*types.Knowledge, error)
	GetKnowledgeByID(context.Context, uint64, string) (*types.Knowledge, error)
}
type knowledgeNamespaceMetadata interface {
	GetKnowledgeProcessingMetadata(context.Context, string) (*types.Knowledge, error)
	GetKnowledgeDeletionMetadata(context.Context, string) (*types.Knowledge, error)
}
type knowledgeNamespaceReadCore struct {
	rows     knowledgeNamespaceDocumentRows
	metadata knowledgeNamespaceMetadata
	policy   *DocumentReadPolicy
	recovery personalDispatchRunner
}

// Preserve the ordinary metadata -> exact-public -> ACL -> native order.
func (s knowledgeNamespaceReadCore) get(ctx context.Context, id string) (*types.Knowledge, error) {
	if types.IsKnowledgeProcessingMetadata(ctx, id) {
		return s.metadata.GetKnowledgeProcessingMetadata(ctx, id)
	}
	if types.IsKnowledgeDeletionMetadata(ctx, id) {
		return s.metadata.GetKnowledgeDeletionMetadata(ctx, id)
	}
	if row, exact, err := s.readExactPublicKnowledge(ctx, id); exact || err != nil {
		return row, err
	}
	if s.policy != nil && s.policy.enabled {
		row, _, err := s.readAuthorizedKnowledgeWithGrant(ctx, id)
		return row, err
	}
	return s.rows.GetKnowledgeByIDOnly(ctx, id)
}

func (s knowledgeNamespaceReadCore) readExactPublicKnowledge(ctx context.Context, id string) (*types.Knowledge, bool, error) {
	read := ctx
	_, tenant, knowledge, _, exact := types.ExactPublishedDocumentIdentity(ctx)
	if exact && knowledge != id {
		return nil, true, types.ErrExactDocumentScope
	}
	if !exact {
		var err error
		read, exact, err = s.exactPublicReadContext(ctx, id)
		if err != nil || !exact {
			return nil, exact, err
		}
		_, tenant, _, _, _ = types.ExactPublishedDocumentIdentity(read)
	}
	var row *types.Knowledge
	err := types.ReadExactPublishedPage(read, id, func(selection context.Context) error {
		var err error
		row, err = s.rows.GetKnowledgeByID(selection, tenant, id)
		return err
	})
	if err != nil {
		return nil, true, err
	}
	return row, true, nil
}

func (s knowledgeNamespaceReadCore) exactPublicReadContext(ctx context.Context, id string) (context.Context, bool, error) {
	if _, _, knowledge, _, ok := types.ExactPublishedDocumentIdentity(ctx); ok {
		if knowledge != id {
			return ctx, true, types.ErrExactDocumentScope
		}
		_, err := types.CheckExactPublishedDocumentRead(ctx)
		return ctx, true, err
	}
	if ordinaryLocalSourceRead(ctx) {
		return ctx, false, nil
	}
	p, ok := s.recovery.(*PersonalRecovery)
	if !ok {
		return ctx, false, nil
	}
	var count int64
	if err := p.service.db.WithContext(ctx).Model(&types.TaskPendingOp{}).Where(
		"scope=? AND scope_id=?", types.PersonalExactReceiptScope, id).Count(&count).Error; err != nil {
		return ctx, false, err
	}
	if count == 0 {
		var personal bool
		if err := p.service.db.WithContext(ctx).
			Raw("SELECT EXISTS(SELECT 1 FROM knowledges WHERE id=? AND channel='feishu_personal')", id).
			Scan(&personal).Error; err != nil {
			return ctx, true, err
		}
		if personal {
			var kb string
			if err := p.service.db.WithContext(ctx).Table("knowledges").Select("knowledge_base_id").
				Where("id=?", id).Scan(&kb).Error; err != nil {
				return ctx, true, err
			}
			handedOff, err := types.VerifiedSourceHandoff(p.service.db.WithContext(ctx), id, kb)
			if err != nil {
				return ctx, true, err
			}
			if !handedOff {
				if local, handled, err := p.indexedLocalReadContext(ctx, id); handled || err != nil {
					return local, handled, err
				}
				return ctx, true, errPersonalExactDocument
			}
			// A verified source handoff uses the ordinary source read policy, not
			// the stricter independent personal-file publication proof.
			// The ordinary repository still enforces private owner, ACL and source revocation.
		}
		return ctx, false, nil
	}
	guarded, err := p.exactPublishedReadContext(ctx, id)
	return guarded, true, err
}

func (s knowledgeNamespaceReadCore) readAuthorizedKnowledgeWithGrant(ctx context.Context, id string) (*types.Knowledge, *access.DocumentReadGrant, error) {
	row, grant, err := authorizeStoredDocument(ctx, s.policy, s.rows, id)
	if err != nil {
		return nil, nil, err
	}
	result, err := protectedKnowledgeProjection(row)
	if err != nil {
		return nil, nil, err
	}
	// Tags are held until tag/relation writes participate in the content epoch.
	if err = grant.RetainForOutput(ctx); err != nil {
		return nil, nil, err
	}
	if err = access.CaptureNativeEnabledGrant(ctx, grant); err != nil {
		return nil, nil, err
	}
	return result, grant, nil
}
