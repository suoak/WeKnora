package types

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestFirstIndexedWebScopeIsDistinctKeylessLiveAndReadOnly(t *testing.T) {
	ctx := WithPrincipal(context.Background(), Principal{Type: PrincipalWebUser, ID: "reader"})
	ctx = WithCaller(ctx, Caller{UserID: "reader", TenantID: 1, Role: TenantRoleViewer})
	ctx = WithExecutionTenant(ctx, 2)
	live, parsed := true, true
	verify := func(context.Context) error {
		if !live {
			return ErrExactDocumentScope
		}
		return nil
	}
	parsedProof := func(context.Context) error {
		if !parsed {
			return ErrExactDocumentScope
		}
		return nil
	}
	scope := ExactDocumentScope{
		TenantID: 2, KBID: "kb", KnowledgeID: "doc", Read: verify,
		Commit: func(*gorm.DB) error { t.Fatal("caller commit must never be retained"); return nil },
	}
	evidence := FirstIndexedWebPublicationEvidence{
		ReceiptID: 7, ResourceID: "resource", BindingID: "binding",
		AttemptID: "attempt", ManifestHash: strings.Repeat("a", 64), KnowledgeHash: strings.Repeat("b", 32),
		ChunkHash: strings.Repeat("c", 32), IndexHash: strings.Repeat("d", 32),
	}
	_, err := WithFirstIndexedWebDocumentRead(ctx, evidence, scope, nil)
	require.ErrorIs(t, err, ErrExactDocumentScope)
	read, err := WithFirstIndexedWebDocumentRead(ctx, evidence, scope, parsedProof)
	require.NoError(t, err)
	_, _, _, _, exact := ExactPublishedDocumentIdentity(read)
	require.False(t, exact, "first-index kind cannot be mistaken for exact publication")
	actual, tenant, document, kb, first, err := FirstIndexedWebDocumentIdentity(read)
	require.NoError(t, err)
	require.True(t, first)
	require.Equal(t, evidence, actual)
	require.Equal(t, uint64(2), tenant)
	require.Equal(t, "doc", document)
	require.Equal(t, "kb", kb)
	var retained context.Context
	err = ReadExactPublishedPage(read, "doc", func(page context.Context) error {
		retained = page
		_, err := CheckExactPublishedDocumentRead(page)
		require.NoError(t, err)
		for _, changed := range []context.Context{
			context.WithValue(page, TenantAPIKeyScopeContextKey, "malformed-key"),
			context.WithValue(page, AuditAPIKeyContextKey, "inherited-key"),
			context.WithValue(page, UserContextKey, &User{ID: "foreign"}),
		} {
			_, err := CheckExactPublishedDocumentRead(changed)
			require.Error(t, err, "page reuse cannot alter the captured authenticated identity")
		}
		return nil
	})
	require.NoError(t, err)
	_, err = CheckExactPublishedDocumentRead(retained)
	require.ErrorIs(t, err, ErrExactDocumentScope, "temporary row proof expires with the bounded page")
	bound := read.Value(exactDocumentScopeKey{}).(ExactDocumentScope)
	require.ErrorIs(t, bound.Commit(nil), ErrExactDocumentScope)
	for _, bad := range []context.Context{
		WithExecutionTenant(read, 3), WithCaller(read, Caller{UserID: "reader", TenantID: 2, Role: TenantRoleOwner}),
		WithTenantAPIKeyScope(read, TenantAPIKeyScope{KeyID: 1}),
		context.WithValue(read, firstIndexedWebScopeKey{}, true),
		context.WithValue(read, firstIndexedWebScopeKey{}, firstIndexedWebScope{}),
		context.WithValue(read, exactPublishedScopeKey{}, exactPublishedScope{receipt: 7, scope: scope}),
	} {
		_, _, _, _, _, err := FirstIndexedWebDocumentIdentity(bad)
		require.Error(t, err)
	}
	err = ReadExactPublishedPage(read, "doc", func(context.Context) error { live = false; return nil })
	require.ErrorIs(t, err, ErrExactDocumentScope, "output must not survive verifier revocation")
	live, parsed = true, false
	_, _, _, _, _, err = FirstIndexedWebDocumentIdentity(read)
	require.ErrorIs(t, err, ErrExactDocumentScope)
	parsed = true
	exactRead, err := WithExactPublishedDocumentRead(ctx, 7, scope)
	require.NoError(t, err)
	_, _, _, _, first, err = FirstIndexedWebDocumentIdentity(exactRead)
	require.NoError(t, err)
	require.False(t, first, "generic exact identity and receipt number cannot select first-index")
	_, err = WithFirstIndexedWebDocumentRead(exactRead, evidence, scope, parsedProof)
	require.ErrorIs(t, err, ErrExactDocumentScope)
}
