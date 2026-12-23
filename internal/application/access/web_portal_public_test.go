package access

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type fakeWebPortalDirectory struct {
	candidates []PortalKBDescriptor
	docToKB    map[string]string
	err        error
}

func (d *fakeWebPortalDirectory) ListPortalMCPCandidates(context.Context) ([]PortalKBDescriptor, error) {
	if d.err != nil {
		return nil, d.err
	}
	return append([]PortalKBDescriptor(nil), d.candidates...), nil
}

func (d *fakeWebPortalDirectory) LookupPortalDocumentKB(_ context.Context, id string) (string, error) {
	if d.err != nil {
		return "", d.err
	}
	return d.docToKB[id], nil
}

type fakeWebPortalStore struct {
	snapshots     map[string]*types.EnterpriseReadSnapshot
	errs          map[string]error
	seenKeyIDs    []uint64
	publishedCall int
}

func (s *fakeWebPortalStore) WebTextReadNamespace() any { return s }

func (s *fakeWebPortalStore) LoadWebDocumentReadFacts(ctx context.Context, target *WebTextTarget,
	document string,
) (*WebDocumentReadFacts, error) {
	snapshot, err := s.LoadWebDocumentReadSnapshot(ctx, target, document)
	return &WebDocumentReadFacts{Snapshot: snapshot}, err
}

func (s *fakeWebPortalStore) LoadWebDocumentReadSnapshot(_ context.Context, target *WebTextTarget,
	document string,
) (*types.EnterpriseReadSnapshot, error) {
	if target == nil {
		return nil, ErrForbidden
	}
	snapshot := clonePortalSnapshot(s.snapshots[target.Descriptor().ID])
	if snapshot == nil {
		return nil, ErrForbidden
	}
	for _, row := range snapshot.Documents {
		if row.ID == document {
			snapshot.Documents = []types.EnterpriseDocumentState{row}
			return snapshot, nil
		}
	}
	return nil, ErrForbidden
}

func (s *fakeWebPortalStore) LoadDocumentReadSnapshot(
	_ context.Context,
	_ string,
	keyID uint64,
	kbID string,
) (*types.EnterpriseReadSnapshot, error) {
	s.seenKeyIDs = append(s.seenKeyIDs, keyID)
	if err := s.errs[kbID]; err != nil {
		return nil, err
	}
	return clonePortalSnapshot(s.snapshots[kbID]), nil
}

func (s *fakeWebPortalStore) LoadPublishedDocumentReadSnapshot(
	_ context.Context,
	_ string,
	keyID uint64,
	kbID string,
) (*types.EnterpriseReadSnapshot, error) {
	s.publishedCall++
	s.seenKeyIDs = append(s.seenKeyIDs, keyID)
	if err := s.errs[kbID]; err != nil {
		return nil, err
	}
	return clonePortalSnapshot(s.snapshots[kbID]), nil
}

func (s *fakeWebPortalStore) LoadDocumentSubjectGrant(
	context.Context,
	string,
	string,
	types.DocumentOperation,
) (*types.DocumentSubjectGrant, error) {
	return nil, ErrForbidden
}

func (s *fakeWebPortalStore) ChangeDocumentSubjectGrant(
	context.Context,
	types.DocumentGrantChange,
) (*types.DocumentSubjectGrant, error) {
	return nil, ErrForbidden
}

type fakeWebPortalUsers struct {
	users map[string]*types.User
	err   error
}

// Match the real repository's request-local snapshot reuse, so a fake store
// cannot accidentally make an output-revalidation test stronger than production.
type cachedWebPortalStore struct{ *fakeWebPortalStore }

func (s *cachedWebPortalStore) LoadPublishedDocumentReadSnapshot(
	ctx context.Context,
	user string,
	key uint64,
	kb string,
) (*types.EnterpriseReadSnapshot, error) {
	return ReadPortalSnapshot(ctx, s, user, key, kb, false, true, func() (*types.EnterpriseReadSnapshot, error) {
		return s.fakeWebPortalStore.LoadPublishedDocumentReadSnapshot(ctx, user, key, kb)
	})
}

func TestWebPortalOutputRevalidationDiscardsCandidateSnapshotFacts(t *testing.T) {
	resolver, _, store, _, _ := newWebPortalFixture()
	resolver.Store = &cachedWebPortalStore{store}
	ctx := WithPortalSnapshotReads(WithPortalReadFactReuse(makeKeylessWebContext("alice", 10, types.TenantRoleViewer)))
	grant, err := resolver.ResolveKnowledgeBase(ctx, "kb-pub")
	require.NoError(t, err)
	store.snapshots["kb-pub"].PortalPublished = false
	require.ErrorIs(t, grant.Revalidate(ctx), ErrForbidden)
	_, err = grant.SearchContext(ctx)
	require.ErrorIs(t, err, ErrForbidden)
}

func (u *fakeWebPortalUsers) GetUserByID(_ context.Context, id string) (*types.User, error) {
	if u.err != nil {
		return nil, u.err
	}
	return u.users[id], nil
}

type fakeWebPortalEmployees struct {
	allowed map[string]bool
	err     error
}

func (e *fakeWebPortalEmployees) IsEnterpriseEmployee(_ context.Context, user string) (bool, error) {
	if e.err != nil {
		return false, e.err
	}
	return e.allowed[user], nil
}

func makeKeylessWebContext(userID string, tenantID uint64, role types.TenantRole) context.Context {
	ctx := context.Background()
	ctx = types.WithPrincipal(ctx, types.Principal{Type: types.PrincipalWebUser, ID: userID})
	ctx = types.WithCaller(ctx, types.Caller{UserID: userID, TenantID: tenantID, Role: role})
	ctx = context.WithValue(ctx, types.UserIDContextKey, userID)
	ctx = types.WithExecutionTenant(ctx, tenantID)
	return ctx
}

func makePublishedSnapshot(
	userID string,
	tenantID uint64,
	kbID string,
	docIDs ...string,
) *types.EnterpriseReadSnapshot {
	docs := make([]types.EnterpriseDocumentState, 0, len(docIDs))
	for _, id := range docIDs {
		docs = append(docs, types.EnterpriseDocumentState{
			ID:              id,
			TenantID:        tenantID,
			KnowledgeBaseID: kbID,
			Type:            "file",
			ParseStatus:     types.ParseStatusCompleted,
			EnableStatus:    "enabled",
			Channel:         "feishu",
			CurrentVersion:  "v1",
		})
	}
	return &types.EnterpriseReadSnapshot{
		UserID:          userID,
		UserActive:      true,
		TenantID:        tenantID,
		TenantActive:    true,
		PortalPublished: true,
		KBID:            kbID,
		KBType:          "document",
		Documents:       docs,
	}
}

func newWebPortalFixture() (
	*WebPortalPublicResolver, *fakeWebPortalDirectory, *fakeWebPortalStore,
	*fakeWebPortalUsers, *fakeWebPortalEmployees,
) {
	dir := &fakeWebPortalDirectory{
		candidates: []PortalKBDescriptor{
			{TenantID: 20, ID: "kb-pub", Name: "Public Handbook", SpaceName: "Engineering", Type: "document"},
			{TenantID: 21, ID: "kb-unpub", Name: "Draft Space", SpaceName: "Draft", Type: "document"},
			{TenantID: 22, ID: "kb-blocked", Name: "Restricted Space", SpaceName: "Restricted", Type: "document"},
			{TenantID: 23, ID: "kb-private", Name: "Private KB", SpaceName: "Personal", Type: "document"},
		},
		docToKB: map[string]string{
			"doc-pub-1": "kb-pub",
			"doc-unpub": "kb-unpub",
		},
	}
	unpub := makePublishedSnapshot("alice", 21, "kb-unpub", "doc-unpub")
	unpub.PortalPublished = false
	blocked := makePublishedSnapshot("alice", 22, "kb-blocked", "doc-blocked")
	blocked.KB.Policy = types.EnterprisePolicyDeny
	blocked.PortalPublicBlocked = true

	store := &fakeWebPortalStore{
		snapshots: map[string]*types.EnterpriseReadSnapshot{
			"kb-pub":     makePublishedSnapshot("alice", 20, "kb-pub", "doc-pub-1", "doc-pub-2"),
			"kb-unpub":   unpub,
			"kb-blocked": blocked,
		},
		errs: map[string]error{
			"kb-private": types.ErrPrivateKnowledgeBase,
		},
	}
	users := &fakeWebPortalUsers{
		users: map[string]*types.User{
			"alice": {ID: "alice", IsActive: true},
		},
	}
	employees := &fakeWebPortalEmployees{
		allowed: map[string]bool{"alice": true},
	}
	resolver := &WebPortalPublicResolver{
		Enabled:   true,
		Directory: dir,
		Store:     store,
		Users:     users,
		Employees: employees,
	}
	return resolver, dir, store, users, employees
}

func TestWebPortalPublicResolver_KeylessWebAdmissionAndPublishedDefaults(t *testing.T) {
	resolver, _, store, _, _ := newWebPortalFixture()
	ctx := makeKeylessWebContext("alice", 10, types.TenantRoleViewer)

	grants, err := resolver.Resolve(ctx, nil)
	require.NoError(t, err)
	require.Len(t, grants, 1)
	require.Equal(t, "kb-pub", grants[0].KBID())
	require.Equal(t, uint64(20), grants[0].TenantID())
	require.Equal(t, []string{"doc-pub-1", "doc-pub-2"}, grants[0].DocumentIDs())
	require.Greater(t, store.publishedCall, 0, "must reuse LoadPublishedDocumentReadSnapshot")
	for _, keyID := range store.seenKeyIDs {
		require.Equal(t, uint64(0), keyID, "keyless Web principal must always pass keyID=0")
	}

	// Explicit empty slice must fail closed (DENY_ALL), never widen to all.
	_, err = resolver.Resolve(ctx, []string{})
	require.ErrorIs(t, err, ErrForbidden)

	// Explicit denied/unknown KB fails closed on ResolveStrict and ResolveKnowledgeBase.
	_, err = resolver.ResolveStrict(ctx, []string{"kb-unpub"})
	require.ErrorIs(t, err, ErrForbidden)
	_, err = resolver.ResolveKnowledgeBase(ctx, "kb-blocked")
	require.ErrorIs(t, err, ErrForbidden)
	_, err = resolver.ResolveKnowledgeBase(ctx, "kb-private")
	require.ErrorIs(t, err, ErrForbidden)
	_, err = resolver.ResolveKnowledgeBase(ctx, "typo-kb")
	require.ErrorIs(t, err, ErrForbidden)
}

func TestWebPortalPublicResolver_RejectsDisabledAccountAndDisabledEmployee(t *testing.T) {
	t.Run("disabled user account", func(t *testing.T) {
		resolver, _, _, users, _ := newWebPortalFixture()
		users.users["alice"].IsActive = false
		ctx := makeKeylessWebContext("alice", 10, types.TenantRoleViewer)
		_, err := resolver.Resolve(ctx, nil)
		require.ErrorIs(t, err, ErrForbidden)
	})

	t.Run("deleted user account", func(t *testing.T) {
		resolver, _, _, users, _ := newWebPortalFixture()
		users.users["alice"].DeletedAt = gorm.DeletedAt{Time: time.Now(), Valid: true}
		ctx := makeKeylessWebContext("alice", 10, types.TenantRoleViewer)
		_, err := resolver.Resolve(ctx, nil)
		require.ErrorIs(t, err, ErrForbidden)
	})

	t.Run("disabled employee", func(t *testing.T) {
		resolver, _, _, _, employees := newWebPortalFixture()
		employees.allowed["alice"] = false
		ctx := makeKeylessWebContext("alice", 10, types.TenantRoleViewer)
		_, err := resolver.Resolve(ctx, nil)
		require.ErrorIs(t, err, ErrForbidden)
	})

	t.Run("inactive user in live snapshot", func(t *testing.T) {
		resolver, _, store, _, _ := newWebPortalFixture()
		store.snapshots["kb-pub"].UserActive = false
		ctx := makeKeylessWebContext("alice", 10, types.TenantRoleViewer)
		_, err := resolver.Resolve(ctx, nil)
		require.ErrorIs(t, err, ErrForbidden)
	})
}

func TestWebPortalPublicResolver_RejectsAllAPIKeysAndNonWebPrincipals(t *testing.T) {
	resolver, _, _, _, _ := newWebPortalFixture()
	base := makeKeylessWebContext("alice", 10, types.TenantRoleViewer)

	cases := []struct {
		name string
		ctx  context.Context
	}{
		{
			name: "user_mcp API key with enterprise_retrieve",
			ctx: types.WithTenantAPIKeyScope(base, types.TenantAPIKeyScope{
				KeyID:     7,
				ScopeType: types.APIKeyScopeUserMCP,
				Capabilities: types.StringArray{
					string(types.APIKeyCapabilityRetrieve),
					string(types.APIKeyCapabilityEnterpriseRetrieve),
				},
			}),
		},
		{
			name: "full access API key",
			ctx: types.WithTenantAPIKeyScope(base, types.TenantAPIKeyScope{
				KeyID:      8,
				FullAccess: true,
			}),
		},
		{
			name: "audit API key context",
			ctx:  types.WithAuditAPIKey(base, types.AuditAPIKey{ID: 9, Name: "audit"}),
		},
		{
			name: "API tenant principal",
			ctx:  types.WithPrincipal(base, types.Principal{Type: types.PrincipalAPITenant, ID: "alice"}),
		},
		{
			name: "embed principal",
			ctx:  types.WithPrincipal(base, types.Principal{Type: "embed", ID: "alice"}),
		},
		{
			name: "synthetic user principal",
			ctx:  makeKeylessWebContext("apikey-1", 10, types.TenantRoleViewer),
		},
		{
			name: "mismatched caller user",
			ctx:  types.WithCaller(base, types.Caller{UserID: "bob", TenantID: 10, Role: types.TenantRoleViewer}),
		},
		{
			name: "system admin without keyless web principal",
			ctx:  context.WithValue(context.Background(), types.SystemAdminContextKey, true),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := resolver.Resolve(tc.ctx, nil)
			require.Error(t, err)
			require.True(t, errors.Is(err, ErrForbidden) || errors.Is(err, ErrUnauthorized), "got: %v", err)
		})
	}
}

func TestWebPortalReadGrant_RevocationAndRetrievalGuardAndNonReusability(t *testing.T) {
	resolver, _, store, _, employees := newWebPortalFixture()
	ctx := makeKeylessWebContext("alice", 10, types.TenantRoleViewer)

	grant, err := resolver.ResolveKnowledgeBase(ctx, "kb-pub")
	require.NoError(t, err)

	searchCtx, err := grant.SearchContext(ctx)
	require.NoError(t, err)

	// PostgreSQL canonical predicate hooks see Portal-public published-defaults.
	tenant, protected := PortalRetrievalTenant(searchCtx)
	require.True(t, protected)
	require.Equal(t, uint64(20), tenant)
	require.True(t, PortalRetrievalPublic(searchCtx))
	require.True(t, PortalRetrievalPublishedDefaults(searchCtx))
	require.True(t, PortalRetrievalHasDocuments(searchCtx))
	require.True(t, PortalRetrievalKBHasDocuments(searchCtx, "kb-pub"))
	require.False(t, PortalRetrievalKBHasDocuments(searchCtx, "kb-other"))

	// Only the driver with canonical current-source predicates is admitted.
	pgParams, err := GuardDocumentRetrieval(searchCtx, types.PostgresRetrieverEngineType, types.RetrieveParams{
		Query:            "handbook",
		TopK:             20,
		KnowledgeBaseIDs: []string{"kb-pub"},
	})
	require.NoError(t, err)
	require.Equal(t, []string{"kb-pub"}, pgParams.KnowledgeBaseIDs)

	_, err = GuardDocumentRetrieval(searchCtx, types.SQLiteRetrieverEngineType, types.RetrieveParams{
		Query:            "handbook",
		TopK:             20,
		KnowledgeBaseIDs: []string{"kb-pub"},
	})
	require.ErrorIs(t, err, ErrDocumentFilterDenied)

	// Rejects foreign KB, foreign document, unsupported driver, and Wiki operation context.
	_, err = GuardDocumentRetrieval(searchCtx, types.PostgresRetrieverEngineType, types.RetrieveParams{
		Query:            "handbook",
		TopK:             20,
		KnowledgeBaseIDs: []string{"kb-other"},
	})
	require.ErrorIs(t, err, ErrDocumentFilterDenied)
	_, err = GuardDocumentRetrieval(searchCtx, types.PostgresRetrieverEngineType, types.RetrieveParams{
		Query:        "handbook",
		TopK:         20,
		KnowledgeIDs: []string{"doc-foreign"},
	})
	require.ErrorIs(t, err, ErrDocumentFilterDenied)
	_, err = GuardDocumentRetrieval(searchCtx, types.ElasticsearchRetrieverEngineType, types.RetrieveParams{
		Query: "handbook",
		TopK:  20,
	})
	require.ErrorIs(t, err, ErrDocumentFilterDenied)

	// Cannot be reused as WebKnowledgeReadScope or WebWorkspaceAccess or Wiki.
	_, strict, err := WebKnowledgeReadScopeFromContext(searchCtx)
	require.NoError(t, err)
	require.False(t, strict)
	_, err = WebWorkspaceAccessFromContext(searchCtx)
	require.ErrorIs(t, err, ErrForbidden)
	require.ErrorIs(t, grant.Revalidate(context.WithValue(ctx, portalWikiOperationKey{}, true)), ErrForbidden)

	// Mid-flight Portal unpublish, doc restriction, or employee revocation immediately fails Revalidate and Guard.
	store.snapshots["kb-pub"].PortalPublished = false
	require.ErrorIs(t, grant.Revalidate(ctx), ErrForbidden)
	_, err = GuardDocumentRetrieval(searchCtx, types.PostgresRetrieverEngineType, types.RetrieveParams{
		Query: "handbook", TopK: 10,
	})
	require.ErrorIs(t, err, ErrForbidden)

	// Restore publication, then add an explicit document block -> whole KB held.
	store.snapshots["kb-pub"].PortalPublished = true
	store.snapshots["kb-pub"].Documents[0].Policy = types.EnterprisePolicyRestricted
	require.ErrorIs(t, grant.Revalidate(ctx), ErrForbidden)

	// Restore document, then disable employee -> fails closed.
	store.snapshots["kb-pub"].Documents[0].Policy = ""
	require.NoError(t, grant.Revalidate(ctx))
	employees.allowed["alice"] = false
	require.ErrorIs(t, grant.Revalidate(ctx), ErrForbidden)
}

func TestWebPortalFilenameCatalogUsesSealedSelection(t *testing.T) {
	resolver, _, store, _, _ := newWebPortalFixture()
	ctx := makeKeylessWebContext("alice", 10, types.TenantRoleViewer)
	grant, err := resolver.ResolveKnowledgeBase(ctx, "kb-pub")
	require.NoError(t, err)
	read, err := grant.SearchContext(ctx)
	require.NoError(t, err)
	ids, selected, err := GuardDocumentReadQuery(read, 20, "kb-pub")
	require.NoError(t, err)
	require.True(t, selected, "repository must filter before filename LIMIT")
	require.ElementsMatch(t, []string{"doc-pub-1", "doc-pub-2"}, ids)
	_, _, err = GuardDocumentReadQuery(read, 21, "kb-pub")
	require.ErrorIs(t, err, ErrForbidden)
	_, _, err = GuardDocumentReadQuery(read, 20, "foreign-kb")
	require.ErrorIs(t, err, ErrForbidden)
	store.snapshots["kb-pub"].PortalPublished = false
	ids, selected, err = GuardDocumentReadQuery(read, 20, "kb-pub")
	require.Error(t, err)
	require.Empty(t, ids)
	require.True(t, selected, "revocation cannot fall back to the legacy unrestricted catalog")
}

func TestWebPortalPublicResolver_LegacyRestrictionRecordsPartialDiagnostic(t *testing.T) {
	resolver, _, store, _, _ := newWebPortalFixture()
	store.errs["kb-restricted"] = types.ErrLegacySourceRestricted
	resolver.Directory.(*fakeWebPortalDirectory).candidates = append(
		resolver.Directory.(*fakeWebPortalDirectory).candidates,
		PortalKBDescriptor{TenantID: 24, ID: "kb-restricted", Name: "Held KB", SpaceName: "Legacy", Type: "document"},
	)

	ctx, diag := WithPortalDiagnostics(makeKeylessWebContext("alice", 10, types.TenantRoleViewer))
	grants, err := resolver.Resolve(ctx, nil)
	require.NoError(t, err)
	require.Len(t, grants, 1)
	require.Equal(t, "kb-pub", grants[0].KBID())
	require.True(t, diag.Partial())
}

func TestWebPortalBrokenKnowledgeBaseDoesNotEraseHealthyTargets(t *testing.T) {
	r, directory, store, _, _ := newWebPortalFixture()
	directory.candidates = append(directory.candidates, PortalKBDescriptor{
		ID: "broken", TenantID: 99, Type: "document", Name: "Broken",
	})
	store.errs["broken"] = errors.New("driver unavailable")
	ctx, diagnostics := WithPortalDiagnostics(makeKeylessWebContext("alice", 10, types.TenantRoleViewer))
	grants, err := r.Resolve(ctx, nil)
	require.NoError(t, err)
	require.Len(t, grants, 1)
	require.Equal(t, "kb-pub", grants[0].KBID())
	require.True(t, diagnostics.Partial())
}
