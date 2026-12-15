package access

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

type webMessageDocs map[string]*types.Knowledge

func (m webMessageDocs) GetKnowledgeByIDOnly(_ context.Context, id string) (*types.Knowledge, error) {
	if row := m[id]; row != nil {
		clone := *row
		return &clone, nil
	}
	return nil, ErrNotFound
}

type webMessageFileBindings struct {
	kbIDs []string
	err   error
}

func (b *webMessageFileBindings) GetMessageFileBindings(
	_ context.Context, _ uint64, _, _ string,
) (*types.MessageFileBindings, error) {
	if b.err != nil {
		return nil, b.err
	}
	return &types.MessageFileBindings{KnowledgeBaseIDs: b.kbIDs}, nil
}

type recordingFileCatalog struct {
	resource *types.StoredResource
	tenant   uint64
	err      error
}

func (c *recordingFileCatalog) ResolvePath(ctx context.Context, ref string) (string, *types.StoredResource, error) {
	c.tenant = types.MustTenantIDFromContext(ctx)
	if c.err != nil {
		return "", nil, c.err
	}
	if c.resource == nil {
		return ref, nil, nil
	}
	return c.resource.PhysicalPath, c.resource, nil
}

const (
	webHandleB = "resource://WiEbHaNdLeBbBbBbBbBbBb"
	webHandleD = "resource://WiEbHaNdLeDdDdDdDdDdDd"
)

type webMessageFixture struct {
	resolver *WebWorkspaceAccessResolver
	users    *stubWebUsers
	members  *stubWebMembers
	kbs      webKBLookup
	docs     webMessageDocs
	binding  *fileBinding
	catalog  *recordingFileCatalog
	bindings *webMessageFileBindings
	ctx      context.Context
	message  *types.Message
	deps     WebMessageFileDeps
}

func newWebMessageFixture(handle string) *webMessageFixture {
	docUpdated := time.Date(2026, 12, 15, 8, 0, 0, 0, time.UTC)
	resolver, users, members, _ := newWebWorkspaceFixture()
	kbs := webKBLookup{
		"kb-b": {ID: "kb-b", TenantID: 2},
		"kb-d": {ID: "kb-d", TenantID: 4},
	}
	docs := webMessageDocs{
		"doc-b": {ID: "doc-b", KnowledgeBaseID: "kb-b", TenantID: 2, EnableStatus: "enabled", UpdatedAt: docUpdated},
		"doc-d": {ID: "doc-d", KnowledgeBaseID: "kb-d", TenantID: 4, EnableStatus: "enabled"},
	}
	binding := &fileBinding{allowed: true}
	fileBindings := &webMessageFileBindings{kbIDs: []string{"kb-b"}}
	catalog := &recordingFileCatalog{resource: &types.StoredResource{
		Handle: "WiEbHaNdLeBbBbBbBbBbBb", TenantID: 2,
		PhysicalPath: "local://2/exports/chart.png", OriginalName: "chart.png",
	}}
	message := &types.Message{
		ID: "msg-scoped", Role: "assistant", AgentTenantID: 2, IsCompleted: true, Content: "![chart](" + handle + ")",
		KnowledgeReferences: types.References{{
			KnowledgeID: "doc-b", KnowledgeBaseID: "kb-b", Content: "![chart](" + handle + ")",
		}},
		ExecutionContext: types.MessageExecutionContext{
			KnowledgeScope: &types.KnowledgeScope{
				Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces,
			},
			KnowledgeEvidence: types.References{{
				KnowledgeID: "doc-b", KnowledgeBaseID: "kb-b",
				Metadata: map[string]string{
					"tenant_id":             "2",
					"web_source_updated_at": docUpdated.Format(time.RFC3339Nano),
				},
			}},
			KnowledgeEvidenceVerified: true,
		},
	}
	return &webMessageFixture{
		resolver: resolver, users: users, members: members, kbs: kbs, docs: docs,
		binding: binding, catalog: catalog, bindings: fileBindings,
		ctx: webUserContext("user-a", 1, types.TenantRoleAdmin), message: message,
		deps: WebMessageFileDeps{
			Resolver: resolver, KnowledgeBases: kbs, Documents: docs,
			Bindings: binding, FileBindings: fileBindings,
		},
	}
}

func TestWebMessageFileAllowsLiveWorkspaceBSource(t *testing.T) {
	f := newWebMessageFixture(webHandleB)
	file, err := ResolveWebMessageFile(f.ctx, f.message, webHandleB, f.catalog, f.deps)
	require.NoError(t, err)
	require.Equal(t, uint64(2), file.OwnerTenantID)
	require.Equal(t, "local://2/exports/chart.png", file.Path)
	require.Equal(t, "chart.png", file.Filename)
	require.Equal(t, uint64(1), f.catalog.tenant,
		"storage resolution runs under the original caller tenant before proof")
	require.Equal(t, "kb-b", f.binding.kb)
	require.Equal(t, uint64(2), f.binding.tenant)
}

func TestWebMessageFileDeniesWorkspaceDAndPortalPublic(t *testing.T) {
	f := newWebMessageFixture(webHandleD)
	f.message.Content = "![secret](" + webHandleD + ")"
	f.message.KnowledgeReferences = types.References{{
		KnowledgeID: "doc-d", KnowledgeBaseID: "kb-d", Content: "![secret](" + webHandleD + ")",
	}}
	f.catalog.resource = &types.StoredResource{
		Handle: "WiEbHaNdLeDdDdDdDdDdDd", TenantID: 4, PhysicalPath: "local://4/exports/chart.png",
	}
	f.bindings.kbIDs = []string{"kb-d"}
	_, err := ResolveWebMessageFile(f.ctx, f.message, webHandleD, f.catalog, f.deps)
	require.ErrorIs(t, err, ErrForbidden)
}

func TestWebMessageFileDeniesForgedSourceResourcesAndScopes(t *testing.T) {
	t.Run("reference not in stored message", func(t *testing.T) {
		f := newWebMessageFixture(webHandleB)
		_, err := ResolveWebMessageFile(f.ctx, f.message, "resource://OtherHandle0000000000", f.catalog, f.deps)
		require.ErrorIs(t, err, ErrForbidden)
	})
	t.Run("tool argument is not evidence", func(t *testing.T) {
		f := newWebMessageFixture(webHandleB)
		f.message.Content = ""
		f.message.KnowledgeReferences = nil
		f.message.AgentSteps = types.AgentSteps{{
			ToolCalls: []types.ToolCall{{Args: map[string]interface{}{"file": webHandleB}}},
		}}
		_, err := ResolveWebMessageFile(f.ctx, f.message, webHandleB, f.catalog, f.deps)
		require.ErrorIs(t, err, ErrForbidden)
	})
	t.Run("raw locator without catalog resource", func(t *testing.T) {
		f := newWebMessageFixture(webHandleB)
		f.catalog.resource = nil
		_, err := ResolveWebMessageFile(f.ctx, f.message, webHandleB, f.catalog, f.deps)
		require.ErrorIs(t, err, ErrForbidden)
	})
	t.Run("forged document kb mismatch", func(t *testing.T) {
		f := newWebMessageFixture(webHandleB)
		f.message.KnowledgeReferences[0].KnowledgeBaseID = "kb-d"
		_, err := ResolveWebMessageFile(f.ctx, f.message, webHandleB, f.catalog, f.deps)
		require.ErrorIs(t, err, ErrForbidden)
	})
	t.Run("forged snapshot kb filter", func(t *testing.T) {
		f := newWebMessageFixture(webHandleB)
		f.message.ExecutionContext.KnowledgeScope.KnowledgeBaseIDs = []string{"kb-missing"}
		_, err := ResolveWebMessageFile(f.ctx, f.message, webHandleB, f.catalog, f.deps)
		require.ErrorIs(t, err, ErrForbidden)
	})
	t.Run("malformed snapshot mode", func(t *testing.T) {
		f := newWebMessageFixture(webHandleB)
		f.message.ExecutionContext.KnowledgeScope.Mode = "forged"
		_, err := ResolveWebMessageFile(f.ctx, f.message, webHandleB, f.catalog, f.deps)
		require.ErrorIs(t, err, ErrForbidden)
	})
	t.Run("resource tenant outside verified kb", func(t *testing.T) {
		f := newWebMessageFixture(webHandleB)
		f.catalog.resource.TenantID = 3
		_, err := ResolveWebMessageFile(f.ctx, f.message, webHandleB, f.catalog, f.deps)
		require.ErrorIs(t, err, ErrForbidden)
	})
	t.Run("kb binding denied", func(t *testing.T) {
		f := newWebMessageFixture(webHandleB)
		f.binding.allowed = false
		_, err := ResolveWebMessageFile(f.ctx, f.message, webHandleB, f.catalog, f.deps)
		require.ErrorIs(t, err, ErrForbidden)
	})
	t.Run("message binding missing kb", func(t *testing.T) {
		f := newWebMessageFixture(webHandleB)
		f.bindings.kbIDs = []string{"kb-other"}
		_, err := ResolveWebMessageFile(f.ctx, f.message, webHandleB, f.catalog, f.deps)
		require.ErrorIs(t, err, ErrForbidden)
	})
	t.Run("missing server deps fails closed", func(t *testing.T) {
		f := newWebMessageFixture(webHandleB)
		f.deps.FileBindings = nil
		_, err := ResolveWebMessageFile(f.ctx, f.message, webHandleB, f.catalog, f.deps)
		require.ErrorIs(t, err, ErrForbidden)
	})
}

func TestWebMessageFileRequiresCompleteVerifiedEvidenceClosure(t *testing.T) {
	t.Run("verified closure with uncited source allows cited B", func(t *testing.T) {
		f := newWebMessageFixture(webHandleB)
		f.docs["doc-b-uncited"] = &types.Knowledge{
			ID: "doc-b-uncited", KnowledgeBaseID: "kb-b", TenantID: 2, EnableStatus: "enabled",
			UpdatedAt: time.Date(2026, 12, 14, 8, 0, 0, 0, time.UTC),
		}
		f.message.ExecutionContext.KnowledgeEvidence = append(
			f.message.ExecutionContext.KnowledgeEvidence,
			&types.SearchResult{
				KnowledgeID: "doc-b-uncited", KnowledgeBaseID: "kb-b",
				Metadata: map[string]string{
					"tenant_id":             "2",
					"web_source_updated_at": "2026-12-14T08:00:00Z",
				},
			},
		)
		file, err := ResolveWebMessageFile(f.ctx, f.message, webHandleB, f.catalog, f.deps)
		require.NoError(t, err)
		require.Equal(t, uint64(2), file.OwnerTenantID)
	})
	t.Run("verified empty closure cannot back a cited source", func(t *testing.T) {
		f := newWebMessageFixture(webHandleB)
		f.message.ExecutionContext.KnowledgeEvidence = types.References{}
		_, err := ResolveWebMessageFile(f.ctx, f.message, webHandleB, f.catalog, f.deps)
		require.ErrorIs(t, err, ErrForbidden)
	})
	t.Run("missing verified flag with evidence fails closed", func(t *testing.T) {
		f := newWebMessageFixture(webHandleB)
		f.message.ExecutionContext.KnowledgeEvidenceVerified = false
		f.message.ExecutionContext.KnowledgeEvidence = nil
		_, err := ResolveWebMessageFile(f.ctx, f.message, webHandleB, f.catalog, f.deps)
		require.ErrorIs(t, err, ErrForbidden)
	})
	t.Run("verified evidence revoked B document fails closed", func(t *testing.T) {
		f := newWebMessageFixture(webHandleB)
		f.docs["doc-b-revoked"] = &types.Knowledge{
			ID: "doc-b-revoked", KnowledgeBaseID: "kb-b", TenantID: 2, EnableStatus: "disabled",
		}
		f.message.ExecutionContext.KnowledgeEvidence = append(
			f.message.ExecutionContext.KnowledgeEvidence,
			&types.SearchResult{KnowledgeID: "doc-b-revoked", KnowledgeBaseID: "kb-b"},
		)
		_, err := ResolveWebMessageFile(f.ctx, f.message, webHandleB, f.catalog, f.deps)
		require.ErrorIs(t, err, ErrForbidden)
	})
	t.Run("verified evidence metadata tenant mismatch fails closed", func(t *testing.T) {
		f := newWebMessageFixture(webHandleB)
		f.message.ExecutionContext.KnowledgeEvidence[0].Metadata["tenant_id"] = "3"
		_, err := ResolveWebMessageFile(f.ctx, f.message, webHandleB, f.catalog, f.deps)
		require.ErrorIs(t, err, ErrForbidden)
	})
	t.Run("verified evidence updated_at mismatch fails closed", func(t *testing.T) {
		f := newWebMessageFixture(webHandleB)
		f.message.ExecutionContext.KnowledgeEvidence[0].Metadata["web_source_updated_at"] = "2026-01-01T00:00:00Z"
		_, err := ResolveWebMessageFile(f.ctx, f.message, webHandleB, f.catalog, f.deps)
		require.ErrorIs(t, err, ErrForbidden)
	})
	t.Run("cited document outside verified closure fails closed", func(t *testing.T) {
		f := newWebMessageFixture(webHandleB)
		f.docs["doc-b-extra"] = &types.Knowledge{
			ID: "doc-b-extra", KnowledgeBaseID: "kb-b", TenantID: 2, EnableStatus: "enabled",
		}
		f.message.KnowledgeReferences = append(f.message.KnowledgeReferences, &types.SearchResult{
			KnowledgeID: "doc-b-extra", KnowledgeBaseID: "kb-b",
		})
		_, err := ResolveWebMessageFile(f.ctx, f.message, webHandleB, f.catalog, f.deps)
		require.ErrorIs(t, err, ErrForbidden)
	})
}

func TestWebMessageFileRevokedMembershipAndDisabledUser(t *testing.T) {
	t.Run("revoked B membership", func(t *testing.T) {
		f := newWebMessageFixture(webHandleB)
		for _, member := range f.members.members["user-a"] {
			if member.TenantID == 2 {
				member.Status = types.TenantMemberStatusSuspended
			}
		}
		_, err := ResolveWebMessageFile(f.ctx, f.message, webHandleB, f.catalog, f.deps)
		require.ErrorIs(t, err, ErrForbidden)
	})
	t.Run("removed B membership selected mode", func(t *testing.T) {
		f := newWebMessageFixture(webHandleB)
		f.message.ExecutionContext.KnowledgeScope = &types.KnowledgeScope{
			Mode: types.KnowledgeScopeModeSelected, TenantIDs: []uint64{2},
		}
		f.members.members["user-a"] = f.members.members["user-a"][:1]
		_, err := ResolveWebMessageFile(f.ctx, f.message, webHandleB, f.catalog, f.deps)
		require.ErrorIs(t, err, ErrForbidden)
	})
	t.Run("disabled user", func(t *testing.T) {
		f := newWebMessageFixture(webHandleB)
		f.users.users["user-a"].IsActive = false
		_, err := ResolveWebMessageFile(f.ctx, f.message, webHandleB, f.catalog, f.deps)
		require.ErrorIs(t, err, ErrForbidden)
	})
	t.Run("api key principal", func(t *testing.T) {
		f := newWebMessageFixture(webHandleB)
		keyed := types.WithTenantAPIKeyScope(f.ctx, types.TenantAPIKeyScope{FullAccess: true})
		_, err := ResolveWebMessageFile(keyed, f.message, webHandleB, f.catalog, f.deps)
		require.ErrorIs(t, err, ErrForbidden)
	})
}

func TestWebMessageFileDocumentRestrictionsAndCollaboratorErrors(t *testing.T) {
	t.Run("document disabled", func(t *testing.T) {
		f := newWebMessageFixture(webHandleB)
		f.docs["doc-b"].EnableStatus = "disabled"
		_, err := ResolveWebMessageFile(f.ctx, f.message, webHandleB, f.catalog, f.deps)
		require.ErrorIs(t, err, ErrForbidden)
	})
	t.Run("document deleted", func(t *testing.T) {
		f := newWebMessageFixture(webHandleB)
		f.docs["doc-b"].ParseStatus = types.ParseStatusDeleting
		_, err := ResolveWebMessageFile(f.ctx, f.message, webHandleB, f.catalog, f.deps)
		require.ErrorIs(t, err, ErrForbidden)
	})
	t.Run("policy selects other document", func(t *testing.T) {
		f := newWebMessageFixture(webHandleB)
		f.deps.Policy = &webTestPolicy{selection: WebDocumentSelection{
			Mode: WebDocumentsSelected, IDs: []string{"doc-other"},
		}}
		_, err := ResolveWebMessageFile(f.ctx, f.message, webHandleB, f.catalog, f.deps)
		require.ErrorIs(t, err, ErrForbidden)
	})
	t.Run("policy empty selected is none", func(t *testing.T) {
		f := newWebMessageFixture(webHandleB)
		f.deps.Policy = &webTestPolicy{selection: WebDocumentSelection{
			Mode: WebDocumentsSelected, IDs: nil,
		}}
		_, err := ResolveWebMessageFile(f.ctx, f.message, webHandleB, f.catalog, f.deps)
		require.ErrorIs(t, err, ErrForbidden)
	})
	t.Run("binding lookup error is not ignored", func(t *testing.T) {
		f := newWebMessageFixture(webHandleB)
		f.binding.err = errors.New("binding database down")
		_, err := ResolveWebMessageFile(f.ctx, f.message, webHandleB, f.catalog, f.deps)
		require.ErrorIs(t, err, ErrForbidden)
	})
	t.Run("file binding lookup error is not ignored", func(t *testing.T) {
		f := newWebMessageFixture(webHandleB)
		f.bindings.err = errors.New("binding database down")
		_, err := ResolveWebMessageFile(f.ctx, f.message, webHandleB, f.catalog, f.deps)
		require.ErrorIs(t, err, ErrForbidden)
	})
}

func TestAuthorizeScopedMessageSharedSeam(t *testing.T) {
	t.Run("completed verified B message returns live scope", func(t *testing.T) {
		f := newWebMessageFixture(webHandleB)
		ctx, scope, err := AuthorizeScopedMessage(f.ctx, f.message, WebScopedMessageDeps{
			Resolver: f.resolver, KnowledgeBases: f.kbs, Documents: f.docs,
		})
		require.NoError(t, err)
		require.NotNil(t, scope)
		require.NoError(t, scope.CheckKnowledgeBase(ctx, "kb-b", 2))
	})
	t.Run("proven empty closure allows body-only authorization", func(t *testing.T) {
		f := newWebMessageFixture(webHandleB)
		f.message.KnowledgeReferences = nil
		f.message.ExecutionContext.KnowledgeEvidence = types.References{}
		_, scope, err := AuthorizeScopedMessage(f.ctx, f.message, WebScopedMessageDeps{
			Resolver: f.resolver, KnowledgeBases: f.kbs, Documents: f.docs,
		})
		require.NoError(t, err)
		require.NotNil(t, scope)
	})
	t.Run("proven empty closure cannot back citations", func(t *testing.T) {
		f := newWebMessageFixture(webHandleB)
		f.message.ExecutionContext.KnowledgeEvidence = types.References{}
		_, _, err := AuthorizeScopedMessage(f.ctx, f.message, WebScopedMessageDeps{
			Resolver: f.resolver, KnowledgeBases: f.kbs, Documents: f.docs,
		})
		require.ErrorIs(t, err, ErrForbidden)
	})
	t.Run("pending message is not replay authorized", func(t *testing.T) {
		f := newWebMessageFixture(webHandleB)
		f.message.IsCompleted = false
		_, _, err := AuthorizeScopedMessage(f.ctx, f.message, WebScopedMessageDeps{
			Resolver: f.resolver, KnowledgeBases: f.kbs, Documents: f.docs,
		})
		require.ErrorIs(t, err, ErrForbidden)
	})
	t.Run("user role is not body authorized", func(t *testing.T) {
		f := newWebMessageFixture(webHandleB)
		f.message.Role = "user"
		_, _, err := AuthorizeScopedMessage(f.ctx, f.message, WebScopedMessageDeps{
			Resolver: f.resolver, KnowledgeBases: f.kbs, Documents: f.docs,
		})
		require.ErrorIs(t, err, ErrForbidden)
	})
	t.Run("unverified proof is denied", func(t *testing.T) {
		f := newWebMessageFixture(webHandleB)
		f.message.ExecutionContext.KnowledgeEvidenceVerified = false
		_, _, err := AuthorizeScopedMessage(f.ctx, f.message, WebScopedMessageDeps{
			Resolver: f.resolver, KnowledgeBases: f.kbs, Documents: f.docs,
		})
		require.ErrorIs(t, err, ErrForbidden)
	})
	t.Run("revoked B membership stops body authorization", func(t *testing.T) {
		f := newWebMessageFixture(webHandleB)
		for _, member := range f.members.members["user-a"] {
			if member.TenantID == 2 {
				member.Status = types.TenantMemberStatusSuspended
			}
		}
		_, _, err := AuthorizeScopedMessage(f.ctx, f.message, WebScopedMessageDeps{
			Resolver: f.resolver, KnowledgeBases: f.kbs, Documents: f.docs,
		})
		require.ErrorIs(t, err, ErrForbidden)
	})
	t.Run("disabled user is denied", func(t *testing.T) {
		f := newWebMessageFixture(webHandleB)
		f.users.users["user-a"].IsActive = false
		_, _, err := AuthorizeScopedMessage(f.ctx, f.message, WebScopedMessageDeps{
			Resolver: f.resolver, KnowledgeBases: f.kbs, Documents: f.docs,
		})
		require.ErrorIs(t, err, ErrForbidden)
	})
	t.Run("api key principal is denied", func(t *testing.T) {
		f := newWebMessageFixture(webHandleB)
		keyed := types.WithTenantAPIKeyScope(f.ctx, types.TenantAPIKeyScope{FullAccess: true})
		_, _, err := AuthorizeScopedMessage(keyed, f.message, WebScopedMessageDeps{
			Resolver: f.resolver, KnowledgeBases: f.kbs, Documents: f.docs,
		})
		require.ErrorIs(t, err, ErrForbidden)
	})
	t.Run("nil policy fails closed when document ACL reads are enabled", func(t *testing.T) {
		f := newWebMessageFixture(webHandleB)
		_, _, err := AuthorizeScopedMessage(f.ctx, f.message, WebScopedMessageDeps{
			Resolver: f.resolver, KnowledgeBases: f.kbs, Documents: aclGateDocs{webMessageDocs: f.docs},
		})
		require.ErrorIs(t, err, ErrForbidden)
	})
	t.Run("resolver policy getter would satisfy nil-policy ACL gate", func(t *testing.T) {
		f := newWebMessageFixture(webHandleB)
		policy := &webTestPolicy{selection: WebDocumentSelection{Mode: WebDocumentsSelected, IDs: []string{"doc-b"}}}
		require.Equal(t, WebKnowledgePolicy(policy),
			effectiveWebKnowledgePolicy(policySourceStub{policy: policy}, nil))
		require.Nil(t, effectiveWebKnowledgePolicy(f.resolver, nil),
			"resolver on this branch has no KnowledgePolicy getter yet; explicit policy is required")
		explicit, _, err := AuthorizeScopedMessage(f.ctx, f.message, WebScopedMessageDeps{
			Resolver: f.resolver, KnowledgeBases: f.kbs, Documents: aclGateDocs{webMessageDocs: f.docs},
			Policy: policy,
		})
		require.NoError(t, err)
		require.NotNil(t, explicit)
	})
}

type policySourceStub struct{ policy WebKnowledgePolicy }

func (s policySourceStub) KnowledgePolicy() WebKnowledgePolicy { return s.policy }

type aclGateDocs struct{ webMessageDocs }

func (aclGateDocs) DocumentACLReadEnabled() bool { return true }

func TestLegacyMessageFilePathsFailClosedForScopedMarker(t *testing.T) {
	const ref = webHandleB
	message := &types.Message{
		ID: "msg-scoped", Role: "assistant", AgentTenantID: 2, Content: ref,
		ExecutionContext: types.MessageExecutionContext{KnowledgeScope: &types.KnowledgeScope{
			Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces,
		}},
		Artifacts: types.MessageArtifacts{{URL: ref, FileName: "chart.png"}},
	}
	catalog := &recordingFileCatalog{resource: &types.StoredResource{
		TenantID: 1, PhysicalPath: "local://1/exports/chart.png",
	}}
	agents := &agentLookup{agent: &types.CustomAgent{ID: "agent", TenantID: 2}}
	messages := &fileMessages{message: message}
	_, err := ResolveMessageFile(callerContext(), "session", "msg-scoped", ref,
		messages, agents, catalog, MessageKBShareAuthorizer{})
	require.ErrorIs(t, err, ErrForbidden)
	_, err = AuthorizeMessageFile(callerContext(), message, ref, agents, catalog, MessageKBShareAuthorizer{})
	require.ErrorIs(t, err, ErrForbidden)
	_, err = ResolveMessageArtifact(callerContext(), message, 0, agents, catalog, MessageKBShareAuthorizer{})
	require.ErrorIs(t, err, ErrForbidden)
}

var _ = time.Now
