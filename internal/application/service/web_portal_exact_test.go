package service

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

type webPortalExactPolicyFixture struct {
	access.DocumentPolicyStore
	snapshot *types.EnterpriseReadSnapshot
	active   bool
}

func (f *webPortalExactPolicyFixture) ListPortalMCPCandidates(context.Context) ([]access.PortalKBDescriptor, error) {
	return []access.PortalKBDescriptor{{TenantID: f.snapshot.TenantID, ID: f.snapshot.KBID, Type: "document"}}, nil
}

func (f *webPortalExactPolicyFixture) LoadPublishedDocumentReadSnapshot(
	context.Context,
	string,
	uint64,
	string,
) (*types.EnterpriseReadSnapshot, error) {
	data, err := json.Marshal(f.snapshot)
	if err != nil {
		return nil, err
	}
	var cloned types.EnterpriseReadSnapshot
	err = json.Unmarshal(data, &cloned)
	return &cloned, err
}

func (f *webPortalExactPolicyFixture) IsEnterpriseEmployee(context.Context, string) (bool, error) {
	return f.active, nil
}

func (f *webPortalExactPolicyFixture) GetUserByID(_ context.Context, id string) (*types.User, error) {
	return &types.User{ID: id, IsActive: f.active}, nil
}

func webPortalExactTestBinding(
	ctx context.Context,
	t *testing.T,
	tenant uint64,
	kb, doc string,
) (context.Context, *webPortalExactPolicyFixture) {
	t.Helper()
	f := &webPortalExactPolicyFixture{active: true, snapshot: &types.EnterpriseReadSnapshot{
		UserID: types.CallerFromContext(ctx).UserID, UserActive: true, TenantID: tenant, TenantActive: true,
		PortalPublished: true, KBID: kb, KBType: "document", Documents: []types.EnterpriseDocumentState{{
			ID: doc, TenantID: tenant, KnowledgeBaseID: kb, Type: "file",
			ParseStatus: types.ParseStatusCompleted, EnableStatus: "enabled", CurrentVersion: "fixture-current",
		}},
	}}
	r := &access.WebPortalPublicResolver{Enabled: true, Directory: f, Store: f, Users: f, Employees: f}
	g, err := r.ResolveKnowledgeBase(ctx, kb)
	require.NoError(t, err)
	bound, err := g.ParsedDocumentContext(ctx, doc)
	require.NoError(t, err)
	return bound, f
}

func TestWebPortalParsedIdentityNeverExposesRawFileCapability(t *testing.T) {
	ctx := types.WithPrincipal(context.Background(), types.Principal{Type: types.PrincipalWebUser, ID: "reader"})
	ctx = types.WithCaller(ctx, types.Caller{UserID: "reader", TenantID: 2, Role: types.TenantRoleViewer})
	ctx = types.WithExecutionTenant(ctx, 2)
	read, _ := webPortalExactTestBinding(ctx, t, 1, "kb", "doc")
	// Even an inherited raw capability must not be consumed by a parsed reader.
	read = context.WithValue(
		read,
		exactPublishedFileKey{},
		&exactPublishedFileSnapshot{knowledge: "doc", filename: "secret.docx", data: []byte("secret bytes")},
	)
	read, err := types.WithExactPublishedDocumentRead(read, 1, types.ExactDocumentScope{
		TenantID: 1, KnowledgeID: "doc", KBID: "kb", Read: func(current context.Context) error {
			_, err := access.CheckWebPortalParsedDocument(current, 1, "kb", "doc")
			return err
		},
	})
	require.NoError(t, err)
	_, err = types.CheckExactPublishedDocumentRead(read)
	require.NoError(t, err)
	file, _, err := (&knowledgeService{}).GetKnowledgeFile(read, "doc")
	require.ErrorIs(t, err, types.ErrExactDocumentScope)
	require.Nil(t, file)
}
