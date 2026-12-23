package types

import (
	"context"
	"encoding/hex"

	"gorm.io/gorm"
)

// PersonalIndexReceiptScope is the existing first-create verified index receipt
// schema. It is distinct from PersonalExactReceiptScope.
const PersonalIndexReceiptScope = "personal_index_receipt"

// FirstIndexedWebReadPresent is an operation restriction, not an authorization
// decision. It also recognizes malformed markers so raw reads fail closed.
func FirstIndexedWebReadPresent(ctx context.Context) bool {
	return ctx != nil && ctx.Value(firstIndexedWebScopeKey{}) != nil
}

// FirstIndexedWebPublicationEvidence is verified publication material from the
// server's indexed-local verifier, not a request or an authorization grant.
type FirstIndexedWebPublicationEvidence struct {
	ReceiptID                                      int64
	ResourceID, BindingID, AttemptID, ManifestHash string
	KnowledgeHash, ChunkHash, IndexHash            string
}

type (
	firstIndexedWebScopeKey struct{}
	firstIndexedWebScope    struct {
		evidence  FirstIndexedWebPublicationEvidence
		scope     ExactDocumentScope
		caller    Caller
		principal Principal
		parsed    func(context.Context) error
	}
)

// WithFirstIndexedWebDocumentRead is the internal issuer seam used ONLY after
// indexedLocalReadContext has verified a sealed parsed-Web target and actual
// receipt/file/manifest/output material. Both live verifiers run at issuance
// and every boundary; scalar evidence or a generic exact identity is not proof.
func WithFirstIndexedWebDocumentRead(ctx context.Context, evidence FirstIndexedWebPublicationEvidence,
	scope ExactDocumentScope, parsed func(context.Context) error,
) (context.Context, error) {
	principal, ok := ctx.Value(PrincipalContextKey).(Principal)
	caller := CallerFromContext(ctx)
	tenant, active := TenantIDFromContext(ctx)
	_, keyed := TenantAPIKeyScopeFromContext(ctx)
	if !ok || principal.Type != PrincipalWebUser || principal.ID == "" || principal.ID != caller.UserID ||
		keyed || !active || tenant != scope.TenantID || parsed == nil || scope.Read == nil ||
		ctx.Value(firstIndexedWebScopeKey{}) != nil || ctx.Value(exactPublishedScopeKey{}) != nil ||
		evidence.ReceiptID <= 0 || evidence.ResourceID == "" || evidence.BindingID == "" || evidence.AttemptID == "" {
		return ctx, ErrExactDocumentScope
	}
	for _, hash := range []struct {
		value  string
		length int
	}{
		{evidence.ManifestHash, 32}, {evidence.KnowledgeHash, 16}, {evidence.ChunkHash, 16}, {evidence.IndexHash, 16},
	} {
		decoded, err := hex.DecodeString(hash.value)
		if err != nil || len(decoded) != hash.length {
			return ctx, ErrExactDocumentScope
		}
	}
	if err := parsed(ctx); err != nil {
		return ctx, err
	}
	scope.Commit = func(*gorm.DB) error { return ErrExactDocumentScope }
	read, err := WithExactDocumentScope(ctx, scope)
	if err != nil {
		return ctx, err
	}
	return context.WithValue(read, firstIndexedWebScopeKey{}, firstIndexedWebScope{
		evidence: evidence, scope: scope, caller: caller, principal: principal, parsed: parsed,
	}), nil
}

// FirstIndexedWebDocumentIdentity returns a distinct, freshly verified receipt
// kind. It cannot be inferred from a generic exact publication context.
func FirstIndexedWebDocumentIdentity(
	ctx context.Context,
) (FirstIndexedWebPublicationEvidence, uint64, string, string, bool, error) {
	p, ok := ctx.Value(firstIndexedWebScopeKey{}).(firstIndexedWebScope)
	if !ok {
		if ctx.Value(firstIndexedWebScopeKey{}) != nil {
			return FirstIndexedWebPublicationEvidence{}, 0, "", "", true, ErrExactDocumentScope
		}
		return FirstIndexedWebPublicationEvidence{}, 0, "", "", false, nil
	}
	if _, err := checkFirstIndexedWebDocumentRead(ctx); err != nil {
		return FirstIndexedWebPublicationEvidence{}, 0, "", "", true, err
	}
	return p.evidence, p.scope.TenantID, p.scope.KnowledgeID, p.scope.KBID, true, nil
}

func checkFirstIndexedWebDocumentRead(ctx context.Context) (bool, error) {
	p, present := ctx.Value(firstIndexedWebScopeKey{}).(firstIndexedWebScope)
	if !present {
		if ctx.Value(firstIndexedWebScopeKey{}) != nil {
			return true, ErrExactDocumentScope
		}
		return false, nil
	}
	principal, ok := ctx.Value(PrincipalContextKey).(Principal)
	tenant, active := TenantIDFromContext(ctx)
	_, keyed := TenantAPIKeyScopeFromContext(ctx)
	boundTenant, document, kb, exact := ExactDocumentIdentity(ctx)
	if ctx.Value(exactPublishedScopeKey{}) != nil || !ok || principal != p.principal || keyed ||
		!active || tenant != p.scope.TenantID || CallerFromContext(ctx) != p.caller ||
		!exact || boundTenant != tenant || document != p.scope.KnowledgeID || kb != p.scope.KBID ||
		p.evidence.ReceiptID <= 0 || p.scope.Read == nil || p.parsed == nil {
		return true, ErrExactDocumentScope
	}
	if err := p.parsed(ctx); err != nil {
		return true, err
	}
	return true, p.scope.Read(ctx)
}
