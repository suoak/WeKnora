package access

import (
	"context"
	"reflect"
	"strings"

	"github.com/Tencent/WeKnora/internal/types"
)

// PortalManifestReader is deliberately separate from the old full snapshot
// reader. Production consumers must not opt in until all tool boundaries use
// this capability. The zero value, off, legacy and missing stores deny access.
type PortalManifestReader struct {
	Enabled, PublishedDefaults bool
	MaxDocuments               int64
	Store                      types.PortalPublishedManifestStore
	Employees                  EnterpriseEmployeeVerifier
	Base                       DocumentBaseVerifier
}

// PortalManifestGrant is a request-local immutable KB preflight/fence. It is
// not a KB/member grant and has no API that manufactures document IDs.
type PortalManifestGrant struct {
	reader    *PortalManifestReader
	request   types.PortalManifestRequest
	manifest  types.PortalKBManifest
	principal types.Principal
	caller    types.Caller
	scope     types.TenantAPIKeyScope
	store     types.PortalPublishedManifestStore
}

func nilManifestDependency(value any) bool {
	if value == nil {
		return true
	}
	v := reflect.ValueOf(value)
	switch v.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return v.IsNil()
	}
	return false
}

// EvidenceKind identifies the authorization evidence for this target.
func (g *PortalManifestGrant) EvidenceKind() types.PortalEvidenceKind {
	if g == nil {
		return ""
	}
	return types.PortalEvidencePublishedManifest
}

// DocumentIDs remains a finite explicit allow-set. Empty never means whole KB.
func (g *PortalManifestGrant) DocumentIDs() []string { return []string{} }

// ReadableCount returns the readable document count for metadata only.
func (g *PortalManifestGrant) ReadableCount() int64 {
	if g == nil {
		return 0
	}
	return g.manifest.ReadableDocCount
}

// HasReadableDocuments reports whether the current evidence includes readable documents.
func (g *PortalManifestGrant) HasReadableDocuments() bool { return g.ReadableCount() > 0 }

func (r *PortalManifestReader) admission(
	ctx context.Context,
) (types.Principal, types.Caller, types.TenantAPIKeyScope, error) {
	if ctx == nil {
		return types.Principal{}, types.Caller{}, types.TenantAPIKeyScope{}, ErrForbidden
	}
	if err := ctx.Err(); err != nil {
		return types.Principal{}, types.Caller{}, types.TenantAPIKeyScope{}, err
	}
	p, present := ctx.Value(types.PrincipalContextKey).(types.Principal)
	c := types.CallerFromContext(ctx)
	s, scoped := types.TenantAPIKeyScopeFromContext(ctx)
	if r == nil ||
		!r.Enabled ||
		!r.PublishedDefaults ||
		r.MaxDocuments <= 0 ||
		nilManifestDependency(r.Store) ||
		nilManifestDependency(r.Employees) ||
		nilManifestDependency(r.Base) ||
		!present || p.Type != types.PrincipalWebUser || p.ID == "" || c.UserID != p.ID ||
		!scoped || s.KeyID == 0 || s.ScopeType != types.APIKeyScopeUserMCP || s.FullAccess ||
		s.KnowledgeBaseRestricted ||
		!s.HasCapability(types.APIKeyCapabilityRetrieve) ||
		!s.HasCapability(types.APIKeyCapabilityEnterpriseRetrieve) {
		return p, c, s, ErrForbidden
	}
	// Bind grants to a physical capability instance, never a structural value
	// or a hash shared by two different repository/driver computations.
	if v := reflect.ValueOf(r.Store); v.Kind() != reflect.Pointer || v.IsNil() {
		return p, c, s, ErrForbidden
	}
	allowed, err := r.Employees.IsEnterpriseEmployee(ctx, p.ID)
	if err != nil {
		return p, c, s, err
	}
	if !allowed {
		return p, c, s, ErrForbidden
	}
	return p, c, s, nil
}

// Authorize issues a request-bound grant after checking live publication and identity.
func (r *PortalManifestReader) Authorize(ctx context.Context, tenant uint64, kb string) (*PortalManifestGrant, error) {
	if ctx == nil {
		return nil, ErrForbidden
	}
	ctx = WithoutPortalSnapshotReads(ctx)
	p, c, s, err := r.admission(ctx)
	if err != nil {
		return nil, err
	}
	req := types.PortalManifestRequest{
		UserID:         p.ID,
		KeyID:          s.KeyID,
		TenantID:       tenant,
		CallerTenantID: c.TenantID,
		KBID:           kb,
		MaxDocuments:   r.MaxDocuments,
	}
	if !req.Valid() || strings.TrimSpace(kb) != kb {
		return nil, ErrForbidden
	}
	if err := r.Base.CheckDocumentReadBase(ctx, tenant, kb, types.DocumentRead, true); err != nil {
		return nil, err
	}
	m, err := r.Store.LoadPortalPublishedManifest(ctx, req)
	if err != nil {
		return nil, err
	}
	if !m.ValidFor(req) {
		return nil, ErrForbidden
	}
	// Employee admission may call a protected upstream resolver. It runs on
	// either side of, never inside, the short DB transaction. No network call
	// retains a DB transaction or replaces the repository's local facts.
	if _, _, _, err = r.admission(ctx); err != nil {
		return nil, err
	}
	if err := r.Base.CheckDocumentReadBase(ctx, tenant, kb, types.DocumentRead, true); err != nil {
		return nil, err
	}
	s.KnowledgeBaseIDs = append(types.StringArray{}, s.KnowledgeBaseIDs...)
	s.Capabilities = append(types.StringArray{}, s.Capabilities...)
	return &PortalManifestGrant{
		reader:    r,
		request:   req,
		manifest:  *m,
		principal: p,
		caller:    c,
		scope:     s,
		store:     r.Store,
	}, nil
}

func (g *PortalManifestGrant) freshIdentity(ctx context.Context) error {
	if g == nil || g.reader == nil {
		return ErrForbidden
	}
	p, c, s, err := g.reader.admission(ctx)
	if err != nil {
		return err
	}
	if p != g.principal || c != g.caller || !reflect.DeepEqual(s, g.scope) ||
		g.reader.MaxDocuments != g.request.MaxDocuments ||
		reflect.ValueOf(g.reader.Store) != reflect.ValueOf(g.store) {
		return ErrForbidden
	}
	return g.reader.Base.CheckDocumentReadBase(ctx, g.request.TenantID, g.request.KBID, types.DocumentRead, true)
}

// Revalidate checks current identity and publication against the original fence.
func (g *PortalManifestGrant) Revalidate(ctx context.Context) error {
	if ctx == nil {
		return ErrForbidden
	}
	ctx = WithoutPortalSnapshotReads(ctx)
	if err := g.freshIdentity(ctx); err != nil {
		return err
	}
	m, err := g.reader.Store.LoadPortalPublishedManifest(ctx, g.request)
	if err != nil {
		return err
	}
	if !m.ValidFor(g.request) || *m != g.manifest {
		return ErrForbidden
	}
	return g.freshIdentity(ctx)
}

// MatchesDocument is a LIVE authorization operation, not a lookup in the
// manifest. Missing exact scope/receipt can never satisfy this ordinary path.
func (g *PortalManifestGrant) MatchesDocument(ctx context.Context, id string) (bool, error) {
	if err := g.MatchesDocuments(ctx, []string{id}); err != nil {
		return false, err
	}
	return true, nil
}

// CheckAssetReads returns a fence for ResourceGrant.Require only after checking
// the exact persisted tuples. No download or mutation can use this path.
func (g *PortalManifestGrant) CheckAssetReads(
	ctx context.Context,
	op types.ResourceOperation,
	refs []ResourceRef,
) (string, error) {
	if ctx == nil || g == nil || (op != types.ResourceRead && op != types.ResourceRetrieve) || len(refs) == 0 ||
		len(refs) > MaxResourceAuthorizationBatch {
		return "", ErrForbidden
	}
	ids := make([]string, 0, len(refs))
	seen := make(map[string]bool, len(refs))
	for _, ref := range refs {
		if ref.TenantID != g.request.TenantID || ref.KBID != g.request.KBID ||
			ref.Destination != (ResourceDestination{}) ||
			seen[ref.KnowledgeID] {
			return "", ErrForbidden
		}
		seen[ref.KnowledgeID] = true
		ids = append(ids, ref.KnowledgeID)
	}
	ctx = WithoutPortalSnapshotReads(ctx)
	if err := g.MatchesDocuments(ctx, ids); err != nil {
		return "", err
	}
	if op == types.ResourceRetrieve {
		if err := g.reader.Base.CheckDocumentReadBase(
			ctx, g.request.TenantID, g.request.KBID, types.DocumentSearch, true,
		); err != nil {
			return "", err
		}
	}
	return g.manifest.Digest, nil
}

// MatchesDocuments requires a fresh match for every distinct requested document.
func (g *PortalManifestGrant) MatchesDocuments(ctx context.Context, ids []string) error {
	// Bound raw input too, so duplicates cannot evade the resource guard.
	if ctx == nil || len(ids) == 0 || len(ids) > MaxDocumentAllowSet {
		return ErrForbidden
	}
	unique := make([]string, 0, len(ids))
	wanted := make(map[string]bool, len(ids))
	for _, id := range ids {
		if id == "" || strings.TrimSpace(id) != id {
			return ErrForbidden
		}
		if !wanted[id] {
			wanted[id] = true
			unique = append(unique, id)
		}
	}
	ctx = WithoutPortalSnapshotReads(ctx)
	if err := g.freshIdentity(ctx); err != nil {
		return err
	}
	checked, err := g.reader.Store.CheckPortalManifestDocuments(ctx, g.request, unique)
	if err != nil {
		return err
	}
	if checked == nil || !checked.Manifest.ValidFor(g.request) || *checked.Manifest != g.manifest ||
		len(checked.MatchedIDs) != len(unique) {
		return ErrForbidden
	}
	for _, id := range checked.MatchedIDs {
		if !wanted[id] {
			return ErrForbidden
		}
		delete(wanted, id)
	}
	if len(wanted) != 0 {
		return ErrForbidden
	}
	return g.freshIdentity(ctx)
}
