package access

import (
	"context"
	"reflect"
	"slices"

	"github.com/Tencent/WeKnora/internal/types"
)

// WebTextTarget is a sealed union of independently issued first-party read
// grants. No IDs, request booleans or caller-implemented interfaces mint one.
type WebTextTarget struct {
	public     *WebPortalReadGrant
	member     *WebKnowledgeReadScope
	shared     *WebSharedReadGrant
	descriptor PortalKBDescriptor
	store      DocumentPolicyStore
}

// TextTarget retains the independently issued public read provenance.
func (g *WebPortalReadGrant) TextTarget() *WebTextTarget {
	if g == nil || g.resolver == nil {
		return nil
	}
	return &WebTextTarget{public: g, descriptor: g.Descriptor(), store: g.resolver.Store}
}

// NewWebMemberTextTarget binds fresh canonical metadata to an admitted member scope.
func NewWebMemberTextTarget(ctx context.Context, scope *WebKnowledgeReadScope,
	kb *types.KnowledgeBase, store DocumentPolicyStore,
) (*WebTextTarget, error) {
	if scope == nil || kb == nil || !webTextStoreMatches(scope.lookup, store) {
		return nil, ErrForbidden
	}
	if err := scope.CheckKnowledgeBase(ctx, kb.ID, kb.TenantID); err != nil {
		return nil, err
	}
	fresh, err := scope.readKBForNamespace(ctx, kb.ID)
	if err != nil || fresh == nil {
		return nil, ErrForbidden
	}
	if fresh.ID != kb.ID || fresh.TenantID != kb.TenantID || fresh.Name != kb.Name || fresh.Type != kb.Type ||
		fresh.EmbeddingModelID != kb.EmbeddingModelID ||
		!reflect.DeepEqual(fresh.IndexingStrategy, kb.IndexingStrategy) {
		return nil, ErrForbidden
	}
	kb = fresh
	strategy := kb.IndexingStrategy
	space, err := webTargetSpace(ctx, scope.workspaces, kb.TenantID)
	if err != nil {
		return nil, err
	}
	return &WebTextTarget{member: scope, store: store, descriptor: PortalKBDescriptor{
		ID: kb.ID, TenantID: kb.TenantID, Name: kb.Name, Type: kb.Type, SpaceName: space,
		EmbeddingModelID: kb.EmbeddingModelID, IndexingStrategy: &strategy,
	}}, nil
}

// TextTarget retains the exact recipient-share provenance and live owner metadata.
func (g *WebSharedReadGrant) TextTarget(ctx context.Context, store DocumentPolicyStore) (*WebTextTarget, error) {
	if g == nil || !webTextStoreMatches(g.lookup, store) {
		return nil, ErrForbidden
	}
	if _, err := g.live(ctx); err != nil {
		return nil, err
	}
	kb, err := g.loadKB(ctx)
	if err != nil {
		return nil, err
	}
	if kb == nil {
		return nil, ErrForbidden
	}
	strategy := kb.IndexingStrategy
	space, err := webTargetSpace(ctx, g.workspaces, kb.TenantID)
	if err != nil {
		return nil, err
	}
	return &WebTextTarget{shared: g, store: store, descriptor: PortalKBDescriptor{
		ID: g.kb, TenantID: g.tenant, Name: kb.Name, Type: kb.Type, SpaceName: space,
		EmbeddingModelID: kb.EmbeddingModelID, IndexingStrategy: &strategy,
	}}, nil
}

func webTargetSpace(ctx context.Context, ws *WebWorkspaceAccess, tenant uint64) (string, error) {
	if ws == nil || ws.resolver == nil || ws.resolver.Tenants == nil {
		return "", ErrForbidden
	}
	rows, err := ws.resolver.Tenants.GetTenantsByIDs(ctx, []uint64{tenant})
	if err != nil {
		return "", err
	}
	row := rows[tenant]
	if !isActiveWebTenant(row, tenant) {
		return "", ErrForbidden
	}
	return SanitizePortalOutputText(row.Name)
}

// Descriptor returns an owned copy of the admitted target metadata.
func (t *WebTextTarget) Descriptor() PortalKBDescriptor {
	if t == nil {
		return PortalKBDescriptor{}
	}
	return cloneWebTextDescriptor(t.descriptor)
}

func cloneWebTextDescriptor(d PortalKBDescriptor) PortalKBDescriptor {
	if d.IndexingStrategy != nil {
		strategy := *d.IndexingStrategy
		d.IndexingStrategy = &strategy
	}
	return d
}

// CheckStore verifies exact policy-store identity and refreshes the read grant.
func (t *WebTextTarget) CheckStore(ctx context.Context, store DocumentPolicyStore) error {
	if err := t.checkStoreBinding(store); err != nil {
		return err
	}
	return t.Revalidate(ctx)
}

func (t *WebTextTarget) checkStoreBinding(store DocumentPolicyStore) error {
	if t == nil || t.store == nil || store == nil || !reflect.TypeOf(t.store).Comparable() || t.store != store {
		return ErrForbidden
	}
	return nil
}

// DocumentsInStore checks exact store identity and the live document selection
// in one pre-read stage, avoiding a duplicate parent-only revalidation.
func (t *WebTextTarget) DocumentsInStore(ctx context.Context, store DocumentPolicyStore) (WebDocumentSelection, error) {
	if err := t.checkStoreBinding(store); err != nil {
		return WebDocumentSelection{}, err
	}
	return t.Documents(ctx)
}

// Revalidate refreshes the credential-specific read provenance without widening it.
func (t *WebTextTarget) Revalidate(ctx context.Context) error {
	if t == nil || t.store == nil {
		return ErrForbidden
	}
	if _, _, err := authenticateWebPrincipal(ctx); err != nil {
		return err
	}
	if t.public != nil {
		return t.public.Revalidate(ctx)
	}
	if t.shared != nil {
		_, err := t.shared.live(ctx)
		return err
	}
	if t.member != nil {
		return t.member.CheckKnowledgeBase(ctx, t.descriptor.ID, t.descriptor.TenantID)
	}
	return ErrForbidden
}

func webTextStoreMatches(lookup any, store DocumentPolicyStore) bool {
	source, ok := lookup.(interface{ WebPolicyStore() DocumentPolicyStore })
	if !ok || store == nil {
		return false
	}
	policy := source.WebPolicyStore()
	return policy != nil && reflect.TypeOf(policy).Comparable() && policy == store
}

// Documents returns the current bounded document selection for this target.
func (t *WebTextTarget) Documents(ctx context.Context) (WebDocumentSelection, error) {
	if t == nil || t.store == nil {
		return WebDocumentSelection{}, ErrForbidden
	}
	if _, _, err := authenticateWebPrincipal(ctx); err != nil {
		return WebDocumentSelection{}, err
	}
	if err := ctx.Err(); err != nil {
		return WebDocumentSelection{}, err
	}
	if t.public != nil {
		if err := t.public.Revalidate(ctx); err != nil {
			return WebDocumentSelection{}, err
		}
		return WebDocumentSelection{Mode: WebDocumentsSelected, IDs: t.public.DocumentIDs()}, nil
	}
	// These operations already revalidate their own concrete grant before
	// selecting documents. Do not prepend the identical parent-only operation:
	// member.Documents checks the exact KB, and shared.live is the very same
	// operation used by Revalidate. No facts survive this call or any I/O phase.
	if t.shared != nil {
		return t.shared.live(ctx)
	}
	if t.member != nil {
		return t.member.Documents(ctx, t.descriptor.ID, t.descriptor.TenantID)
	}
	return WebDocumentSelection{}, ErrForbidden
}

// CheckDocumentID checks selection, live owner/version and both subject operations.
func (t *WebTextTarget) CheckDocumentID(ctx context.Context, id string) error {
	selection, err := t.Documents(ctx)
	if err != nil {
		return err
	}
	if id == "" || selection.Mode == WebDocumentsNone ||
		selection.Mode == WebDocumentsSelected && !slices.Contains(selection.IDs, id) {
		return ErrForbidden
	}
	return t.checkSubject(ctx, id)
}

// CheckDocument verifies a canonical row against the live exact target.
func (t *WebTextTarget) CheckDocument(ctx context.Context, row *types.Knowledge) error {
	if t == nil || row == nil || row.DeletedAt.Valid || row.TenantID != t.descriptor.TenantID ||
		row.KnowledgeBaseID != t.descriptor.ID || row.EnableStatus == "disabled" ||
		row.ParseStatus == types.ParseStatusDeleting {
		return ErrForbidden
	}
	if t.member != nil {
		if t.store == nil {
			return ErrForbidden
		}
		if _, _, err := authenticateWebPrincipal(ctx); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		// The exact subject loader admits the target before its transaction
		// and revalidates after it. Keep the member's own fresh document
		// selection and immutable stamp check after that I/O, instead of also
		// running another parent-only selection immediately before the loader.
		if err := t.checkSubject(ctx, row.ID); err != nil {
			return err
		}
		return t.member.CheckDocument(ctx, row)
	}
	return t.CheckDocumentID(ctx, row.ID)
}

type webTextTargetKey struct{}

// Context installs only text retrieval provenance, never general file or write rights.
func (t *WebTextTarget) Context(ctx context.Context) (context.Context, error) {
	if err := t.Revalidate(ctx); err != nil {
		return nil, err
	}
	if t.public != nil {
		return t.public.SearchContext(ctx)
	}
	if t.member != nil {
		var err error
		ctx, err = t.member.Context(ctx)
		if err != nil {
			return nil, err
		}
	}
	return context.WithValue(types.WithExecutionTenant(ctx, t.descriptor.TenantID), webTextTargetKey{}, t), nil
}

func guardWebTextTarget(ctx context.Context, tenant uint64, kb string) (WebDocumentSelection, bool, error) {
	value := ctx.Value(webTextTargetKey{})
	if value == nil {
		return WebDocumentSelection{}, false, nil
	}
	t, ok := value.(*WebTextTarget)
	if !ok || t == nil || t.descriptor.TenantID != tenant || t.descriptor.ID != kb {
		return WebDocumentSelection{}, true, ErrForbidden
	}
	active, ok := types.TenantIDFromContext(ctx)
	if !ok || active != tenant {
		return WebDocumentSelection{}, true, ErrForbidden
	}
	s, err := t.Documents(ctx)
	return s, true, err
}
