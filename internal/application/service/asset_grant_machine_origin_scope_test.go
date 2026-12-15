package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func useIndependentMachineChatResource(ctx context.Context, t *testing.T, f *grantAuthorityFixture) {
	t.Helper()
	ref, err := f.catalog.Register(ctx, f.tenantID, "local://1/independent-chat-image.png",
		interfaces.ResourceRegistration{ContentHash: "independent-image-content", OriginalName: "image.png"})
	require.NoError(t, err)
	f.ref = ref
}

func TestMachineGrantChatCannotBorrowOutOfScopeKnowledgeOrigin(t *testing.T) {
	for _, ownerType := range []string{types.ResourceOwnerMessage, types.ResourceOwnerTemporaryDocument} {
		for _, state := range []string{"held", "revoked"} {
			t.Run(ownerType+"/"+state, func(t *testing.T) {
				f := newGrantAuthorityFixture(t)
				ctx := machineFixtureContext(t, f, types.PrincipalMCPEndpoint)
				useIndependentMachineChatResource(ctx, t, f)
				bindMachineFixtureOwner(ctx, t, f, ownerType)
				require.NoError(t, f.db.Exec(`UPDATE mcp_endpoints SET knowledge_base_ids='["other"]'`).Error)
				old := f.issue(ctx, t)
				require.Equal(t, ownerType, storedMachineGrant(t, f).OwnerType)
				// The same bytes gain formal knowledge origins. An already issued
				// chat token must observe those current source and scope constraints.
				require.NoError(t, f.catalog.Bind(ctx, f.ref, types.ResourceOwnerKnowledge,
					f.docID, types.ResourceRelationExtractedImage))
				addMachineKnowledgeOriginB(ctx, t, f)
				if state == "held" {
					restrictMachineSourceA(t, f, state)
				} else {
					revokeMachineFixtureSource(t, f)
				}
				guard := f.catalog.(interface {
					CheckAssetResourceRead(context.Context, string) error
				})
				require.NoError(t, guard.CheckAssetResourceRead(ctx, f.ref),
					"globally valid B alone is insufficient evidence for this endpoint")
				_, err := f.catalog.ResolveAccessGrant(context.Background(), old)
				require.Error(t, err, "revalidate historical chat capabilities, not just fresh minting")
				_, err = f.catalog.CreateAccessGrant(ctx, f.ref, time.Hour)
				require.Error(t, err, "both A and B are outside the endpoint scope")
				require.EqualValues(t, 1, f.grantCount(t))
				require.NoError(t, f.db.Exec(`UPDATE mcp_endpoints
SET knowledge_base_ids='["source-b-kb"]'`).Error)
				current := f.issue(ctx, t)
				var grant types.ResourceAccessGrant
				require.NoError(t, f.db.Where("owner_id=?", "z-source-b-doc").Take(&grant).Error)
				require.Equal(t, types.ResourceOwnerKnowledge, grant.OwnerType)
				_, err = f.catalog.ResolveAccessGrant(context.Background(), current)
				require.NoError(t, err, "independently authorized B retains normal access")
				require.NoError(t, f.db.Exec(`UPDATE mcp_endpoints SET knowledge_base_ids='["other"]'`).Error)
				_, err = f.catalog.ResolveAccessGrant(context.Background(), current)
				require.Error(t, err)
				_, err = f.catalog.ResolveAccessGrant(context.Background(), old)
				require.Error(t, err)
			})
		}
	}
}

func TestMachineGrantHistoricalChatOriginDependencyFailure(t *testing.T) {
	f := newGrantAuthorityFixture(t)
	ctx := machineFixtureContext(t, f, types.PrincipalMCPEndpoint)
	useIndependentMachineChatResource(ctx, t, f)
	bindMachineFixtureOwner(ctx, t, f, types.ResourceOwnerMessage)
	token := f.issue(ctx, t)
	require.NoError(t, f.catalog.Bind(ctx, f.ref, types.ResourceOwnerKnowledge,
		f.docID, types.ResourceRelationExtractedImage))
	dependency := errors.New("synthetic origin lookup failure")
	require.NoError(t, f.db.Callback().Query().Before("gorm:query").Register("test:chat-origin-dependency",
		func(tx *gorm.DB) {
			if tx.Statement.Table == "knowledges" {
				_ = tx.AddError(dependency)
			}
		}))
	t.Cleanup(func() { require.NoError(t, f.db.Callback().Query().Remove("test:chat-origin-dependency")) })
	grant := storedMachineGrant(t, f)
	require.ErrorIs(t, f.loader.RevalidateIssuedGrant(context.Background(), grant), dependency)
	_, err := f.catalog.ResolveAccessGrant(context.Background(), token)
	require.Error(t, err)
}

func TestMachineGrantHistoricalChatPreservesLaterSourceDenial(t *testing.T) {
	f := newGrantAuthorityFixture(t)
	ctx := machineFixtureContext(t, f, types.PrincipalMCPEndpoint)
	useIndependentMachineChatResource(ctx, t, f)
	bindMachineFixtureOwner(ctx, t, f, types.ResourceOwnerMessage)
	require.NoError(t, f.db.Exec(`UPDATE mcp_endpoints SET knowledge_base_ids='["other"]'`).Error)
	f.issue(ctx, t)
	grant := storedMachineGrant(t, f)
	require.NoError(t, f.catalog.Bind(ctx, f.ref, types.ResourceOwnerKnowledge,
		f.docID, types.ResourceRelationExtractedImage))
	addMachineKnowledgeOriginB(ctx, t, f)
	require.NoError(t, f.db.Exec(`INSERT INTO feishu_legacy_resources
(id,tenant_id,knowledge_base_id,data_source_id,external_id,knowledge_id,state)
VALUES('held-source-b',1,'source-b-kb','source-b','external-b','z-source-b-doc','hold')`).Error)
	require.ErrorIs(t, f.loader.RevalidateIssuedGrant(context.Background(), grant), types.ErrLegacySourceRestricted,
		"an earlier out-of-scope origin must not hide the later source restriction")
}
