package access

import (
	"context"
	"reflect"
	"slices"

	"github.com/Tencent/WeKnora/internal/types"
)

// WebSharedReadGrant carries an exact organization share through an actually
// admitted recipient workspace. The recipient role is never installed in Caller.
type WebSharedReadGrant struct {
	workspaces *WebWorkspaceAccess
	recipient  uint64
	kb         string
	tenant     uint64
	lookup     WebKnowledgeLookup
	shares     KBShareLookup
	policy     WebKnowledgePolicy
	selection  WebDocumentSelection
}

// ResolveWebSharedRead admits an exact share through an actually granted recipient workspace.
func ResolveWebSharedRead(ctx context.Context, ws *WebWorkspaceAccess, recipient uint64,
	kb *types.KnowledgeBase, lookup WebKnowledgeLookup, shares KBShareLookup, policy WebKnowledgePolicy,
) (*WebSharedReadGrant, error) {
	if ws == nil || kb == nil || lookup == nil || shares == nil || !ws.AllowsKnowledgeBaseFilter(kb.ID) {
		return nil, ErrForbidden
	}
	g := &WebSharedReadGrant{
		workspaces: ws, recipient: recipient, kb: kb.ID, tenant: kb.TenantID,
		lookup: lookup, shares: shares, policy: policy,
	}
	selection, err := g.live(ctx)
	if err != nil {
		return nil, err
	}
	g.selection = selection
	return g, nil
}

func (g *WebSharedReadGrant) live(ctx context.Context) (WebDocumentSelection, error) {
	if g == nil || g.workspaces == nil || g.lookup == nil || g.shares == nil {
		return WebDocumentSelection{}, ErrForbidden
	}
	ctx = WithoutPortalSnapshotReads(ctx)
	if _, _, _, err := g.PolicyBinding(ctx); err != nil {
		return WebDocumentSelection{}, err
	}
	kb, err := g.loadKB(ctx)
	if err != nil {
		return WebDocumentSelection{}, err
	}
	if kb == nil || kb.TenantID != g.tenant || kb.ID != g.kb || kb.IsTemporary || kb.DeletedAt.Valid ||
		kb.PrivateOwnerID != "" && kb.PrivateOwnerID != g.workspaces.Caller().UserID {
		return WebDocumentSelection{}, ErrForbidden
	}
	selection := WebDocumentSelection{Mode: WebDocumentsInherit}
	if g.policy != nil {
		if err = g.policy.CheckKnowledgeBaseRead(ctx, g.workspaces.Caller(), kb); err != nil {
			return WebDocumentSelection{}, err
		}
		selection, err = g.policy.ResolveDocuments(ctx, g.workspaces.Caller(), kb)
		if err != nil {
			return WebDocumentSelection{}, err
		}
	}
	selection.IDs = slices.Clone(selection.IDs)
	slices.Sort(selection.IDs)
	switch selection.Mode {
	case WebDocumentsInherit, WebDocumentsNone:
		if len(selection.IDs) != 0 {
			return WebDocumentSelection{}, ErrForbidden
		}
	case WebDocumentsSelected:
		for _, id := range selection.IDs {
			if id == "" {
				return WebDocumentSelection{}, ErrForbidden
			}
		}
		if len(selection.IDs) == 0 {
			selection.Mode = WebDocumentsNone
		}
	default:
		return WebDocumentSelection{}, ErrForbidden
	}
	if g.selection.Mode != "" && !reflect.DeepEqual(selection, g.selection) {
		// A request never silently adopts newly granted or changed entitlements.
		return WebDocumentSelection{}, ErrForbidden
	}
	return selection, nil
}

// PolicyBinding is consumed only by a typed, metadata-only repository reader.
// It rechecks actual recipient membership and a fresh org-share evaluation.
func (g *WebSharedReadGrant) PolicyBinding(ctx context.Context) (uint64, string, string, error) {
	if g == nil || g.workspaces == nil || g.shares == nil {
		return 0, "", "", ErrForbidden
	}
	if err := g.workspaces.Revalidate(ctx); err != nil {
		return 0, "", "", err
	}
	workspace, ok := g.workspaces.Workspace(g.recipient)
	if !ok || !workspace.ReadOnly() {
		return 0, "", "", ErrForbidden
	}
	allowed, err := NewKBSharePermissions(ctx, g.shares, g.recipient, workspace.Role()).Check(g.kb, types.OrgRoleViewer)
	if err != nil {
		return 0, "", "", err
	}
	if !allowed {
		return 0, "", "", ErrForbidden
	}
	source, ok := g.lookup.(interface {
		CheckWebShareSource(context.Context, uint64, string, uint64) error
	})
	if !ok {
		return 0, "", "", ErrForbidden
	}
	if err := source.CheckWebShareSource(ctx, g.tenant, g.kb, g.recipient); err != nil {
		return 0, "", "", err
	}
	return g.tenant, g.kb, g.workspaces.Caller().UserID, nil
}

func (g *WebSharedReadGrant) loadKB(ctx context.Context) (*types.KnowledgeBase, error) {
	if typed, ok := g.lookup.(interface {
		LoadWebSharedPolicyKB(context.Context, *WebSharedReadGrant) (*types.KnowledgeBase, error)
	}); ok {
		return typed.LoadWebSharedPolicyKB(ctx, g)
	}
	return g.lookup.GetKnowledgeBaseByIDOnly(ctx, g.kb)
}
