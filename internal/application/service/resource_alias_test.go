package service

import (
	"context"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

func TestRegisteredPhysicalAliasCanonicalAuthority(t *testing.T) {
	catalog, db, authority := newGrantCatalogForTest(t, webGrantAuthority("reader"))
	ctx := context.Background()
	physical := "storage://backend-a/local://9/source.pdf"
	ref, err := catalog.Register(ctx, 9, physical, interfaces.ResourceRegistration{ContentHash: "hash"})
	require.NoError(t, err)
	aliases := catalog.(interfaces.RegisteredResourceAliasCatalog)
	for _, value := range []string{physical, "local://9/source.pdf"} {
		r, err := aliases.ResolveRegisteredResourceAlias(ctx, value)
		require.NoError(t, err)
		require.Equal(t, ref, types.BuildResourcePath(r.Handle))
		require.Equal(t, physical, r.PhysicalPath)
	}
	// Public internal IO mapping remains unchanged.
	path, r, err := catalog.ResolvePath(ctx, "local://9/source.pdf")
	require.NoError(t, err)
	require.Nil(t, r)
	require.Equal(t, "local://9/source.pdf", path)
	authority.issueErr = access.ErrForbidden
	_, err = aliases.ResolveRegisteredResourceAlias(ctx, physical)
	require.ErrorIs(t, err, access.ErrForbidden)
	r, err = aliases.ResolveRegisteredResourceAlias(ctx, "local://9/unrelated.pdf")
	require.NoError(t, err)
	require.Nil(t, r)
	authority.issueErr = nil
	require.NoError(t, db.Model(&types.StoredResource{}).Where("physical_path=?", physical).
		Update("state", types.ResourceStateDeleted).Error)
	_, err = aliases.ResolveRegisteredResourceAlias(ctx, physical)
	require.ErrorIs(t, err, access.ErrForbidden)
	var count int64
	require.NoError(t, db.Model(&types.StoredResource{}).Count(&count).Error)
	require.EqualValues(t, 1, count)
}

func TestRegisteredPhysicalAliasRejectsInvalidPersistedIdentity(t *testing.T) {
	for _, change := range []struct {
		name   string
		values map[string]any
	}{
		{"backend mismatch", map[string]any{"storage_backend_id": "wrong"}},
		{"provider mismatch", map[string]any{"provider": "s3"}},
		{"expired", map[string]any{"expires_at": time.Now().Add(-time.Hour)}},
		{"soft deleted", map[string]any{"deleted_at": time.Now()}},
	} {
		t.Run(change.name, func(t *testing.T) {
			catalog, db, _ := newGrantCatalogForTest(t, webGrantAuthority("reader"))
			physical := "storage://backend-a/local://9/source.pdf"
			_, err := catalog.Register(context.Background(), 9, physical, interfaces.ResourceRegistration{})
			require.NoError(t, err)
			require.NoError(t, db.Model(&types.StoredResource{}).
				Where("physical_path=?", physical).Updates(change.values).Error)
			_, err = catalog.(interfaces.RegisteredResourceAliasCatalog).
				ResolveRegisteredResourceAlias(context.Background(), "local://9/source.pdf")
			require.ErrorIs(t, err, access.ErrForbidden)
		})
	}
}

func TestRegisteredPhysicalAliasRejectsAmbiguousAndWrongBackend(t *testing.T) {
	catalog, _, _ := newGrantCatalogForTest(t, webGrantAuthority("reader"))
	ctx := context.Background()
	for _, registration := range []struct {
		tenant uint64
		path   string
	}{
		{9, "storage://backend-a/local://shared/source.pdf"},
		{9, "storage://backend-b/local://shared/source.pdf"},
	} {
		_, err := catalog.Register(ctx, registration.tenant, registration.path, interfaces.ResourceRegistration{})
		require.NoError(t, err)
	}
	aliases := catalog.(interfaces.RegisteredResourceAliasCatalog)
	_, err := aliases.ResolveRegisteredResourceAlias(ctx, "local://shared/source.pdf")
	require.ErrorIs(t, err, access.ErrForbidden)
	r, err := aliases.ResolveRegisteredResourceAlias(ctx, "storage://backend-a/local://shared/source.pdf")
	require.NoError(t, err)
	require.Equal(t, "backend-a", r.StorageBackendID)
	_, err = aliases.ResolveRegisteredResourceAlias(ctx, "storage://wrong/local://shared/source.pdf")
	require.ErrorIs(t, err, access.ErrForbidden)
	_, err = catalog.Register(ctx, 10, "storage://backend-a/local://shared/source.pdf",
		interfaces.ResourceRegistration{})
	require.NoError(t, err)
	_, err = aliases.ResolveRegisteredResourceAlias(ctx, "storage://backend-a/local://shared/source.pdf")
	require.ErrorIs(t, err, access.ErrForbidden, "request tenant must not select one of conflicting rows")
}

func TestRegisteredPhysicalAliasLiveOwnerRevocation(t *testing.T) {
	f := newGrantAuthorityFixture(t)
	aliases := f.catalog.(interfaces.RegisteredResourceAliasCatalog)
	ctx := grantWebContext(f.userID, f.tenantID)
	const path = "local://1/exports/grant.md"
	r, err := aliases.ResolveRegisteredResourceAlias(ctx, path)
	require.NoError(t, err)
	require.Equal(t, f.ref, types.BuildResourcePath(r.Handle))
	_, err = aliases.ResolveRegisteredResourceAlias(grantWebContext(f.userID, 999), path)
	require.Error(t, err, "a request tenant cannot replace persisted owner authority")
	require.NoError(t, f.db.Exec("UPDATE users SET is_active=0 WHERE id=?", f.userID).Error)
	_, err = aliases.ResolveRegisteredResourceAlias(ctx, path)
	require.Error(t, err)
	var active int64
	require.NoError(t, f.db.Table("resources").Where("id=? AND state='active'", r.ID).Count(&active).Error)
	require.EqualValues(t, 1, active, "retained bytes do not preserve read permission")
	require.Zero(t, f.grantCount(t), "read checks never mint a grant")
}

func TestRegisteredPhysicalAliasSystemTaskAuthority(t *testing.T) {
	f := newGrantAuthorityFixture(t)
	granted, err := access.WithKBTaskWrite(context.Background(),
		&types.KnowledgeBase{ID: f.kbID, TenantID: f.tenantID}, f.tenantID)
	require.NoError(t, err)
	ctx := types.WithPrincipal(types.WithCaller(granted, types.Caller{TenantID: f.tenantID}),
		types.SystemTaskPrincipal(f.tenantID, f.kbID))
	aliases := f.catalog.(interfaces.RegisteredResourceAliasCatalog)
	_, err = aliases.ResolveRegisteredResourceAlias(ctx, "local://1/exports/grant.md")
	require.ErrorIs(t, err, access.ErrForbidden, "a task KB grant cannot authorize a persistent system-task alias")
	_, err = f.catalog.CreateAccessGrant(ctx, f.ref, time.Hour)
	require.ErrorIs(t, err, access.ErrForbidden, "source parsing is not persistent asset URL issuance")
	_, err = f.catalog.Register(ctx, f.tenantID, "local://1/exports/task.csv",
		interfaces.ResourceRegistration{Temporary: true, ContentHash: "task-hash"})
	require.NoError(t, err)
	_, err = aliases.ResolveRegisteredResourceAlias(ctx, "local://1/exports/task.csv")
	require.NoError(t, err, "unbound temporary task renderings retain their existing authority")
	spoofed := types.WithPrincipal(types.WithCaller(context.Background(), types.Caller{TenantID: f.tenantID}),
		types.SystemTaskPrincipal(f.tenantID, f.kbID))
	_, err = aliases.ResolveRegisteredResourceAlias(spoofed, "local://1/exports/grant.md")
	require.Error(t, err, "a system principal without a server task grant is insufficient")
	_, err = f.catalog.Release(ctx, f.ref, types.ResourceOwnerKnowledge, f.docID)
	require.NoError(t, err)
	_, err = aliases.ResolveRegisteredResourceAlias(ctx, "local://1/exports/grant.md")
	require.Error(t, err, "retention is not a live source binding")
}

type resourceRepositoryWithoutAliasLookup struct {
	interfaces.ResourceRepository
}

func TestRegisteredPhysicalAliasProductionAdaptersAndMissingLookup(t *testing.T) {
	// Both Lite and Redis use these same production constructors, registered
	// unconditionally by BuildContainer before its mode-dependent providers.
	catalog, _ := newResourceCatalogForTest(t)
	production := catalog.(*resourceCatalog)
	require.Implements(t, (*interfaces.RegisteredResourceAliasRepository)(nil), production.repo)
	require.Implements(t, (*interfaces.RegisteredResourceAliasCatalog)(nil), catalog)
	withoutLookup := NewResourceCatalog(resourceRepositoryWithoutAliasLookup{production.repo})
	aliases := withoutLookup.(interfaces.RegisteredResourceAliasCatalog)
	_, err := aliases.ResolveRegisteredResourceAlias(context.Background(), "local://9/unregistered.pdf")
	require.ErrorIs(t, err, access.ErrForbidden, "a missing adapter is not an empty verified lookup")
	// Canonical internal IO semantics do not depend on the optional extension.
	ref, err := catalog.Register(context.Background(), 9, "local://9/canonical.pdf", interfaces.ResourceRegistration{})
	require.NoError(t, err)
	path, resource, err := withoutLookup.ResolvePath(context.Background(), ref)
	require.NoError(t, err)
	require.NotNil(t, resource)
	require.Equal(t, "local://9/canonical.pdf", path)
	_, err = aliases.ResolveRegisteredResourceAlias(context.Background(), ref)
	require.NoError(t, err)
	// Only a successful empty lookup preserves unrelated legacy raw IO.
	resource, err = catalog.(interfaces.RegisteredResourceAliasCatalog).
		ResolveRegisteredResourceAlias(context.Background(), "local://9/unregistered.pdf")
	require.NoError(t, err)
	require.Nil(t, resource)
}

func TestRegisteredPhysicalAliasViewerRequiresDownloadAuthority(t *testing.T) {
	for _, relation := range []string{types.ResourceRelationSourceFile, types.ResourceRelationAttachment} {
		t.Run(relation, func(t *testing.T) {
			f := newGrantAuthorityFixture(t)
			ctx := grantWebContext(f.userID, f.tenantID)
			aliases := f.catalog.(interfaces.RegisteredResourceAliasCatalog)
			const physical = "local://1/exports/grant.md"
			derived, err := aliases.ResolveRegisteredResourceAlias(ctx, physical)
			require.NoError(t, err, "a Viewer may read a legitimately bound derived image")
			require.Equal(t, f.ref, types.BuildResourcePath(derived.Handle))
			require.NoError(t, f.catalog.Bind(ctx, f.ref, types.ResourceOwnerKnowledge, f.docID, relation))
			_, err = aliases.ResolveRegisteredResourceAlias(ctx, physical)
			require.ErrorIs(t, err, access.ErrForbidden, "an original/attachment binding requires download authority")
			require.Zero(t, f.grantCount(t), "alias authorization does not mint capabilities")
		})
	}
}
