package access

import (
	"context"

	"github.com/Tencent/WeKnora/internal/types"
)

// ManifestGrant returns the live manifest capability, or nil for finite targets.
func (t *PortalKBTarget) ManifestGrant() *PortalManifestGrant {
	if t == nil {
		return nil
	}
	return t.manifest
}

// EvidenceKind identifies the authorization evidence for this target.
func (t *PortalKBTarget) EvidenceKind() types.PortalEvidenceKind {
	if t == nil {
		return ""
	}
	if t.manifest != nil {
		return types.PortalEvidencePublishedManifest
	}
	return types.PortalEvidenceFullSnapshot
}

// ReadableCount returns the readable document count for metadata only.
func (t *PortalKBTarget) ReadableCount() int64 {
	if t == nil {
		return 0
	}
	if t.manifest != nil {
		return t.manifest.ReadableCount()
	}
	return int64(len(t.DocumentIDs()))
}

// HasReadableDocuments reports whether the current evidence includes readable documents.
func (t *PortalKBTarget) HasReadableDocuments() bool { return t.ReadableCount() > 0 }

// BindPortalManifestTarget binds a revalidated grant to its matching KB descriptor.
func BindPortalManifestTarget(
	ctx context.Context,
	r *PortalMCPResolver,
	d PortalKBDescriptor,
	g *PortalManifestGrant,
) (*PortalKBTarget, error) {
	if ctx == nil || r == nil || !r.Enabled || !r.PublishedDefaults || g == nil || r.Manifest != g.reader ||
		d.TenantID != g.request.TenantID ||
		d.ID != g.request.KBID ||
		d.Type != "document" {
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
	return &PortalKBTarget{
		descriptor: d,
		resolver:   r,
		manifest:   g,
		principal:  g.principal,
		caller:     g.caller,
		credential: normalizedReadCredential(ctx),
	}, nil
}
