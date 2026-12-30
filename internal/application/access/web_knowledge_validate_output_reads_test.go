package access

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

type validateOutputKBs struct {
	rows  webKBLookup
	reads []string
	read  func(context.Context, string) (*types.KnowledgeBase, error)
}

func (r *validateOutputKBs) GetKnowledgeBaseByIDOnly(ctx context.Context, id string) (*types.KnowledgeBase, error) {
	r.reads = append(r.reads, id)
	if r.read != nil {
		return r.read(ctx, id)
	}
	return r.rows.GetKnowledgeBaseByIDOnly(ctx, id)
}

type validateOutputDocs struct {
	rows   webMessageDocs
	reads  []string
	before func() error
}

func (r *validateOutputDocs) GetKnowledgeByIDOnly(ctx context.Context, id string) (*types.Knowledge, error) {
	r.reads = append(r.reads, id)
	if r.before != nil {
		if err := r.before(); err != nil {
			return nil, err
		}
	}
	return r.rows.GetKnowledgeByIDOnly(ctx, id)
}

type validateOutputReadFixture struct {
	ctx      context.Context
	resolver *WebWorkspaceAccessResolver
	users    *stubWebUsers
	members  *stubWebMembers
	kbs      *validateOutputKBs
	docs     *validateOutputDocs
}

func newValidateOutputReadFixture() *validateOutputReadFixture {
	resolver, users, members, _ := newWebWorkspaceFixture()
	stamp := time.Unix(100, 0).UTC()
	return &validateOutputReadFixture{
		ctx: webUserContext("user-a", 1, types.TenantRoleAdmin), resolver: resolver, users: users, members: members,
		kbs: &validateOutputKBs{rows: webKBLookup{
			"a": {ID: "a", TenantID: 1},
			"b": {ID: "b", TenantID: 2},
			"c": {ID: "c", TenantID: 3},
		}},
		docs: &validateOutputDocs{rows: webMessageDocs{
			"cited":   {ID: "cited", KnowledgeBaseID: "a", TenantID: 1, UpdatedAt: stamp},
			"uncited": {ID: "uncited", KnowledgeBaseID: "a", TenantID: 1, UpdatedAt: stamp},
			"other":   {ID: "other", KnowledgeBaseID: "b", TenantID: 2, UpdatedAt: stamp},
		}},
	}
}

func (f *validateOutputReadFixture) scope(
	t *testing.T, kbIDs, observed []string, policy WebKnowledgePolicy,
) *WebKnowledgeReadScope {
	t.Helper()
	ws, err := f.resolver.Resolve(f.ctx, &types.KnowledgeScope{
		Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces, KnowledgeBaseIDs: kbIDs,
	})
	require.NoError(t, err)
	kbs := make([]*types.KnowledgeBase, 0, len(kbIDs))
	for _, id := range kbIDs {
		kbs = append(kbs, f.kbs.rows[id])
	}
	scope, err := NewWebKnowledgeReadScope(f.ctx, ws, kbs, f.kbs, policy, f.docs)
	require.NoError(t, err)
	for _, id := range observed {
		require.NoError(t, scope.CheckDocument(f.ctx, f.docs.rows[id]))
	}
	f.resetReads()
	return scope
}

func (f *validateOutputReadFixture) resetReads() {
	f.kbs.reads = nil
	f.docs.reads = nil
}

func TestValidateOutputLogicalReads(t *testing.T) {
	for _, tc := range []struct {
		name        string
		kbIDs       []string
		observed    []string
		policy      WebKnowledgePolicy
		wantKBReads []string
	}{
		{
			name: "two_documents_one_kb", kbIDs: []string{"a"}, observed: []string{"cited", "uncited"},
			wantKBReads: []string{"a", "a", "a"},
		},
		{
			name: "multiple_kbs_including_unobserved", kbIDs: []string{"a", "b", "c"},
			observed: []string{"cited", "uncited", "other"}, wantKBReads: []string{"a", "a", "a", "b", "b", "c"},
		},
		{
			name: "policy_lookup", kbIDs: []string{"a"}, observed: []string{"cited", "uncited"},
			policy:      &webTestPolicy{selection: WebDocumentSelection{Mode: WebDocumentsInherit}},
			wantKBReads: []string{"a", "a", "a", "a", "a", "a"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newValidateOutputReadFixture()
			scope := f.scope(t, tc.kbIDs, tc.observed, tc.policy)
			require.NoError(t, scope.ValidateOutput(f.ctx))
			require.ElementsMatch(t, tc.wantKBReads, f.kbs.reads)
			require.ElementsMatch(t, tc.observed, f.docs.reads)
		})
	}
}

func TestValidateOutputDoesNotReusePriorAuthorization(t *testing.T) {
	t.Run("selected_kb_without_observations_is_revoked", func(t *testing.T) {
		f := newValidateOutputReadFixture()
		scope := f.scope(t, []string{"a", "b"}, []string{"cited"}, nil)
		require.NoError(t, scope.ValidateOutput(f.ctx))
		require.ElementsMatch(t, []string{"a", "a", "b"}, f.kbs.reads)
		f.resetReads()
		f.kbs.rows["b"].PrivateOwnerID = "another-user"
		require.ErrorIs(t, scope.ValidateOutput(f.ctx), ErrForbidden)
		require.Contains(t, f.kbs.reads, "b")
		require.Empty(t, f.docs.reads)
	})
	t.Run("workspace_membership_revoked", func(t *testing.T) {
		f := newValidateOutputReadFixture()
		scope := f.scope(t, []string{"b"}, []string{"other"}, nil)
		require.NoError(t, scope.ValidateOutput(f.ctx))
		for _, member := range f.members.members["user-a"] {
			if member.TenantID == 2 {
				member.Status = types.TenantMemberStatusSuspended
			}
		}
		f.resetReads()
		require.ErrorIs(t, scope.ValidateOutput(f.ctx), ErrForbidden)
		require.Empty(t, f.kbs.reads)
		require.Empty(t, f.docs.reads)
	})
	t.Run("same_id_different_caller_and_workspace", func(t *testing.T) {
		f := newValidateOutputReadFixture()
		ctxA := f.ctx
		scopeA := f.scope(t, []string{"a"}, nil, nil)
		require.NoError(t, scopeA.ValidateOutput(ctxA))
		f.users.users["user-b"] = &types.User{ID: "user-b", TenantID: 2, IsActive: true}
		f.members.members["user-b"] = []*types.TenantMember{{
			UserID: "user-b", TenantID: 2, Role: types.TenantRoleViewer, Status: types.TenantMemberStatusActive,
		}}
		f.ctx = webUserContext("user-b", 2, types.TenantRoleViewer)
		f.kbs.rows["a"] = &types.KnowledgeBase{ID: "a", TenantID: 2, PrivateOwnerID: "user-b"}
		scopeB := f.scope(t, []string{"a"}, nil, nil)
		require.ErrorIs(t, scopeA.ValidateOutput(f.ctx), ErrUnauthorized)
		require.Empty(t, f.kbs.reads)
		require.NoError(t, scopeB.ValidateOutput(f.ctx))
		require.Equal(t, []string{"a"}, f.kbs.reads)
		f.resetReads()
		require.ErrorIs(t, scopeA.ValidateOutput(ctxA), ErrForbidden)
		require.Equal(t, []string{"a"}, f.kbs.reads)
	})
}

func TestValidateOutputRereadsKBAuthorityAfterDocumentRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newValidateOutputReadFixture()
		scope := f.scope(t, []string{"a"}, []string{"cited"}, nil)
		entered, release := make(chan struct{}), make(chan struct{})
		f.docs.before = func() error {
			close(entered)
			<-release
			return nil
		}
		result := make(chan error, 1)
		go func() { result <- scope.ValidateOutput(f.ctx) }()
		// The selection check has consumed its authorized KB row. Change its
		// private owner while this same validation is reading a document.
		<-entered
		f.kbs.rows["a"].PrivateOwnerID = "another-user"
		close(release)
		require.ErrorIs(t, <-result, ErrForbidden)
		require.Equal(t, []string{"a", "a"}, f.kbs.reads)
		require.Equal(t, []string{"cited"}, f.docs.reads)
	})
}

type validateOutputPolicy struct {
	afterCheck func()
}

func (p *validateOutputPolicy) CheckKnowledgeBaseRead(context.Context, types.Caller, *types.KnowledgeBase) error {
	if p.afterCheck != nil {
		p.afterCheck()
	}
	return nil
}

func (p *validateOutputPolicy) ResolveDocuments(
	_ context.Context, _ types.Caller, row *types.KnowledgeBase,
) (WebDocumentSelection, error) {
	if row.Name == "restricted" {
		return WebDocumentSelection{Mode: WebDocumentsNone}, nil
	}
	return WebDocumentSelection{Mode: WebDocumentsInherit}, nil
}

func TestValidateOutputRereadsPolicyInputAfterKBCheck(t *testing.T) {
	f := newValidateOutputReadFixture()
	policy := &validateOutputPolicy{}
	scope := f.scope(t, []string{"a"}, nil, policy)
	policy.afterCheck = func() { f.kbs.rows["a"].Name = "restricted" }
	require.ErrorIs(t, scope.ValidateOutput(f.ctx), ErrForbidden)
	require.Equal(t, []string{"a", "a"}, f.kbs.reads)
	require.Empty(t, f.docs.reads)
}

func TestValidateOutputRejectsMissingOrChangedEvidence(t *testing.T) {
	for _, tc := range []struct {
		name      string
		change    func(*validateOutputReadFixture)
		wantReads []string
		wantErr   error
	}{
		{
			name: "missing_kb_row", change: func(f *validateOutputReadFixture) {
				f.kbs.read = func(context.Context, string) (*types.KnowledgeBase, error) { return nil, nil }
			}, wantReads: []string{"a"},
		},
		{
			name: "wrong_kb_id", change: func(f *validateOutputReadFixture) { f.kbs.rows["a"].ID = "wrong" },
			wantReads: []string{"a"},
		},
		{
			name: "wrong_kb_owner", change: func(f *validateOutputReadFixture) { f.kbs.rows["a"].TenantID = 2 },
			wantReads: []string{"a"},
		},
		{
			name: "wrong_document_id",
			change: func(f *validateOutputReadFixture) {
				f.docs.rows["uncited"].ID = "wrong"
			},
		},
		{
			name: "missing_document", change: func(f *validateOutputReadFixture) { delete(f.docs.rows, "uncited") },
			wantErr: ErrNotFound,
		},
		{
			name: "uncited_document_version", change: func(f *validateOutputReadFixture) {
				row := f.docs.rows["uncited"]
				row.UpdatedAt = row.UpdatedAt.Add(time.Second)
			},
		},
		{
			name: "uncited_document_disabled", change: func(f *validateOutputReadFixture) {
				f.docs.rows["uncited"].EnableStatus = "disabled"
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newValidateOutputReadFixture()
			scope := f.scope(t, []string{"a"}, []string{"uncited"}, nil)
			cited := types.References{{KnowledgeID: "cited", KnowledgeBaseID: "a"}}
			require.NoError(t, scope.CheckReferences(f.ctx, cited))
			f.resetReads()
			tc.change(f)
			wantErr := tc.wantErr
			if wantErr == nil {
				wantErr = ErrForbidden
			}
			require.ErrorIs(t, scope.ValidateOutput(f.ctx), wantErr)
			if tc.wantReads != nil {
				require.Equal(t, tc.wantReads, f.kbs.reads)
				require.Empty(t, f.docs.reads)
			} else {
				require.Contains(t, f.docs.reads, "uncited")
			}
		})
	}
}

func TestValidateOutputPreservesReadFailures(t *testing.T) {
	for _, tc := range []struct {
		name   string
		causes []error
		cancel bool
	}{
		{name: "query_timeout", causes: []error{context.DeadlineExceeded}},
		{name: "mixed_denial", causes: []error{context.DeadlineExceeded, ErrForbidden}},
		{name: "canceled_lookup", causes: []error{context.Canceled}, cancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newValidateOutputReadFixture()
			scope := f.scope(t, []string{"a"}, []string{"cited"}, nil)
			ctx, cancel := context.WithCancel(f.ctx)
			defer cancel()
			f.kbs.read = func(ctx context.Context, id string) (*types.KnowledgeBase, error) {
				if len(f.kbs.reads) == 1 {
					return f.kbs.rows.GetKnowledgeBaseByIDOnly(ctx, id)
				}
				if tc.cancel {
					cancel()
					return nil, ctx.Err()
				}
				return nil, errors.Join(tc.causes...)
			}
			err := scope.ValidateOutput(ctx)
			for _, cause := range tc.causes {
				require.ErrorIs(t, err, cause)
			}
			if len(tc.causes) == 1 {
				require.NotErrorIs(t, err, ErrForbidden)
			}
			if !tc.cancel {
				require.NoError(t, ctx.Err(), "repository deadline need not be the caller's deadline")
			}
			require.Equal(t, []string{"a", "a"}, f.kbs.reads)
			require.Equal(t, []string{"cited"}, f.docs.reads)
		})
	}
	t.Run("document_error_precedes_later_kb_error", func(t *testing.T) {
		f := newValidateOutputReadFixture()
		scope := f.scope(t, []string{"a"}, []string{"cited"}, nil)
		f.docs.before = func() error { return ErrNotFound }
		f.kbs.read = func(ctx context.Context, id string) (*types.KnowledgeBase, error) {
			if len(f.kbs.reads) > 1 {
				return nil, ErrForbidden
			}
			return f.kbs.rows.GetKnowledgeBaseByIDOnly(ctx, id)
		}
		err := scope.ValidateOutput(f.ctx)
		require.ErrorIs(t, err, ErrNotFound)
		require.NotErrorIs(t, err, ErrForbidden)
		require.Equal(t, []string{"a"}, f.kbs.reads)
		require.Equal(t, []string{"cited"}, f.docs.reads)
	})
}
