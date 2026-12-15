package service

import (
	"context"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func newResourceCatalogForTest(t *testing.T) (interfaces.ResourceCatalog, *gorm.DB) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open("file:"+t.Name()+"?mode=memory&cache=shared"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&types.StoredResource{}, &types.ResourceBinding{}, &types.ResourceAccessGrant{}))
	return NewResourceCatalog(repository.NewResourceRepository(db)), db
}

// testGrantAuthority stands in for the production AssetResourceAccessLoader. It
// proves the catalog treats the adapter's answer as the whole authority: nothing
// on the request, and nothing stored on the row, can override it. The real
// policy replay is exercised against AssetResourceAccessLoader itself.
type testGrantAuthority struct {
	authority   access.GrantAuthority
	issueErr    error
	deny        bool
	revalidated []*types.ResourceAccessGrant
}

func (a *testGrantAuthority) IssueGrantAuthority(
	context.Context, *types.StoredResource,
) (access.GrantAuthority, error) {
	if a.issueErr != nil {
		return access.GrantAuthority{}, a.issueErr
	}
	return a.authority, nil
}

func (a *testGrantAuthority) RevalidateIssuedGrant(
	_ context.Context, grant *types.ResourceAccessGrant,
) error {
	a.revalidated = append(a.revalidated, grant)
	if a.deny {
		return access.ErrForbidden
	}
	return nil
}

func newGrantCatalogForTest(t *testing.T, authority access.GrantAuthority) (
	interfaces.ResourceCatalog, *gorm.DB, *testGrantAuthority,
) {
	t.Helper()
	catalog, db := newResourceCatalogForTest(t)
	adapter := &testGrantAuthority{authority: authority}
	setter, ok := catalog.(interface {
		SetGrantAuthority(access.GrantAuthorityIssuer, access.IssuedGrantRevalidator)
	})
	require.True(t, ok, "the catalog must accept the grant authority adapter")
	setter.SetGrantAuthority(adapter, adapter)
	return catalog, db, adapter
}

func webGrantAuthority(principalID string) access.GrantAuthority {
	return access.GrantAuthority{
		PrincipalType: types.PrincipalWebUser, PrincipalID: principalID,
		UserID: principalID, TenantID: 9,
		OwnerType: types.ResourceOwnerKnowledge, OwnerID: "knowledge-1",
		KnowledgeBaseID: "kb-1", KnowledgeID: "knowledge-1",
		DocumentVersion: 42, ContentHash: "content-hash", Operation: types.ResourceRead,
	}
}

func TestResourceCatalogRegisterResolveAndDeduplicate(t *testing.T) {
	catalog, _ := newResourceCatalogForTest(t)
	ctx := context.Background()
	physical := "storage://backend-a/local://7/exports/a.png"

	ref, err := catalog.Register(ctx, 7, physical, interfaces.ResourceRegistration{Kind: "image", OriginalName: "a.png"})
	require.NoError(t, err)
	require.Regexp(t, `^resource://[0-9A-Za-z_-]{22}$`, ref)

	again, err := catalog.Register(ctx, 7, physical, interfaces.ResourceRegistration{})
	require.NoError(t, err)
	require.Equal(t, ref, again)

	resolvedPath, resource, err := catalog.ResolvePath(ctx, ref)
	require.NoError(t, err)
	require.Equal(t, physical, resolvedPath)
	require.Equal(t, uint64(7), resource.TenantID)
	require.Equal(t, "backend-a", resource.StorageBackendID)
	require.Equal(t, "local", resource.Provider)
}

// A reference that resolves is not authority: without the server adapter the
// catalog must refuse to mint a capability row at all.
func TestResourceCatalogIssuanceFailsClosedWithoutGrantAuthority(t *testing.T) {
	catalog, db := newResourceCatalogForTest(t)
	ctx := context.Background()
	ref, err := catalog.Register(ctx, 9, "local://9/exports/a.png", interfaces.ResourceRegistration{})
	require.NoError(t, err)

	_, err = catalog.CreateAccessGrant(ctx, ref, time.Minute)
	require.ErrorIs(t, err, access.ErrForbidden)
	var grants int64
	require.NoError(t, db.Model(&types.ResourceAccessGrant{}).Count(&grants).Error)
	require.Zero(t, grants, "an unattributable capability must never be persisted")
}

func TestResourceCatalogIssuancePropagatesAuthorityDenial(t *testing.T) {
	catalog, db, adapter := newGrantCatalogForTest(t, webGrantAuthority("user-1"))
	ctx := context.Background()
	ref, err := catalog.Register(ctx, 9, "local://9/exports/a.png", interfaces.ResourceRegistration{})
	require.NoError(t, err)

	adapter.issueErr = access.ErrForbidden
	_, err = catalog.CreateAccessGrant(ctx, ref, time.Minute)
	require.ErrorIs(t, err, access.ErrForbidden)
	var grants int64
	require.NoError(t, db.Model(&types.ResourceAccessGrant{}).Count(&grants).Error)
	require.Zero(t, grants)
}

// The row carries exactly what the server decided: issuer, tenant, owner,
// document evidence, operation and the current authority version. None of it is
// derived from the caller's request.
func TestResourceCatalogPersistsServerOwnedAuthority(t *testing.T) {
	catalog, db, _ := newGrantCatalogForTest(t, webGrantAuthority("user-1"))
	ctx := context.Background()
	ref, err := catalog.Register(ctx, 9, "local://9/exports/report.pdf", interfaces.ResourceRegistration{})
	require.NoError(t, err)
	require.NoError(t, catalog.Bind(ctx, ref, types.ResourceOwnerKnowledge, "knowledge-1", "source_file"))

	token, err := catalog.CreateAccessGrant(ctx, ref, time.Minute)
	require.NoError(t, err)
	require.Len(t, token, 22)

	var stored types.ResourceAccessGrant
	require.NoError(t, db.First(&stored).Error)
	require.NotEqual(t, token, stored.TokenHash)
	require.Len(t, stored.TokenHash, 64)
	require.EqualValues(t, types.ResourceGrantAuthorityVersion, stored.AuthorityVersion)
	require.Equal(t, types.PrincipalWebUser, stored.IssuerPrincipalType)
	require.Equal(t, "user-1", stored.IssuerPrincipalID)
	require.Equal(t, "user-1", stored.IssuerUserID)
	require.EqualValues(t, 9, stored.IssuerTenantID)
	require.Equal(t, types.ResourceOwnerKnowledge, stored.OwnerType)
	require.Equal(t, "knowledge-1", stored.OwnerID)
	require.Equal(t, "kb-1", stored.KnowledgeBaseID)
	require.Equal(t, "knowledge-1", stored.KnowledgeID)
	require.EqualValues(t, 42, stored.DocumentVersion)
	require.Equal(t, "content-hash", stored.ContentHash)
	require.Equal(t, string(types.ResourceRead), stored.Operation)
	require.Equal(t, string(types.ResourceRead), stored.AccessScope)

	resource, err := catalog.ResolveAccessGrant(ctx, token)
	require.NoError(t, err)
	require.Equal(t, uint64(9), resource.TenantID)
}

// Reuse is per (resource, issuer): two principals never share one token, and two
// tenants never collide either.
func TestResourceCatalogTokensAreIssuerScoped(t *testing.T) {
	t.Setenv("SYSTEM_SIGNING_KEY", "")
	t.Setenv("SYSTEM_AES_KEY", "weknora-test-aes-key-32bytes!!!")
	catalog, db, adapter := newGrantCatalogForTest(t, webGrantAuthority("user-1"))
	ctx := context.Background()
	ref, err := catalog.Register(ctx, 9, "local://9/exports/a.png", interfaces.ResourceRegistration{})
	require.NoError(t, err)

	first, err := catalog.CreateAccessGrant(ctx, ref, time.Hour)
	require.NoError(t, err)
	again, err := catalog.CreateAccessGrant(ctx, ref, time.Hour)
	require.NoError(t, err)
	require.Equal(t, first, again, "a live grant for the same issuer is reused")

	adapter.authority = webGrantAuthority("user-2")
	other, err := catalog.CreateAccessGrant(ctx, ref, time.Hour)
	require.NoError(t, err)
	require.NotEqual(t, first, other, "another principal must never receive this user's token")

	foreign := webGrantAuthority("user-1")
	foreign.TenantID = 10
	adapter.authority = foreign
	crossTenant, err := catalog.CreateAccessGrant(ctx, ref, time.Hour)
	require.NoError(t, err)
	require.NotEqual(t, first, crossTenant, "the derivation binds the issuer tenant")

	var grants int64
	require.NoError(t, db.Model(&types.ResourceAccessGrant{}).Count(&grants).Error)
	require.EqualValues(t, 3, grants)
}

// A derived token is stored only as a hash; redemption must be able to
// recompute it, and a second issuance must reuse the row instead of colliding
// on the unique token_hash index.
func TestResourceCatalogDerivedGrantResolvesAndReuses(t *testing.T) {
	t.Setenv("SYSTEM_SIGNING_KEY", "")
	t.Setenv("SYSTEM_AES_KEY", "weknora-test-aes-key-32bytes!!!")
	catalog, db, _ := newGrantCatalogForTest(t, webGrantAuthority("user-1"))
	ctx := context.Background()
	ref, err := catalog.Register(ctx, 9, "local://9/exports/a.png", interfaces.ResourceRegistration{})
	require.NoError(t, err)

	first, err := catalog.CreateAccessGrant(ctx, ref, time.Hour)
	require.NoError(t, err)
	resource, err := catalog.ResolveAccessGrant(ctx, first)
	require.NoError(t, err, "the derived token must resolve from its stored hash")
	require.Equal(t, uint64(9), resource.TenantID)

	second, err := catalog.CreateAccessGrant(ctx, ref, time.Hour)
	require.NoError(t, err)
	require.Equal(t, first, second)
	var grants int64
	require.NoError(t, db.Model(&types.ResourceAccessGrant{}).Count(&grants).Error)
	require.EqualValues(t, 1, grants, "a live derived grant must be reused, not duplicated")
}

// fixedDerivationWindow pins issuance to one HMAC window: half of a
// century-long TTL cannot roll over while a test runs, so any token change must
// come from the server-owned authority and never from the clock.
const fixedDerivationWindow = 100 * 365 * 24 * time.Hour

// Two Personal keys of the same user are two capabilities. A token minted under
// one key must never be handed to the other, even for the same resource in the
// same window, and each key keeps reusing its own row.
func TestResourceCatalogDerivationBindsCredential(t *testing.T) {
	t.Setenv("SYSTEM_SIGNING_KEY", "")
	t.Setenv("SYSTEM_AES_KEY", "weknora-test-aes-key-32bytes!!!")
	web := webGrantAuthority("user-1")
	web.CredentialKeyID = 11
	catalog, db, adapter := newGrantCatalogForTest(t, web)
	ctx := context.Background()
	ref, err := catalog.Register(ctx, 9, "local://9/exports/a.png", interfaces.ResourceRegistration{})
	require.NoError(t, err)

	first, err := catalog.CreateAccessGrant(ctx, ref, fixedDerivationWindow)
	require.NoError(t, err)

	adapter.authority.CredentialKeyID = 12
	second, err := catalog.CreateAccessGrant(ctx, ref, fixedDerivationWindow)
	require.NoError(t, err)
	require.NotEqual(t, first, second, "a token minted under one key must not be repurposed for another")

	again, err := catalog.CreateAccessGrant(ctx, ref, fixedDerivationWindow)
	require.NoError(t, err)
	require.Equal(t, second, again, "the same key still reuses its own row")

	var rows []types.ResourceAccessGrant
	require.NoError(t, db.Order("credential_key_id").Find(&rows).Error)
	require.Len(t, rows, 2, "each credential owns exactly one row")
	require.EqualValues(t, 11, rows[0].CredentialKeyID)
	require.EqualValues(t, 12, rows[1].CredentialKeyID)
	require.NotEqual(t, rows[0].TokenHash, rows[1].TokenHash)

	for token, keyID := range map[string]uint64{first: 11, second: 12} {
		resource, resolveErr := catalog.ResolveAccessGrant(ctx, token)
		require.NoError(t, resolveErr)
		require.Equal(t, uint64(9), resource.TenantID)
		var stored types.ResourceAccessGrant
		require.NoError(t, db.Where("token_hash = ?", resourceLocationHash(token)).Take(&stored).Error)
		require.EqualValues(t, keyID, stored.CredentialKeyID)
	}
}

// A bare Web session and a Personal-key request are different issuers even when
// every other field agrees; the keyed token must not leak back to the session.
func TestResourceCatalogDerivationDistinguishesWebFromKeyed(t *testing.T) {
	t.Setenv("SYSTEM_SIGNING_KEY", "")
	t.Setenv("SYSTEM_AES_KEY", "weknora-test-aes-key-32bytes!!!")
	catalog, db, adapter := newGrantCatalogForTest(t, webGrantAuthority("user-1"))
	ctx := context.Background()
	ref, err := catalog.Register(ctx, 9, "local://9/exports/a.png", interfaces.ResourceRegistration{})
	require.NoError(t, err)

	web, err := catalog.CreateAccessGrant(ctx, ref, fixedDerivationWindow)
	require.NoError(t, err)

	adapter.authority.CredentialKeyID = 7
	keyed, err := catalog.CreateAccessGrant(ctx, ref, fixedDerivationWindow)
	require.NoError(t, err)
	require.NotEqual(t, web, keyed, "a keyed capability is not the session's token")

	adapter.authority.CredentialKeyID = 0
	backToWeb, err := catalog.CreateAccessGrant(ctx, ref, fixedDerivationWindow)
	require.NoError(t, err)
	require.Equal(t, web, backToWeb, "dropping the key must not pick up the keyed row")

	var rows []types.ResourceAccessGrant
	require.NoError(t, db.Order("credential_key_id").Find(&rows).Error)
	require.Len(t, rows, 2)
	require.EqualValues(t, 0, rows[0].CredentialKeyID)
	require.EqualValues(t, 7, rows[1].CredentialKeyID)

	resource, err := catalog.ResolveAccessGrant(ctx, keyed)
	require.NoError(t, err)
	require.Equal(t, uint64(9), resource.TenantID)
}

// New content or a new document version is new authority: the old token stays
// what it was, the new authorization mints its own link, and that fresh link is
// usable straight away.
func TestResourceCatalogDerivationBindsContentVersion(t *testing.T) {
	t.Setenv("SYSTEM_SIGNING_KEY", "")
	t.Setenv("SYSTEM_AES_KEY", "weknora-test-aes-key-32bytes!!!")
	catalog, db, adapter := newGrantCatalogForTest(t, webGrantAuthority("user-1"))
	ctx := context.Background()
	ref, err := catalog.Register(ctx, 9, "local://9/exports/report.pdf", interfaces.ResourceRegistration{})
	require.NoError(t, err)

	stale, err := catalog.CreateAccessGrant(ctx, ref, fixedDerivationWindow)
	require.NoError(t, err)

	adapter.authority.DocumentVersion = 43
	adapter.authority.ContentHash = "content-hash-2"
	fresh, err := catalog.CreateAccessGrant(ctx, ref, fixedDerivationWindow)
	require.NoError(t, err)
	require.NotEqual(t, stale, fresh, "a republished document must not inherit the old capability")

	resource, err := catalog.ResolveAccessGrant(ctx, fresh)
	require.NoError(t, err, "fresh authorized rendering must produce a usable fresh link")
	require.Equal(t, uint64(9), resource.TenantID)

	again, err := catalog.CreateAccessGrant(ctx, ref, fixedDerivationWindow)
	require.NoError(t, err)
	require.Equal(t, fresh, again)

	var rows []types.ResourceAccessGrant
	require.NoError(t, db.Order("document_version").Find(&rows).Error)
	require.Len(t, rows, 2)
	require.EqualValues(t, 42, rows[0].DocumentVersion)
	require.Equal(t, "content-hash", rows[0].ContentHash)
	require.EqualValues(t, 43, rows[1].DocumentVersion)
	require.Equal(t, "content-hash-2", rows[1].ContentHash)
}

// One shared resource can be reached through different origins. The token is
// bound to the origin that justified it, so a message rendering never reuses the
// knowledge document's capability for the same bytes.
func TestResourceCatalogDerivationBindsSharedOrigin(t *testing.T) {
	t.Setenv("SYSTEM_SIGNING_KEY", "")
	t.Setenv("SYSTEM_AES_KEY", "weknora-test-aes-key-32bytes!!!")
	catalog, db, adapter := newGrantCatalogForTest(t, webGrantAuthority("user-1"))
	ctx := context.Background()
	ref, err := catalog.Register(ctx, 9, "local://9/exports/shared.png", interfaces.ResourceRegistration{})
	require.NoError(t, err)

	document, err := catalog.CreateAccessGrant(ctx, ref, fixedDerivationWindow)
	require.NoError(t, err)

	message := webGrantAuthority("user-1")
	message.OwnerType = types.ResourceOwnerMessage
	message.OwnerID = "message-1"
	message.KnowledgeBaseID = ""
	message.KnowledgeID = ""
	message.DocumentVersion = 0
	message.ContentHash = "message-bytes"
	adapter.authority = message
	chat, err := catalog.CreateAccessGrant(ctx, ref, fixedDerivationWindow)
	require.NoError(t, err)
	require.NotEqual(t, document, chat, "a different origin must not inherit the document's token")

	resource, err := catalog.ResolveAccessGrant(ctx, chat)
	require.NoError(t, err)
	require.Equal(t, refResourceID(ctx, t, catalog, ref), resource.ID)

	var stored types.ResourceAccessGrant
	require.NoError(t, db.Where("token_hash = ?", resourceLocationHash(chat)).Take(&stored).Error)
	require.Equal(t, types.ResourceOwnerMessage, stored.OwnerType)
	require.Equal(t, "message-1", stored.OwnerID)

	again, err := catalog.CreateAccessGrant(ctx, ref, fixedDerivationWindow)
	require.NoError(t, err)
	require.Equal(t, chat, again)
}

// A live row whose stored evidence differs from what issuance just derived is
// not this issuance's capability, even though the token hash matches exactly.
// The catalog must mint a real fresh link instead of handing that row out.
func TestResourceCatalogDerivationDoesNotReuseMismatchedRow(t *testing.T) {
	t.Setenv("SYSTEM_SIGNING_KEY", "")
	t.Setenv("SYSTEM_AES_KEY", "weknora-test-aes-key-32bytes!!!")
	web := webGrantAuthority("user-1")
	web.CredentialKeyID = 11
	catalog, db, _ := newGrantCatalogForTest(t, web)
	ctx := context.Background()
	ref, err := catalog.Register(ctx, 9, "local://9/exports/a.png", interfaces.ResourceRegistration{})
	require.NoError(t, err)
	resourceID := refResourceID(ctx, t, catalog, ref)

	derived, expiresAt, ok := derivedGrantToken(resourceID, web, fixedDerivationWindow)
	require.True(t, ok)
	stale := newResourceAccessGrant(resourceID, web, expiresAt)
	stale.TokenHash = resourceLocationHash(derived)
	stale.CredentialKeyID = 99
	require.NoError(t, db.Create(stale).Error)

	issued, err := catalog.CreateAccessGrant(ctx, ref, fixedDerivationWindow)
	require.NoError(t, err)
	require.NotEqual(t, derived, issued, "a row with different stored authority is not this issuance's capability")

	resource, err := catalog.ResolveAccessGrant(ctx, issued)
	require.NoError(t, err)
	require.Equal(t, resourceID, resource.ID)
}

func refResourceID(ctx context.Context, t *testing.T, catalog interfaces.ResourceCatalog, ref string) string {
	t.Helper()
	resource, err := catalog.Resolve(ctx, ref)
	require.NoError(t, err)
	return resource.ID
}

// Two resources must never share a grant.
func TestResourceCatalogGrantsArePerResource(t *testing.T) {
	catalog, _, _ := newGrantCatalogForTest(t, webGrantAuthority("user-1"))
	ctx := context.Background()
	first, err := catalog.Register(ctx, 9, "local://9/exports/a.png", interfaces.ResourceRegistration{})
	require.NoError(t, err)
	second, err := catalog.Register(ctx, 9, "local://9/exports/b.png", interfaces.ResourceRegistration{})
	require.NoError(t, err)

	firstToken, err := catalog.CreateAccessGrant(ctx, first, time.Hour)
	require.NoError(t, err)
	secondToken, err := catalog.CreateAccessGrant(ctx, second, time.Hour)
	require.NoError(t, err)
	require.NotEqual(t, firstToken, secondToken)
}

// The token is transport only. Every redemption re-asks the adapter; when it
// denies, the catalog answers with one indistinguishable error.
func TestResourceCatalogRedemptionRevalidatesLiveAuthority(t *testing.T) {
	catalog, _, adapter := newGrantCatalogForTest(t, webGrantAuthority("user-1"))
	ctx := context.Background()
	ref, err := catalog.Register(ctx, 9, "local://9/exports/a.png", interfaces.ResourceRegistration{})
	require.NoError(t, err)
	token, err := catalog.CreateAccessGrant(ctx, ref, time.Hour)
	require.NoError(t, err)

	resource, err := catalog.ResolveAccessGrant(ctx, token)
	require.NoError(t, err)
	require.Equal(t, uint64(9), resource.TenantID)

	adapter.deny = true
	_, err = catalog.ResolveAccessGrant(ctx, token)
	require.Error(t, err)
	require.NotErrorIs(t, err, access.ErrForbidden, "the public response must not disclose the reason")
	require.EqualError(t, err, "resource access grant is invalid or expired")
	require.Len(t, adapter.revalidated, 2, "the adapter is consulted on every redemption")
}

// Reuse inherits authority, so it must be rechecked first. A revoked live row
// whose derivation still recomputes must not be handed out again, and a denied
// reuse must still produce a usable fresh link instead of failing the read.
func TestResourceCatalogReuseRevalidatesBeforeHandingOutToken(t *testing.T) {
	t.Setenv("SYSTEM_SIGNING_KEY", "")
	t.Setenv("SYSTEM_AES_KEY", "weknora-test-aes-key-32bytes!!!")
	catalog, _, adapter := newGrantCatalogForTest(t, webGrantAuthority("user-1"))
	ctx := context.Background()
	ref, err := catalog.Register(ctx, 9, "local://9/exports/a.png", interfaces.ResourceRegistration{})
	require.NoError(t, err)

	first, err := catalog.CreateAccessGrant(ctx, ref, fixedDerivationWindow)
	require.NoError(t, err)
	require.Empty(t, adapter.revalidated, "a newly minted grant needs no reuse check")

	again, err := catalog.CreateAccessGrant(ctx, ref, fixedDerivationWindow)
	require.NoError(t, err)
	require.Equal(t, first, again)
	require.Len(t, adapter.revalidated, 1, "reuse must re-ask the live policy")

	adapter.deny = true
	fresh, err := catalog.CreateAccessGrant(ctx, ref, fixedDerivationWindow)
	require.NoError(t, err)
	require.NotEqual(t, first, fresh, "a row that no longer passes policy is not reusable")
	require.Len(t, adapter.revalidated, 2)

	_, err = catalog.ResolveAccessGrant(ctx, fresh)
	require.EqualError(t, err, "resource access grant is invalid or expired")

	adapter.deny = false
	resource, err := catalog.ResolveAccessGrant(ctx, fresh)
	require.NoError(t, err)
	require.Equal(t, uint64(9), resource.TenantID)
}

// Revoking a grant must stick: the derived token would otherwise recompute to
// the same value and a fresh insert would revive the access it just lost.
func TestResourceCatalogDoesNotReviveRevokedGrant(t *testing.T) {
	t.Setenv("SYSTEM_SIGNING_KEY", "")
	t.Setenv("SYSTEM_AES_KEY", "weknora-test-aes-key-32bytes!!!")
	catalog, db, _ := newGrantCatalogForTest(t, webGrantAuthority("user-1"))
	ctx := context.Background()
	ref, err := catalog.Register(ctx, 9, "local://9/exports/a.png", interfaces.ResourceRegistration{})
	require.NoError(t, err)

	revoked, err := catalog.CreateAccessGrant(ctx, ref, time.Hour)
	require.NoError(t, err)
	now := time.Now().UTC()
	require.NoError(t, db.Model(&types.ResourceAccessGrant{}).
		Where("1 = 1").Update("revoked_at", &now).Error)

	fresh, err := catalog.CreateAccessGrant(ctx, ref, time.Hour)
	require.NoError(t, err)
	require.NotEqual(t, revoked, fresh, "a revoked token must not be handed out again")

	_, err = catalog.ResolveAccessGrant(ctx, revoked)
	require.Error(t, err, "the revoked token must stay unusable")
	resource, err := catalog.ResolveAccessGrant(ctx, fresh)
	require.NoError(t, err)
	require.Equal(t, uint64(9), resource.TenantID)
}

// Without a signing key the deployment cannot derive tokens, so grants stay
// random and per-request — but the server-owned authority is still mandatory.
func TestResourceCatalogWithoutSigningKeyMintsFreshGrants(t *testing.T) {
	t.Setenv("SYSTEM_SIGNING_KEY", "")
	t.Setenv("SYSTEM_AES_KEY", "")
	catalog, _, _ := newGrantCatalogForTest(t, webGrantAuthority("user-1"))
	ctx := context.Background()
	ref, err := catalog.Register(ctx, 9, "local://9/exports/a.png", interfaces.ResourceRegistration{})
	require.NoError(t, err)

	first, err := catalog.CreateAccessGrant(ctx, ref, time.Hour)
	require.NoError(t, err)
	second, err := catalog.CreateAccessGrant(ctx, ref, time.Hour)
	require.NoError(t, err)
	require.NotEqual(t, first, second)

	_, err = catalog.ResolveAccessGrant(ctx, first)
	require.NoError(t, err)
}

func TestResourceCatalogReleaseKeepsFileWhileAnotherOwnerClaimsIt(t *testing.T) {
	catalog, _ := newResourceCatalogForTest(t)
	ctx := context.Background()
	ref, err := catalog.Register(ctx, 7, "local://7/exports/chart.html", interfaces.ResourceRegistration{})
	require.NoError(t, err)

	require.NoError(t, catalog.Bind(ctx, ref, types.ResourceOwnerMessage, "msg-1", types.ResourceRelationArtifact))
	require.NoError(t, catalog.Bind(ctx, ref, types.ResourceOwnerKnowledge, "kn-1", types.ResourceRelationAttachment))

	remaining, err := catalog.Release(ctx, ref, types.ResourceOwnerKnowledge, "kn-1")
	require.NoError(t, err)
	require.EqualValues(t, 1, remaining, "the message still shows this file")

	remaining, err = catalog.Release(ctx, ref, types.ResourceOwnerMessage, "msg-1")
	require.NoError(t, err)
	require.EqualValues(t, 0, remaining, "the last claim is gone, the bytes can go too")
}

// Binding twice is how a republished document re-takes its claim, and it must
// not inflate the count into a file that can never be collected.
func TestResourceCatalogBindIsIdempotentPerOwner(t *testing.T) {
	catalog, _ := newResourceCatalogForTest(t)
	ctx := context.Background()
	ref, err := catalog.Register(ctx, 7, "local://7/exports/a.png", interfaces.ResourceRegistration{})
	require.NoError(t, err)

	require.NoError(t, catalog.Bind(ctx, ref, types.ResourceOwnerKnowledge, "kn-1", types.ResourceRelationAttachment))
	require.NoError(t, catalog.Bind(ctx, ref, types.ResourceOwnerKnowledge, "kn-1", types.ResourceRelationAttachment))

	remaining, err := catalog.Release(ctx, ref, types.ResourceOwnerKnowledge, "kn-1")
	require.NoError(t, err)
	require.EqualValues(t, 0, remaining)
}

// Releasing something that was never bound, or is not a handle at all, must be
// harmless: callers release optimistically from a content scan.
func TestResourceCatalogReleaseUnknownReference(t *testing.T) {
	catalog, _ := newResourceCatalogForTest(t)
	ctx := context.Background()

	remaining, err := catalog.Release(ctx, "local://7/exports/legacy.png", types.ResourceOwnerKnowledge, "kn-1")
	require.NoError(t, err)
	require.EqualValues(t, -1, remaining, "a raw provider path has no claims to account for")

	ref, err := catalog.Register(ctx, 7, "local://7/exports/b.png", interfaces.ResourceRegistration{})
	require.NoError(t, err)
	remaining, err = catalog.Release(ctx, ref, types.ResourceOwnerKnowledge, "never-bound")
	require.NoError(t, err)
	require.EqualValues(t, 0, remaining)

	_, err = catalog.Release(ctx, ref, "", "kn-1")
	require.Error(t, err, "an owner is required to release a claim")
}

func TestResourceCatalogRejectsUnsupportedPhysicalPath(t *testing.T) {
	catalog, _ := newResourceCatalogForTest(t)
	_, err := catalog.Register(context.Background(), 7, "https://example.com/a.png", interfaces.ResourceRegistration{})
	require.ErrorContains(t, err, "unsupported provider")
}
