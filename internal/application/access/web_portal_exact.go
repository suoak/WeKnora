package access

import (
	"context"

	"github.com/Tencent/WeKnora/internal/types"
)

type (
	webPortalParsedKey     struct{}
	webPortalParsedBinding struct {
		target   *WebTextTarget
		document string
	}
)

// ParsedDocumentContext binds a server-issued public grant to one parsed text
// read. It creates neither a KBAccess nor a source-file capability. Source
// integrity is independently proved by the existing exact publication issuer.
func (g *WebPortalReadGrant) ParsedDocumentContext(ctx context.Context, document string) (context.Context, error) {
	if !g.ContainsDocument(document) {
		return nil, ErrForbidden
	}
	return g.TextTarget().ParsedDocumentContext(ctx, document)
}

// ParsedDocumentContext issues only a single-document parsed-text operation.
func (t *WebTextTarget) ParsedDocumentContext(ctx context.Context, document string) (context.Context, error) {
	if t == nil || WebPortalParsedReadPresent(ctx) {
		return nil, ErrForbidden
	}
	if err := t.CheckDocumentID(ctx, document); err != nil {
		return nil, err
	}
	read, err := t.Context(ctx)
	if err != nil {
		return nil, err
	}
	return context.WithValue(read, webPortalParsedKey{}, webPortalParsedBinding{t, document}), nil
}

// WebPortalParsedReadPresent distinguishes this deliberately text-only branch
// from legacy member/MCP reads. It is not an authorization decision.
func WebPortalParsedReadPresent(ctx context.Context) bool {
	return ctx != nil && ctx.Value(webPortalParsedKey{}) != nil
}

// WebTextReadPresent is an operation restriction, never an authorization
// decision. Every new text-only context, including a malformed marker, denies
// raw files regardless of feature flags or inherited file snapshots.
func WebTextReadPresent(ctx context.Context) bool {
	return ctx != nil && (WebPortalParsedReadPresent(ctx) || types.FirstIndexedWebReadPresent(ctx) ||
		ctx.Value(webTextTargetKey{}) != nil || ctx.Value(webPortalRetrievalKey{}) != nil)
}

// CheckWebPortalParsedDocument checks the opaque binding and fresh public
// authority. A present invalid binding never falls back to legacy admission.
func CheckWebPortalParsedDocument(ctx context.Context, tenant uint64, kb, document string) (bool, error) {
	if !WebPortalParsedReadPresent(ctx) {
		return false, nil
	}
	b, ok := ctx.Value(webPortalParsedKey{}).(webPortalParsedBinding)
	if !ok || b.target == nil || document == "" || b.document != document ||
		b.target.descriptor.TenantID != tenant || b.target.descriptor.ID != kb {
		return true, ErrForbidden
	}
	if active, valid := types.TenantIDFromContext(ctx); !valid || active != tenant {
		return true, ErrForbidden
	}
	return true, b.target.CheckDocumentID(ctx, document)
}
