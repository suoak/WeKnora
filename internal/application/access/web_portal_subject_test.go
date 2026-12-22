package access

import (
	"context"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

type webSubjectStore struct {
	*fakeWebPortalStore
	grants map[types.DocumentOperation]*types.DocumentSubjectGrant
}

func (s *webSubjectStore) LoadDocumentSubjectGrant(_ context.Context, document, user string,
	operation types.DocumentOperation,
) (*types.DocumentSubjectGrant, error) {
	if grant := s.grants[operation]; grant != nil {
		copy := *grant
		return &copy, nil
	}
	return &types.DocumentSubjectGrant{}, nil
}

func TestWebSharedRestrictedDocumentRequiresBothLiveVersionedSubjectGrants(t *testing.T) {
	for _, change := range []string{
		"allowed", "missing_read", "missing_search", "revoked", "version", "foreign_user", "explicit_deny",
		"pending_inherit", "unknown_policy", "unknown_acl", "unknown_state",
	} {
		t.Run(change, func(t *testing.T) {
			r, _, members, _ := newWebWorkspaceFixture()
			members.members["user-a"] = members.members["user-a"][:2]
			ctx := webUserContext("user-a", 1, types.TenantRoleAdmin)
			ws, err := r.Resolve(ctx, &types.KnowledgeScope{Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces})
			require.NoError(t, err)
			kb := &types.KnowledgeBase{ID: "shared", TenantID: 3, Type: "document"}
			snapshot := makePublishedSnapshot("user-a", 3, kb.ID, "doc")
			now, reviewer := time.Now(), "reviewer"
			snapshot.Documents[0].Channel = "web"
			snapshot.Documents[0].EnterprisePolicy = types.EnterprisePolicy{
				State: "approved", Policy: types.EnterprisePolicyRestricted, ContentClass: "ordinary",
				SourceACLState: "local", Revision: 1, ResourceVersion: "v1", ProposedBy: "owner",
				ReviewedBy: &reviewer, ReviewedAt: &now,
			}
			store := &webSubjectStore{fakeWebPortalStore: &fakeWebPortalStore{
				snapshots: map[string]*types.EnterpriseReadSnapshot{kb.ID: snapshot},
			}, grants: map[types.DocumentOperation]*types.DocumentSubjectGrant{}}
			for _, op := range []types.DocumentOperation{types.DocumentRead, types.DocumentSearch} {
				store.grants[op] = &types.DocumentSubjectGrant{
					KnowledgeID: "doc", UserID: "user-a", Operation: op,
					State: "approved", Revision: 1, ResourceVersion: "v1",
				}
			}
			lookup := boundWebSharedLookup{webKBLookup{kb.ID: kb}, store}
			shares := permissionLookupFunc(
				func(context.Context, string, uint64, types.TenantRole) (types.OrgMemberRole, bool, error) {
					return types.OrgRoleViewer, true, nil
				},
			)
			shared, err := ResolveWebSharedRead(ctx, ws, 2, kb, lookup, shares, nil)
			require.NoError(t, err)
			target, err := shared.TextTarget(ctx, store)
			require.NoError(t, err)
			require.NoError(t, target.CheckDocumentID(ctx, "doc"))
			switch change {
			case "missing_read":
				delete(store.grants, types.DocumentRead)
			case "missing_search":
				delete(store.grants, types.DocumentSearch)
			case "revoked":
				store.grants[types.DocumentSearch].State = "revoked"
			case "version":
				store.grants[types.DocumentRead].ResourceVersion = "old"
			case "foreign_user":
				store.grants[types.DocumentRead].UserID = "other"
			case "explicit_deny":
				snapshot.Documents[0].Policy = types.EnterprisePolicyDeny
			case "pending_inherit":
				snapshot.Documents[0].Policy = types.EnterprisePolicyInherit
				snapshot.Documents[0].State = types.EnterprisePolicyPending
			case "unknown_policy":
				snapshot.Documents[0].Policy = "future_policy"
			case "unknown_acl":
				snapshot.Documents[0].Policy = types.EnterprisePolicyInherit
				snapshot.Documents[0].SourceACLState = "future_acl"
			case "unknown_state":
				snapshot.Documents[0].Policy = types.EnterprisePolicyInherit
				snapshot.Documents[0].State = "future_state"
			}
			err = target.CheckDocumentID(ctx, "doc")
			if change == "allowed" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}
