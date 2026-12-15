package service

import (
	"context"
	"errors"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
)

// A chat owner proves session ownership, not access to an organization document.
// Where bytes also have a knowledge origin, replay the existing knowledge policy
// for this issuer. A globally readable but out-of-scope source cannot justify a
// historical chat token. Independent chat uploads have no such additional origin.
func (l *AssetResourceAccessLoader) machineChatKnowledgeOrigin(
	ctx context.Context, chat *types.ResourceAccessGrant, resource *types.StoredResource,
) error {
	db := l.db.WithContext(ctx)
	bindings, err := loadResourceOwnerBindings(db, resource)
	if err != nil {
		return err
	}
	formal := false
	var denied error
	for _, binding := range bindings {
		if err := ctx.Err(); err != nil {
			return err
		}
		if binding.OwnerType == "knowledge_asset" {
			formal = true // Retention bookkeeping cannot authorize a body read.
		}
		if binding.OwnerType != types.ResourceOwnerKnowledge {
			continue
		}
		formal = true
		origin := *chat
		origin.OwnerType = types.ResourceOwnerKnowledge
		origin.OwnerID, origin.KnowledgeID = binding.OwnerID, binding.OwnerID
		origin.Operation = string(grantBindingOperation(bindings, binding))
		origin.KnowledgeBaseID, err = knowledgeBaseForGrant(db, resource.TenantID, binding.OwnerID)
		if err == nil {
			var content string
			content, origin.DocumentVersion, err = machineGrantContentEvidence(db, resource, binding.OwnerID)
			if err == nil {
				content, err = currentMachineContentHash(db, resource.TenantID, binding.OwnerID, content)
				origin.ContentHash = machineCredentialContentHash(ctx, &origin, content)
			}
		}
		if err == nil {
			// Knowledge admission never enters this chat-only helper, so this
			// reuses source/ACL/credential/agent policy without recursive fallback.
			_, err = l.machineGrantPolicy(ctx, &origin, resource)
		}
		if err == nil {
			return nil
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		if !errors.Is(err, access.ErrForbidden) && !knowledgeOwnerSourceDenied(err) &&
			!errors.Is(err, types.ErrAssetNotVisible) {
			return err // Dependency failures and cancellation cannot select another origin.
		}
		if denied == nil || !knowledgeOwnerSourceDenied(denied) && knowledgeOwnerSourceDenied(err) {
			denied = err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !formal {
		return nil
	}
	if denied != nil {
		return denied
	}
	return access.ErrForbidden
}
