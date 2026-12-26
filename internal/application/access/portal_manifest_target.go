package access

import (
	"context"

	"github.com/Tencent/WeKnora/internal/types"
)

func (t *PortalKBTarget) ManifestGrant() *PortalManifestGrant {
	if t == nil {
		return nil
	}
	return t.manifest
}
func (t *PortalKBTarget) EvidenceKind() types.PortalEvidenceKind {
	if t == nil {
		return ""
	}
	if t.manifest != nil {
		return types.PortalEvidencePublishedManifest
	}
	return types.PortalEvidenceFullSnapshot
}
func (t *PortalKBTarget) ReadableCount() int64 {
	if t == nil {
		return 0
	}
	if t.manifest != nil {
		return t.manifest.ReadableCount()
	}
	return int64(len(t.DocumentIDs()))
}
func (t *PortalKBTarget) HasReadableDocuments() bool { return t.ReadableCount() > 0 }

// Binding is server-side and can only wrap an independently issued live grant.
// It is not installed in Resolve or production composition yet: full ordinary
// retrieval/read/Wiki capability decisions must be completed as one slice.
func BindPortalManifestTarget(ctx context.Context, r *PortalMCPResolver, d PortalKBDescriptor, g *PortalManifestGrant) (*PortalKBTarget, error) {
	if ctx == nil || r == nil || !r.Enabled || !r.PublishedDefaults || g == nil || r.Manifest != g.reader || d.TenantID != g.request.TenantID || d.ID != g.request.KBID || d.Type != "document" {
		return nil, ErrForbidden
	}
	if err := g.Revalidate(ctx); err != nil {
		return nil, err
	}
	var err error
	if d.Name, err = SanitizePortalText(d.Name); err != nil {
		return nil, err
	}
	if d.SpaceName, err = SanitizePortalText(d.SpaceName); err != nil {
		return nil, err
	}
	return &PortalKBTarget{descriptor: d, resolver: r, manifest: g, principal: g.principal, caller: g.caller, credential: normalizedReadCredential(ctx)}, nil
}
