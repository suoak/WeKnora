package access

import (
	"context"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

type webCountedMemberLookup struct {
	boundWebSharedLookup
	calls int
}

func (l *webCountedMemberLookup) GetKnowledgeBaseByIDOnly(ctx context.Context,
	id string,
) (*types.KnowledgeBase, error) {
	l.calls++
	return l.boundWebSharedLookup.GetKnowledgeBaseByIDOnly(ctx, id)
}

type webCostSubjectStore struct {
	*fakeWebPortalStore
	afterRead func()
}

func (s *webCostSubjectStore) LoadWebDocumentReadFacts(ctx context.Context,
	target *WebTextTarget, document string,
) (*WebDocumentReadFacts, error) {
	facts, err := s.fakeWebPortalStore.LoadWebDocumentReadFacts(ctx, target, document)
	if s.afterRead != nil {
		s.afterRead()
	}
	return facts, err
}

// This counts live KB projections, not nested SQL timing. Reusing the same
// target must still observe every subsequent revocation and version change.
func TestWebMemberTargetAvoidsDuplicateParentChecksAndKeepsLiveDenials(t *testing.T) {
	for _, change := range []string{
		"allowed", "membership", "account", "private_owner", "kb_owner",
		"document_selection", "subject_version", "stamp", "cancel", "identity", "revoke_during_subject",
	} {
		t.Run(change, func(t *testing.T) {
			r, users, members, _ := newWebWorkspaceFixture()
			ctx := webUserContext("user-a", 1, types.TenantRoleAdmin)
			ws, err := r.Resolve(ctx, &types.KnowledgeScope{Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces})
			require.NoError(t, err)
			kb := &types.KnowledgeBase{ID: "member", TenantID: 2, Name: "Canonical", Type: "document"}
			snapshot := makePublishedSnapshot("user-a", 2, kb.ID, "doc")
			store := &webCostSubjectStore{fakeWebPortalStore: &fakeWebPortalStore{
				snapshots: map[string]*types.EnterpriseReadSnapshot{kb.ID: snapshot},
			}}
			lookup := &webCountedMemberLookup{boundWebSharedLookup: boundWebSharedLookup{webKBLookup{kb.ID: kb}, store}}
			policy := &webTestPolicy{selection: WebDocumentSelection{Mode: WebDocumentsInherit}}
			scope, err := NewWebKnowledgeReadScope(ctx, ws, []*types.KnowledgeBase{kb}, lookup, policy)
			require.NoError(t, err)
			target, err := NewWebMemberTextTarget(ctx, scope, kb, store)
			require.NoError(t, err)
			row := &types.Knowledge{ID: "doc", TenantID: 2, KnowledgeBaseID: kb.ID, UpdatedAt: time.Unix(100, 0)}
			require.NoError(t, target.CheckDocument(ctx, row))
			lookup.calls = 0
			selection, err := target.Documents(ctx)
			require.NoError(t, err)
			require.Equal(t, WebDocumentsInherit, selection.Mode)
			require.Equal(t, 2, lookup.calls, "one KB admission and one live document-policy projection")
			lookup.calls = 0
			require.NoError(t, target.CheckDocument(ctx, row))
			require.Equal(t, 2, lookup.calls, "subject facts do not need a second redundant parent-only admission")
			switch change {
			case "revoke_during_subject":
				store.afterRead = func() { users.users["user-a"].IsActive = false }
			case "membership":
				members.members["user-a"] = nil
			case "account":
				users.users["user-a"].IsActive = false
			case "private_owner":
				kb.PrivateOwnerID = "other"
			case "kb_owner":
				kb.TenantID = 3
			case "document_selection":
				policy.selection = WebDocumentSelection{Mode: WebDocumentsNone}
			case "subject_version":
				snapshot.Documents[0].CurrentVersion = ""
			case "stamp":
				changed := *row
				changed.UpdatedAt = changed.UpdatedAt.Add(time.Second)
				row = &changed
			case "cancel":
				cancelled, cancel := context.WithCancel(ctx)
				cancel()
				ctx = cancelled
			case "identity":
				ctx = webUserContext("other", 1, types.TenantRoleAdmin)
			}
			err = target.CheckDocument(ctx, row)
			if change == "allowed" {
				require.NoError(t, err)
			} else {
				require.Error(t, err, "retaining a target cannot retain an earlier authorization")
			}
		})
	}
}
