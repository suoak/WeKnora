package access

import (
	"context"

	"github.com/Tencent/WeKnora/internal/types"
)

type webPortalParsedKey struct{}
type webPortalParsedBinding struct {
	grant    *WebPortalReadGrant
	document string
}

// ParsedDocumentContext binds a server-issued public grant to one parsed text
// read. It creates neither a KBAccess nor a source-file capability. Source
// integrity is independently proved by the existing exact publication issuer.
func (g *WebPortalReadGrant) ParsedDocumentContext(ctx context.Context, document string) (context.Context, error) {
	if !g.ContainsDocument(document) || WebPortalParsedReadPresent(ctx) {
		return nil, ErrForbidden
	}
	read, err := g.SearchContext(ctx)
	if err != nil {
		return nil, err
	}
	return context.WithValue(read, webPortalParsedKey{}, webPortalParsedBinding{g, document}), nil
}

// WebPortalParsedReadPresent distinguishes this deliberately text-only branch
// from legacy member/MCP reads. It is not an authorization decision.
func WebPortalParsedReadPresent(ctx context.Context) bool {
	return ctx != nil && ctx.Value(webPortalParsedKey{}) != nil
}

// CheckWebPortalParsedDocument checks the opaque binding and fresh public
// authority. A present invalid binding never falls back to legacy admission.
func CheckWebPortalParsedDocument(ctx context.Context, tenant uint64, kb, document string) (bool, error) {
	if !WebPortalParsedReadPresent(ctx) {
		return false, nil
	}
	b, ok := ctx.Value(webPortalParsedKey{}).(webPortalParsedBinding)
	if !ok || b.grant == nil || document == "" || b.document != document ||
		b.grant.TenantID() != tenant || b.grant.KBID() != kb || !b.grant.ContainsDocument(document) {
		return true, ErrForbidden
	}
	if active, valid := types.TenantIDFromContext(ctx); !valid || active != tenant {
		return true, ErrForbidden
	}
	return true, b.grant.Revalidate(ctx)
}
