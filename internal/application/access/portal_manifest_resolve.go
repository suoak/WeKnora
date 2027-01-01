package access

import (
	"context"
	"errors"

	"github.com/Tencent/WeKnora/internal/types"
)

// This optional branch is not wired by production composition. The complete
// consumer/retrieval slice must be certified before configuring r.Manifest.
func (r *PortalMCPResolver) resolveManifestCandidate(
	ctx context.Context,
	d PortalKBDescriptor,
) (*PortalKBTarget, bool, error) {
	if r.Manifest == nil || !r.PublishedDefaults || !r.Manifest.Enabled || !r.Manifest.PublishedDefaults ||
		r.Manifest.MaxDocuments <= 2048 {
		return nil, false, nil
	}
	key, ok := types.TenantAPIKeyScopeFromContext(ctx)
	if !ok || !key.HasCapability(types.APIKeyCapabilityEnterpriseRetrieve) {
		return nil, false, nil
	}
	probe, ok := r.Manifest.Store.(types.PortalPublishedManifestSizeStore)
	if !ok {
		return nil, false, nil
	}
	p, _ := ctx.Value(types.PrincipalContextKey).(types.Principal)
	req := types.PortalManifestRequest{
		UserID:         p.ID,
		KeyID:          key.KeyID,
		TenantID:       d.TenantID,
		CallerTenantID: types.CallerFromContext(ctx).TenantID,
		KBID:           d.ID,
		MaxDocuments:   r.Manifest.MaxDocuments,
	}
	count, err := probe.ProbePortalManifestSize(WithoutPortalSnapshotReads(ctx), req)
	if errors.Is(err, types.ErrPortalManifestUnavailable) {
		return nil, false, nil
	}
	if err != nil {
		// A candidate's own bounded deadline is a HOLD, just like its size
		// budget. Preserve wanted so explicit selection still denies; a parent
		// deadline/cancellation must continue to abort the request.
		if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
			return nil, true, nil
		}
		return nil, true, err
	}
	if count < 0 || count > 2049 {
		return nil, true, ErrForbidden
	}
	if count <= 2048 {
		return nil, false, nil
	}
	grant, err := r.Manifest.Authorize(ctx, d.TenantID, d.ID)
	if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
		return nil, true, nil
	}
	if errors.Is(err, ErrForbidden) || errors.Is(err, ErrUnauthorized) ||
		errors.Is(err, types.ErrPrivateKnowledgeBase) ||
		errors.Is(err, types.ErrLegacySourceRestricted) {
		return nil, true, nil
	}
	if err != nil {
		return nil, true, err
	}
	target, err := BindPortalManifestTarget(ctx, r, d, grant)
	if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
		return nil, true, nil
	}
	return target, true, err
}
