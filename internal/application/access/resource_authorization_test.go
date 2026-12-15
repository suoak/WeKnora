package access

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/assetlifecycle"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

type resourceFactFixture struct {
	batch ResourceAccessBatch
	err   error
	calls int
	deny  map[types.ResourceOperation]bool
}

func (f *resourceFactFixture) LoadResourceAccessBatch(
	_ context.Context, op types.ResourceOperation, _ []ResourceRef,
) (*ResourceAccessBatch, error) {
	f.calls++
	batch := f.batch
	batch.Facts = append([]ResourceAccessFacts(nil), f.batch.Facts...)
	if f.deny[op] {
		for i := range batch.Facts {
			batch.Facts[i].ExplicitDeny = true
		}
	}
	return &batch, f.err
}

func resourceAuthorizationFixture() (context.Context, *ResourceAuthorizer, *resourceFactFixture, []ResourceRef) {
	caller := types.Caller{UserID: "employee", TenantID: 7, Role: types.TenantRoleAdmin}
	principal := types.Principal{Type: types.PrincipalWebUser, ID: caller.UserID}
	ctx := types.WithPrincipal(types.WithCaller(context.Background(), caller), principal)
	refs := []ResourceRef{{OrganizationID: "org", TenantID: 7, KBID: "kb", KnowledgeID: "doc"}}
	f := &resourceFactFixture{batch: ResourceAccessBatch{
		Caller: caller, Principal: principal,
		Facts: []ResourceAccessFacts{{
			ResourceRef: refs[0], ACLMode: "inherit",
			BoundaryAllowed: true, BaseAllowed: true, SourceAllowed: true, ProtectionAllowed: true,
			Lifecycle: assetlifecycle.Active, RetrievalEnabled: true, ValidUntil: time.Now().Add(time.Minute),
			Versions: ResourceAccessVersions{Content: "content-1"},
		}},
	}}
	return ctx, NewResourceAuthorizer(f), f, refs
}

func TestResourceAuthorizationOperationSeparationAndLifecycle(t *testing.T) {
	ctx, auth, f, refs := resourceAuthorizationFixture()
	grant, err := auth.AuthorizeBatch(ctx, types.ResourceRead, refs)
	require.NoError(t, err)
	require.ErrorIs(t, grant.Require(ctx, types.ResourceTrash, refs), ErrForbidden)
	f.batch.Facts[0].RetrievalEnabled = false
	_, err = auth.AuthorizeBatch(ctx, types.ResourceRead, refs)
	require.NoError(t, err)
	_, err = auth.AuthorizeBatch(ctx, types.ResourceRetrieve, refs)
	require.ErrorIs(t, err, ErrForbidden)
	f.batch.Facts[0].Lifecycle = assetlifecycle.Trashed
	for _, operation := range []types.ResourceOperation{
		types.ResourceRead, types.ResourceDownload, types.ResourceRetrieve, types.ResourceTrash,
	} {
		_, err = auth.AuthorizeBatch(ctx, operation, refs)
		require.ErrorIs(t, err, ErrForbidden)
	}
	for _, operation := range []types.ResourceOperation{
		types.ResourceRestore, types.ResourceInspectAsset, types.ResourceManageACL,
	} {
		_, err = auth.AuthorizeBatch(ctx, operation, refs)
		require.NoError(t, err)
	}
	_, err = auth.AuthorizeBatch(ctx, types.ResourcePurge, refs)
	require.ErrorIs(t, err, ErrForbidden, "administrator does not receive P0 purge")
}

func TestResourceAuthorizationACLPrecedenceAndSourceLimits(t *testing.T) {
	ctx, auth, f, refs := resourceAuthorizationFixture()
	fact := &f.batch.Facts[0]
	fact.ACLMode = "restrict"
	_, err := auth.AuthorizeBatch(ctx, types.ResourceRead, refs)
	require.ErrorIs(t, err, ErrForbidden, "KB access alone cannot bypass document restriction")
	fact.DocumentAllowed = true
	_, err = auth.AuthorizeBatch(ctx, types.ResourceRead, refs)
	require.NoError(t, err)
	fact.ACLMode, fact.BaseAllowed = "independent", false
	_, err = auth.AuthorizeBatch(ctx, types.ResourceRead, refs)
	require.ErrorIs(t, err, ErrForbidden)
	fact.IndependentAllowed = true
	_, err = auth.AuthorizeBatch(ctx, types.ResourceRead, refs)
	require.NoError(t, err)
	for _, field := range []*bool{&fact.ExplicitDeny, &fact.SourceAllowed, &fact.BoundaryAllowed} {
		original := *field
		*field = !original
		_, err = auth.AuthorizeBatch(ctx, types.ResourceRead, refs)
		require.ErrorIs(t, err, ErrForbidden)
		*field = original
	}
}

func TestResourceAuthorizationRejectsEveryRevocationEpoch(t *testing.T) {
	for _, version := range []string{"identity", "credential", "membership", "acl", "source", "life", "policy"} {
		t.Run(version, func(t *testing.T) {
			ctx, auth, f, refs := resourceAuthorizationFixture()
			grant, err := auth.AuthorizeBatch(ctx, types.ResourceTrash, refs)
			require.NoError(t, err)
			v := &f.batch.Facts[0].Versions
			fields := map[string]*int64{
				"identity": &v.Identity, "credential": &v.Credential,
				"membership": &v.Membership, "acl": &v.ACL, "source": &v.Source,
				"life": &v.Lifecycle, "policy": &v.Protection,
			}
			*fields[version]++
			require.ErrorIs(t, grant.Require(ctx, types.ResourceTrash, refs), ErrResourceAuthorizationChanged)
		})
	}
}

func TestResourceAuthorizationBatchAndMixedWikiSources(t *testing.T) {
	ctx, auth, f, refs := resourceAuthorizationFixture()
	second := f.batch.Facts[0]
	second.KnowledgeID = "restricted-source"
	second.ACLMode = "restrict"
	f.batch.Facts = append(f.batch.Facts, second)
	refs = append(refs, second.ResourceRef)
	grant, err := auth.AuthorizeBatch(ctx, types.ResourceRetrieve, refs)
	require.ErrorIs(t, err, ErrForbidden)
	require.Nil(t, grant, "a mixed Wiki page cannot return its permitted subset as the old combined body")
	require.Equal(t, 1, f.calls, "all source facts are loaded together")
	f.batch.Facts[1].DocumentAllowed = true
	grant, err = auth.AuthorizeBatch(ctx, types.ResourceRetrieve, refs)
	require.NoError(t, err)
	require.NoError(t, grant.Require(ctx, types.ResourceRetrieve, refs))
	require.Equal(t, 3, f.calls)
	target := append([]ResourceRef(nil), refs...)
	target[0].TenantID = 8
	require.Error(t, grant.Require(ctx, types.ResourceRetrieve, target), "cross-space restore/move needs new proof")
	audit := grant.AuditSnapshot()
	audit[0].Versions.ACL++
	require.NotEqual(t, audit, grant.AuditSnapshot(), "audit output cannot mutate or restore a live grant")
}

func TestResourceAuthorizationFailsClosedAndKeepsIdentity(t *testing.T) {
	ctx, auth, f, refs := resourceAuthorizationFixture()
	f.err = errors.New("policy database unavailable")
	_, err := auth.AuthorizeBatch(ctx, types.ResourceRead, refs)
	require.ErrorIs(t, err, f.err)
	f.err = nil
	f.batch.Facts[0].ACLMode = ""
	_, err = auth.AuthorizeBatch(ctx, types.ResourceRead, refs)
	require.ErrorIs(t, err, ErrForbidden)
	f.batch.Facts[0].ACLMode = "inherit"
	f.batch.Facts[0].ValidUntil = time.Now().Add(-time.Second)
	_, err = auth.AuthorizeBatch(ctx, types.ResourceDownload, refs)
	require.ErrorIs(t, err, ErrForbidden)
	f.batch.Facts[0].ValidUntil = time.Now().Add(time.Minute)
	grant, err := auth.AuthorizeBatch(ctx, types.ResourceDownload, refs)
	require.NoError(t, err)
	other := types.WithPrincipal(ctx, types.Principal{Type: types.PrincipalWebUser, ID: "other"})
	require.Error(t, grant.Require(other, types.ResourceDownload, refs))
	var forged ResourceGrant
	require.ErrorIs(t, forged.Require(ctx, types.ResourceDownload, refs), ErrForbidden)
}

func TestResourceAuthorizationMemberConsumptionRechecksWholeBatch(t *testing.T) {
	ctx, auth, f, refs := resourceAuthorizationFixture()
	second := f.batch.Facts[0]
	second.KnowledgeID = "second"
	f.batch.Facts = append(f.batch.Facts, second)
	refs = append(refs, second.ResourceRef)
	grant, err := auth.AuthorizeBatch(ctx, types.ResourceTrash, refs)
	require.NoError(t, err)
	require.NoError(t, grant.RequireResource(ctx, types.ResourceTrash, refs[0]))
	f.batch.Facts[1].ExplicitDeny = true
	require.ErrorIs(t, grant.RequireResource(ctx, types.ResourceTrash, refs[0]), ErrForbidden)
	unknown := refs[0]
	unknown.KnowledgeID = "unrelated"
	calls := f.calls
	require.ErrorIs(t, grant.RequireResource(ctx, types.ResourceTrash, unknown), ErrForbidden)
	require.ErrorIs(t, grant.RequireResource(ctx, types.ResourceDownload, refs[0]), ErrForbidden)
	require.Equal(t, calls, f.calls, "unknown members and operations fail before the fact loader")
}

func TestResourceGovernanceNeverGrantsSensitiveContent(t *testing.T) {
	ctx, auth, f, refs := resourceAuthorizationFixture()
	f.deny = map[types.ResourceOperation]bool{types.ResourceRead: true, types.ResourceDownload: true}
	grant, err := auth.AuthorizeBatch(ctx, types.ResourceInspectAsset, refs)
	require.NoError(t, err)
	require.ErrorIs(t, grant.Require(ctx, types.ResourceRead, refs), ErrForbidden)
	_, err = auth.AuthorizeBatch(ctx, types.ResourceRead, refs)
	require.ErrorIs(t, err, ErrForbidden)
	f.batch.Facts[0].Lifecycle = assetlifecycle.Trashed
	_, err = auth.AuthorizeBatch(ctx, types.ResourceRestore, refs)
	require.NoError(t, err)
	_, err = auth.AuthorizeBatch(ctx, types.ResourceDownload, refs)
	require.ErrorIs(t, err, ErrForbidden)
}

func TestResourceAuthorizationTransferRequiresBoundDestination(t *testing.T) {
	for _, op := range []types.ResourceOperation{types.ResourceMove, types.ResourceCopy} {
		t.Run(string(op), func(t *testing.T) {
			ctx, auth, f, refs := resourceAuthorizationFixture()
			_, err := auth.AuthorizeBatch(ctx, op, refs)
			require.ErrorIs(t, err, ErrForbidden, "source authority cannot authorize a destination")
			refs[0].Destination = ResourceDestination{OrganizationID: "org", TenantID: 8, KBID: "destination"}
			fact := &f.batch.Facts[0]
			fact.ResourceRef = refs[0]
			fact.DestinationAllowed = true
			fact.AudiencePreserved = true
			fact.ProtectionPreserved = true
			fact.Versions.Destination = "destination-policy-1"
			grant, err := auth.AuthorizeBatch(ctx, op, refs)
			require.NoError(t, err)
			require.NoError(t, grant.Require(ctx, op, refs))
			for _, field := range []*bool{
				&fact.DestinationAllowed, &fact.AudiencePreserved, &fact.ProtectionPreserved,
			} {
				*field = false
				require.ErrorIs(t, grant.Require(ctx, op, refs), ErrForbidden)
				*field = true
			}
			fact.Versions.Destination = "destination-policy-2"
			require.ErrorIs(t, grant.Require(ctx, op, refs), ErrResourceAuthorizationChanged)
			fact.Versions.Destination = "destination-policy-1"
			changed := append([]ResourceRef(nil), refs...)
			changed[0].Destination.KBID = "wider-audience"
			require.ErrorIs(t, grant.Require(ctx, op, changed), ErrForbidden)
			fact.Lifecycle = assetlifecycle.Trashed
			_, err = auth.AuthorizeBatch(ctx, types.ResourceRestore, refs)
			require.ErrorIs(t, err, ErrForbidden, "P0 restore cannot override the original location")
		})
	}
}
