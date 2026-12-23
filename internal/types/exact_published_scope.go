package types

import (
	"bytes"
	"context"
	"encoding/json"
	"sync/atomic"

	"gorm.io/gorm"
)

// ReadExactPublishedPage validates a bounded repository read before selecting
// any body and again before returning it. Row hooks retain the exact identity,
// without performing expensive integrity checks for every row in the same page.
// The temporary capability expires when read returns and never grants writes.
func ReadExactPublishedPage(ctx context.Context, knowledge string, read func(context.Context) error) error {
	proof, exact := ctx.Value(exactPublishedScopeKey{}).(exactPublishedScope)
	if ctx.Value(firstIndexedWebScopeKey{}) != nil {
		if _, err := checkFirstIndexedWebDocumentRead(ctx); err != nil {
			return err
		}
	}
	if first, ok := ctx.Value(firstIndexedWebScopeKey{}).(firstIndexedWebScope); ok {
		if exact {
			return ErrExactDocumentScope
		}
		proof, exact = exactPublishedScope{receipt: first.evidence.ReceiptID, scope: first.scope}, true
	}
	if !exact {
		return read(ctx)
	}
	if knowledge != proof.scope.KnowledgeID {
		return ErrExactDocumentScope
	}
	if _, err := CheckExactPublishedDocumentRead(ctx); err != nil {
		return err
	}
	var active atomic.Bool
	active.Store(true)
	defer active.Store(false)
	caller := CallerFromContext(ctx)
	principal, principalOK := ctx.Value(PrincipalContextKey).(Principal)
	credentialIdentity := func(current context.Context) ([]byte, error) {
		return json.Marshal([]any{current.Value(TenantAPIKeyScopeContextKey), current.Value(AuditAPIKeyContextKey)})
	}
	credentials, err := credentialIdentity(ctx)
	if err != nil {
		return ErrExactDocumentScope
	}
	userID, hasUserID := UserIDFromContext(ctx)
	user, hasUser := ctx.Value(UserContextKey).(*User)
	contextUser := ""
	if hasUser && user != nil {
		contextUser = user.ID
	}
	scope := proof.scope
	scope.Commit = func(*gorm.DB) error { return ErrExactDocumentScope }
	scope.Read = func(current context.Context) error {
		tenant, ok := TenantIDFromContext(current)
		currentPrincipal, currentPrincipalOK := current.Value(PrincipalContextKey).(Principal)
		currentCredentials, credentialErr := credentialIdentity(current)
		currentUserID, currentHasUserID := UserIDFromContext(current)
		currentUser, currentHasUser := current.Value(UserContextKey).(*User)
		currentContextUser := ""
		if currentHasUser && currentUser != nil {
			currentContextUser = currentUser.ID
		}
		if !active.Load() || !ok || tenant != scope.TenantID ||
			CallerFromContext(
				current,
			) != caller || !principalOK || !currentPrincipalOK || currentPrincipal != principal ||
			credentialErr != nil || !bytes.Equal(currentCredentials, credentials) ||
			currentHasUserID != hasUserID || currentUserID != userID ||
			currentHasUser != hasUser || currentContextUser != contextUser {
			return ErrExactDocumentScope
		}
		return current.Err()
	}
	page := context.WithValue(ctx, exactDocumentScopeKey{}, scope)
	if first, ok := ctx.Value(firstIndexedWebScopeKey{}).(firstIndexedWebScope); ok {
		first.scope = scope
		first.parsed = scope.Read
		page = context.WithValue(page, firstIndexedWebScopeKey{}, first)
	} else {
		page = context.WithValue(page, exactPublishedScopeKey{}, exactPublishedScope{proof.receipt, scope})
	}
	if err := read(page); err != nil {
		return err
	}
	_, err = CheckExactPublishedDocumentRead(ctx)
	return err
}

// ParsedPublicationReadTarget recognizes the two distinct read-only publication
// kinds for bounded repository paging. It never issues either publication kind
// and cannot select a receipt's SQL policy; the native driver retains that job.
func ParsedPublicationReadTarget(ctx context.Context) (uint64, string, string, bool, error) {
	if FirstIndexedWebReadPresent(ctx) {
		_, tenant, document, kb, _, err := FirstIndexedWebDocumentIdentity(ctx)
		return tenant, document, kb, true, err
	}
	_, tenant, document, kb, exact := ExactPublishedDocumentIdentity(ctx)
	if !exact {
		return 0, "", "", false, nil
	}
	// Identity extraction conveys no authority. Existing exact/MCP readers
	// retain their original pre/post checks in ReadExactPublishedPage.
	return tenant, document, kb, true, nil
}

type exactPublishedScopeKey struct{}

type exactPublishedScope struct {
	receipt int64
	scope   ExactDocumentScope
}

// WithExactPublishedDocumentRead is a server-issued, read-only capability.
// The issuer must independently verify the viewer, local file binding, published
// version and database output fingerprints. Worker scopes never imply this.
func WithExactPublishedDocumentRead(
	ctx context.Context, receipt int64, scope ExactDocumentScope,
) (context.Context, error) {
	if receipt <= 0 {
		return ctx, ErrExactDocumentScope
	}
	scope.Commit = func(*gorm.DB) error { return ErrExactDocumentScope }
	guarded, err := WithExactDocumentScope(ctx, scope)
	if err != nil {
		return ctx, err
	}
	return context.WithValue(guarded, exactPublishedScopeKey{}, exactPublishedScope{receipt, scope}), nil
}

// ExactPublishedDocumentIdentity returns the bound receipt and document identity.
func ExactPublishedDocumentIdentity(ctx context.Context) (int64, uint64, string, string, bool) {
	proof, ok := ctx.Value(exactPublishedScopeKey{}).(exactPublishedScope)
	return proof.receipt, proof.scope.TenantID, proof.scope.KnowledgeID, proof.scope.KBID, ok
}

// CheckExactPublishedDocumentRead revalidates the current read-only capability.
func CheckExactPublishedDocumentRead(ctx context.Context) (bool, error) {
	if ctx.Value(firstIndexedWebScopeKey{}) != nil {
		return checkFirstIndexedWebDocumentRead(ctx)
	}
	proof, ok := ctx.Value(exactPublishedScopeKey{}).(exactPublishedScope)
	if !ok {
		return false, nil
	}
	tenant, valid := TenantIDFromContext(ctx)
	boundTenant, boundKnowledge, boundKB, bound := ExactDocumentIdentity(ctx)
	if !valid || tenant != proof.scope.TenantID || proof.receipt <= 0 || proof.scope.Read == nil {
		return true, ErrExactDocumentScope
	}
	if !bound || boundTenant != tenant || boundKnowledge != proof.scope.KnowledgeID || boundKB != proof.scope.KBID {
		return true, ErrExactDocumentScope
	}
	return true, proof.scope.Read(ctx)
}
