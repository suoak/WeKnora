package service

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

type machineReachableAgent struct {
	interfaces.AgentShareService
	lookups int
}

func (a *machineReachableAgent) TenantCanAccessKBViaSomeSharedAgent(
	context.Context, uint64, types.TenantRole, *types.KnowledgeBase,
) (bool, error) {
	a.lookups++
	return true, nil
}

func TestMachineGrantMCPRequiresDirectShareWithLiveAgentService(t *testing.T) {
	f := newGrantAuthorityFixture(t)
	ctx := machineFixtureContext(t, f, types.PrincipalMCPEndpoint)
	agents := &machineReachableAgent{}
	f.loader.agents = agents // Production supplies a nonnil AgentShareService.
	require.NoError(t, f.db.Exec(`UPDATE knowledge_bases SET tenant_id=99 WHERE id=?`, f.kbID).Error)
	require.NoError(t, f.db.Exec(`UPDATE knowledges SET tenant_id=99 WHERE id=?`, f.docID).Error)
	require.NoError(t, f.db.Exec(`UPDATE resources SET tenant_id=99`).Error)
	require.NoError(t, f.db.Exec(`UPDATE resource_bindings SET tenant_id=99`).Error)
	_, err := f.catalog.CreateAccessGrant(ctx, f.ref, time.Hour)
	require.ErrorIs(t, err, access.ErrForbidden, "a reachable shared agent is not an MCP KB share")
	f.shares.shared[f.kbID] = types.OrgRoleViewer
	token := f.issue(ctx, t)
	_, err = f.catalog.ResolveAccessGrant(context.Background(), token)
	require.NoError(t, err)
	delete(f.shares.shared, f.kbID)
	_, err = f.catalog.ResolveAccessGrant(context.Background(), token)
	require.Error(t, err)
	_, err = f.catalog.CreateAccessGrant(ctx, f.ref, time.Hour)
	require.ErrorIs(t, err, access.ErrForbidden)
	require.Zero(t, agents.lookups, "MCP must use the same nil-agent lookup as mcpserver.resolveKB")
}

func TestMachineGrantMCPAskRequiresCurrentEffectiveAgent(t *testing.T) {
	for _, ownerType := range []string{
		types.ResourceOwnerKnowledge, types.ResourceOwnerMessage, types.ResourceOwnerTemporaryDocument,
	} {
		for _, mutation := range []string{"missing", "deleted", "foreign", "internal wiki", "internal shell"} {
			t.Run(ownerType+"/"+mutation, func(t *testing.T) {
				f := newGrantAuthorityFixture(t)
				ctx := machineFixtureContext(t, f, types.PrincipalMCPEndpoint)
				require.NoError(t, f.db.Exec(`UPDATE mcp_endpoints SET tools='["ask"]'`).Error)
				if ownerType != types.ResourceOwnerKnowledge {
					bindMachineFixtureOwner(ctx, t, f, ownerType)
					require.NoError(t, f.db.Exec(`UPDATE mcp_endpoints SET knowledge_base_ids='["other"]'`).Error)
				}
				token := f.issue(ctx, t)
				require.Equal(t, ownerType, storedMachineGrant(t, f).OwnerType)
				switch mutation {
				case "missing":
					require.NoError(t, f.db.Exec(`UPDATE mcp_endpoints SET default_agent_id='missing'`).Error)
				case "deleted":
					require.NoError(t, f.db.Exec(`UPDATE custom_agents SET deleted_at=CURRENT_TIMESTAMP
WHERE id='agent-1' AND tenant_id=1`).Error)
				case "foreign":
					require.NoError(t, f.db.Exec(`UPDATE custom_agents SET tenant_id=99 WHERE id='agent-1'`).Error)
				case "internal wiki", "internal shell":
					id := types.BuiltinWikiFixerID
					if mutation == "internal shell" {
						id = types.BuiltinSkillInstallerID
					}
					require.NoError(t, f.db.Create(&types.CustomAgent{
						ID: id, TenantID: 1, Name: "Internal agent", IsBuiltin: true,
					}).Error)
					require.NoError(t, f.db.Exec(`UPDATE mcp_endpoints SET default_agent_id=?`, id).Error)
				}
				if ownerType != types.ResourceOwnerKnowledge {
					require.NoError(t, f.db.Exec(`UPDATE mcp_endpoints SET tools='["ask","read_document"]'`).Error)
				}
				_, err := f.catalog.ResolveAccessGrant(context.Background(), token)
				require.Error(t, err)
				_, err = f.catalog.CreateAccessGrant(ctx, f.ref, time.Hour)
				require.ErrorIs(t, err, access.ErrForbidden)
			})
		}
	}
}

func TestMachineGrantMCPBuiltinAndIndependentReadSemantics(t *testing.T) {
	// Use the production builtin definitions rather than inventing builtin agents.
	require.NoError(t, types.LoadBuiltinAgentsConfig(filepath.Join("..", "..", "..", "config")))
	for _, agentID := range []string{"", types.BuiltinQuickAnswerID, types.BuiltinSmartReasoningID} {
		t.Run("builtin/"+agentID, func(t *testing.T) {
			f := newGrantAuthorityFixture(t)
			ctx := machineFixtureContext(t, f, types.PrincipalMCPEndpoint)
			require.NoError(t, f.db.Exec(`UPDATE mcp_endpoints SET tools='["ask"]',default_agent_id=?`, agentID).Error)
			token := f.issue(ctx, t)
			_, err := f.catalog.ResolveAccessGrant(context.Background(), token)
			require.NoError(t, err)
		})
	}
	for _, tools := range []string{`["search_knowledge"]`, `["read_document"]`, `["ask","read_document"]`} {
		t.Run("independent/"+tools, func(t *testing.T) {
			f := newGrantAuthorityFixture(t)
			ctx := machineFixtureContext(t, f, types.PrincipalMCPEndpoint)
			require.NoError(t, f.db.Exec(`UPDATE mcp_endpoints SET tools=?,default_agent_id='missing'`, tools).Error)
			token := f.issue(ctx, t)
			_, err := f.catalog.ResolveAccessGrant(context.Background(), token)
			require.NoError(t, err, "independent retrieval does not require ask's agent")
			if tools == `["ask","read_document"]` {
				require.NoError(t, f.db.Exec(`UPDATE mcp_endpoints SET tools='["ask"]'`).Error)
				_, err = f.catalog.ResolveAccessGrant(context.Background(), token)
				require.Error(t, err, "after read removal, ask's unavailable agent must retract this URL")
				_, err = f.catalog.CreateAccessGrant(ctx, f.ref, time.Hour)
				require.ErrorIs(t, err, access.ErrForbidden)
			}
		})
	}
	// Endpoint KB selectors can override an ask agent's own empty selection.
	f := newGrantAuthorityFixture(t)
	ctx := machineFixtureContext(t, f, types.PrincipalMCPEndpoint)
	require.NoError(t, f.db.Exec(`UPDATE mcp_endpoints SET tools='["ask"]'`).Error)
	require.NoError(t, f.db.Exec(`UPDATE custom_agents SET config='{"kb_selection_mode":"none"}'`).Error)
	token := f.issue(ctx, t)
	_, err := f.catalog.ResolveAccessGrant(context.Background(), token)
	require.NoError(t, err)
}

func TestMachineGrantOwnedAgentLegacySelection(t *testing.T) {
	for _, kind := range []string{types.PrincipalIMUser, types.PrincipalEmbedSession} {
		for _, tc := range []struct {
			name, config string
			allowed      bool
		}{
			{"legacy selected", `{"knowledge_bases":["grant-kb"]}`, true},
			{"all", `{"kb_selection_mode":"all"}`, true},
			{"none", `{"kb_selection_mode":"none","knowledge_bases":["grant-kb"]}`, false},
			{"empty selected", `{"kb_selection_mode":"selected","knowledge_bases":[]}`, false},
			{"empty legacy", `{"knowledge_bases":[]}`, false},
			{"other KB", `{"knowledge_bases":["other"]}`, false},
			{"unknown mode", `{"kb_selection_mode":"invalid","knowledge_bases":["grant-kb"]}`, false},
		} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				f := newGrantAuthorityFixture(t)
				ctx := machineFixtureContext(t, f, kind)
				token := f.issue(ctx, t)
				require.NoError(t, f.db.Exec(`UPDATE custom_agents SET config=? WHERE id='agent-1'`, tc.config).Error)
				_, redeemErr := f.catalog.ResolveAccessGrant(context.Background(), token)
				_, issueErr := f.catalog.CreateAccessGrant(ctx, f.ref, time.Hour)
				if tc.allowed {
					require.NoError(t, redeemErr)
					require.NoError(t, issueErr)
				} else {
					require.Error(t, redeemErr)
					require.ErrorIs(t, issueErr, access.ErrForbidden)
				}
			})
		}
	}
}

func revokeMachineFixtureSource(t *testing.T, f *grantAuthorityFixture) {
	t.Helper()
	require.NoError(t, f.db.Exec(`INSERT INTO feishu_legacy_resources
(id,tenant_id,knowledge_base_id,data_source_id,external_id,knowledge_id,state)
VALUES('revoked-origin',1,'grant-kb','source-a','external-a','grant-doc','revoked')`).Error)
}

func TestMachineGrantRevokedBytesCannotReviveThroughChatOwner(t *testing.T) {
	for _, ownerType := range []string{types.ResourceOwnerMessage, types.ResourceOwnerTemporaryDocument} {
		t.Run(ownerType, func(t *testing.T) {
			f := newGrantAuthorityFixture(t)
			ctx := machineFixtureContext(t, f, types.PrincipalMCPEndpoint)
			bindMachineFixtureOwner(ctx, t, f, ownerType)
			require.NoError(t, f.db.Exec(`UPDATE mcp_endpoints SET knowledge_base_ids='["other"]'`).Error)
			token := f.issue(ctx, t)
			require.Equal(t, ownerType, storedMachineGrant(t, f).OwnerType)
			revokeMachineFixtureSource(t, f)
			guard, ok := f.catalog.(interface {
				CheckAssetResourceRead(context.Context, string) error
			})
			require.True(t, ok)
			require.ErrorIs(t, guard.CheckAssetResourceRead(ctx, f.ref), types.ErrAssetNotVisible)
			_, err := f.catalog.ResolveAccessGrant(context.Background(), token)
			require.Error(t, err, "historical chat capability cannot revive revoked knowledge bytes")
			_, err = f.catalog.CreateAccessGrant(ctx, f.ref, time.Hour)
			require.ErrorIs(t, err, types.ErrAssetNotVisible)
			require.EqualValues(t, 1, f.grantCount(t), "no replacement chat capability was minted")
		})
	}
}

func TestMachineGrantIndependentKnowledgeOriginSurvivesOtherSourceRevocation(t *testing.T) {
	for _, ownerType := range []string{types.ResourceOwnerMessage, types.ResourceOwnerTemporaryDocument} {
		t.Run(ownerType, func(t *testing.T) {
			f := newGrantAuthorityFixture(t)
			ctx := machineFixtureContext(t, f, types.PrincipalMCPEndpoint)
			bindMachineFixtureOwner(ctx, t, f, ownerType)
			require.NoError(t, f.db.Exec(`INSERT INTO knowledge_bases
(id,tenant_id,name,type,embedding_model_id,summary_model_id)
VALUES('source-b-kb',1,'Independent source B','document','','')`).Error)
			require.NoError(t, f.db.Exec(`INSERT INTO knowledges
(id,tenant_id,knowledge_base_id,type,title,source,file_name,file_hash,parse_status,enable_status,channel)
VALUES('z-source-b-doc',1,'source-b-kb','file','Source B','synthetic-local','b.png','fixture-file-hash',
'completed','enabled','web')`).Error)
			require.NoError(t, f.catalog.Bind(ctx, f.ref, types.ResourceOwnerKnowledge,
				"z-source-b-doc", types.ResourceRelationExtractedImage))
			require.NoError(t, f.db.Exec(`UPDATE mcp_endpoints SET knowledge_base_ids='[]'`).Error)
			oldToken := f.issue(ctx, t)
			require.Equal(t, f.docID, storedMachineGrant(t, f).OwnerID)
			revokeMachineFixtureSource(t, f)
			_, err := f.catalog.ResolveAccessGrant(context.Background(), oldToken)
			require.Error(t, err, "the old capability still names revoked source A")
			newToken := f.issue(ctx, t)
			var grant types.ResourceAccessGrant
			require.NoError(t, f.db.Where("owner_id=?", "z-source-b-doc").Take(&grant).Error)
			require.Equal(t, types.ResourceOwnerKnowledge, grant.OwnerType)
			_, err = f.catalog.ResolveAccessGrant(context.Background(), newToken)
			require.NoError(t, err, "source B independently claims and authorizes these same bytes")
		})
	}
}
