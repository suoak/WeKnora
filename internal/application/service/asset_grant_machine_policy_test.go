package service

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func machineFixtureContext(t *testing.T, f *grantAuthorityFixture, kind string) context.Context {
	t.Helper()
	f.db = types.EnableLegacyReadGuards(f.db)
	f.loader.db = f.db
	var principal types.Principal
	switch kind {
	case types.PrincipalMCPEndpoint:
		require.NoError(t, f.db.Create(&types.MCPEndpoint{
			ID: "endpoint-1", TenantID: f.tenantID, Enabled: true, TokenHash: "fixture-endpoint-token-hash",
			DefaultAgentID:   "agent-1",
			KnowledgeBaseIDs: types.StringArray{f.kbID}, Tools: types.StringArray{"search_knowledge", "ask"},
		}).Error)
		principal = types.MCPEndpointPrincipal(f.tenantID, "endpoint-1")
	case types.PrincipalIMUser:
		require.NoError(t, f.db.Exec(`INSERT INTO im_channels(id,tenant_id,agent_id,platform,enabled)
VALUES('channel-1',1,'agent-1','feishu',1)`).Error)
		principal = types.Principal{Type: kind, ID: "1:channel-1:feishu:external-user"}
	case types.PrincipalEmbedSession:
		require.NoError(t, f.db.Create(&types.EmbedChannel{
			ID: "embed-1", TenantID: f.tenantID, AgentID: "agent-1", Enabled: true,
			PublishToken: "fixture-publish-token",
		}).Error)
		session := &types.Session{
			TenantID:    f.tenantID,
			Description: EmbedSessionDescription("embed-1"),
		}
		require.NoError(t, f.db.Create(session).Error)
		principal = types.EmbedSessionPrincipal(f.tenantID, "embed-1", session.ID)
		require.NoError(t, f.db.Model(session).Update("user_id", principal.StorageID()).Error)
	default:
		t.Fatalf("unsupported machine fixture %q", kind)
	}
	// An incidental administrator and an overstated request key scope must
	// disappear when persisted machine policy is reconstructed.
	ctx := types.WithPrincipal(grantWebContext(f.userID, f.tenantID), principal)
	ctx = types.WithTenantAPIKeyScope(ctx, types.TenantAPIKeyScope{
		ScopeType: types.APIKeyScopeTenant, FullAccess: true,
	})
	return ctx
}

func storedMachineGrant(t *testing.T, f *grantAuthorityFixture) *types.ResourceAccessGrant {
	t.Helper()
	var grant types.ResourceAccessGrant
	require.NoError(t, f.db.First(&grant).Error)
	return &grant
}

func TestMachineGrantLivePolicyMutations(t *testing.T) {
	for _, kind := range []string{types.PrincipalMCPEndpoint, types.PrincipalIMUser, types.PrincipalEmbedSession} {
		t.Run(kind, func(t *testing.T) {
			mutations := map[string]string{
				"inactive tenant": `UPDATE tenants SET status='inactive' WHERE id=1`,
				"private KB":      `INSERT INTO feishu_private_kbs(kb_id,owner_id) VALUES('grant-kb','A')`,
				"changed content": `UPDATE knowledges SET file_hash='changed' WHERE id='grant-doc'`,
				"trashed source": `UPDATE knowledge_asset_lifecycles SET state='trashed'
WHERE knowledge_id='grant-doc'`,
				"lifecycle generation": `UPDATE knowledge_asset_lifecycles SET version=version+2
WHERE knowledge_id='grant-doc'`,
				"revoked source": `INSERT INTO feishu_legacy_resources
(id,tenant_id,knowledge_base_id,data_source_id,external_id,knowledge_id,state)
VALUES('revoked-source',1,'grant-kb','source','external','grant-doc','revoked')`,
			}
			switch kind {
			case types.PrincipalMCPEndpoint:
				mutations["disabled endpoint"] = `UPDATE mcp_endpoints SET enabled=0`
				mutations["removed tool"] = `UPDATE mcp_endpoints SET tools='[]'`
				mutations["removed KB"] = `UPDATE mcp_endpoints SET knowledge_base_ids='["other-kb"]'`
				mutations["removed credential"] = `UPDATE mcp_endpoints SET token_hash=''`
				mutations["invented key linkage"] = `UPDATE resource_access_grants SET credential_key_id=1`
			case types.PrincipalIMUser:
				mutations["disabled channel"] = `UPDATE im_channels SET enabled=0`
				mutations["changed platform"] = `UPDATE im_channels SET platform='wecom'`
				mutations["deleted agent"] = `UPDATE custom_agents SET deleted_at=CURRENT_TIMESTAMP WHERE id='agent-1'`
				mutations["removed KB"] = `UPDATE custom_agents SET config='{"kb_selection_mode":"none"}'`
			case types.PrincipalEmbedSession:
				mutations["disabled channel"] = `UPDATE embed_channels SET enabled=0`
				mutations["removed publish token"] = `UPDATE embed_channels SET publish_token=''`
				mutations["deleted session"] = `UPDATE sessions SET deleted_at=CURRENT_TIMESTAMP WHERE id=?`
				mutations["changed session owner"] = `UPDATE sessions SET user_id='other' WHERE id=?`
				mutations["changed channel marker"] = `UPDATE sessions SET description='other' WHERE id=?`
				mutations["missing agent"] = `UPDATE embed_channels SET agent_id='missing'`
				mutations["removed KB"] = `UPDATE custom_agents
SET config='{"kb_selection_mode":"selected","knowledge_bases":[]}'`
			}
			for name, sql := range mutations {
				t.Run(name, func(t *testing.T) {
					f := newGrantAuthorityFixture(t)
					ctx := machineFixtureContext(t, f, kind)
					// Ensure there is a lifecycle row for the lifecycle mutation.
					require.NoError(t, f.db.Exec(`INSERT INTO knowledge_asset_lifecycles
(tenant_id,knowledge_id,state,version,updated_at) VALUES(1,'grant-doc','active',1,CURRENT_TIMESTAMP)
ON CONFLICT DO NOTHING`).Error)
					token := f.issue(ctx, t)
					grant := storedMachineGrant(t, f)
					require.Empty(t, grant.IssuerUserID)
					_, err := f.catalog.ResolveAccessGrant(context.Background(), token)
					require.NoError(t, err)
					var args []any
					if strings.Contains(sql, "?") {
						principal, _ := types.PrincipalFromContext(ctx)
						args = append(args, strings.SplitN(principal.ID, ":", 3)[2])
					}
					mutation := f.db.Exec(sql, args...)
					require.NoError(t, mutation.Error)
					if len(args) != 0 {
						require.EqualValues(t, 1, mutation.RowsAffected, "the mutation targets the live embed session")
					}
					_, err = f.catalog.ResolveAccessGrant(context.Background(), token)
					require.Error(t, err)
					_, err = f.loader.RevalidateIssuedGrantContext(ctx, storedMachineGrant(t, f))
					require.Error(t, err)
					if name != "invented key linkage" {
						_, err = f.catalog.CreateAccessGrant(ctx, f.ref, time.Hour)
						// Content changes allow a fresh version to be issued.
						if name != "changed content" && name != "lifecycle generation" {
							require.Error(t, err)
						} else {
							require.NoError(t, err)
						}
					}
				})
			}
		})
	}
}

func TestMachineGrantContextUsesLiveEndpointScope(t *testing.T) {
	f := newGrantAuthorityFixture(t)
	ctx := machineFixtureContext(t, f, types.PrincipalMCPEndpoint)
	f.issue(ctx, t)
	grant := storedMachineGrant(t, f)
	deadlineCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	live, err := f.loader.RevalidateIssuedGrantContext(deadlineCtx, grant)
	require.NoError(t, err)
	require.Empty(t, types.CallerFromContext(live).UserID)
	userID, _ := types.UserIDFromContext(live)
	require.Empty(t, userID)
	require.Equal(t, types.TenantRoleViewer, types.CallerFromContext(live).Role)
	principal, ok := types.PrincipalFromContext(live)
	require.True(t, ok)
	require.Equal(t, types.MCPEndpointPrincipal(1, "endpoint-1"), principal)
	scope, ok := types.TenantAPIKeyScopeFromContext(live)
	require.True(t, ok)
	require.False(t, scope.FullAccess)
	require.Zero(t, scope.KeyID)
	require.Equal(t, types.StringArray{f.kbID}, scope.KnowledgeBaseIDs)
	require.False(t, scope.HasCapability(types.APIKeyCapabilityIngest))
	_, hasDeadline := live.Deadline()
	require.True(t, hasDeadline)
	cancel()
	require.ErrorIs(t, live.Err(), context.Canceled)
}

func TestMachineGrantEmbedSessionQueryUsesRebuiltIdentity(t *testing.T) {
	f := newGrantAuthorityFixture(t)
	ctx := machineFixtureContext(t, f, types.PrincipalEmbedSession)
	principal, _ := types.PrincipalFromContext(ctx)
	queries := 0
	require.NoError(t, f.db.Callback().Query().Before("gorm:query").Register("test:embed-machine-identity",
		func(tx *gorm.DB) {
			if tx.Statement.Table != "sessions" {
				return
			}
			queries++
			loaded, ok := types.PrincipalFromContext(tx.Statement.Context)
			caller := types.CallerFromContext(tx.Statement.Context)
			if !ok || loaded != principal || caller.TenantID != f.tenantID || caller.UserID != "" ||
				caller.Role != types.TenantRoleViewer {
				_ = tx.AddError(access.ErrForbidden)
			}
		}))
	t.Cleanup(func() { require.NoError(t, f.db.Callback().Query().Remove("test:embed-machine-identity")) })
	_, _, err := f.loader.liveMachineContext(ctx, &types.ResourceAccessGrant{
		IssuerPrincipalType: principal.Type, IssuerPrincipalID: principal.ID, IssuerTenantID: f.tenantID,
	})
	require.NoError(t, err)
	require.Positive(t, queries, "the session policy must run with server-rebuilt machine identity")
}

func TestMachineGrantVisitorAndForgedSessionDenied(t *testing.T) {
	f := newGrantAuthorityFixture(t)
	ctx := machineFixtureContext(t, f, types.PrincipalEmbedSession)
	current, _ := types.PrincipalFromContext(ctx)
	sessionID := strings.SplitN(current.ID, ":", 3)[2]
	for _, principal := range []types.Principal{
		types.EmbedVisitorPrincipal(1, "embed-1", "forged-visitor"),
		types.EmbedSessionPrincipal(1, "embed-1", "other-session"),
		types.EmbedSessionPrincipal(1, "other-channel", sessionID),
	} {
		_, err := f.catalog.CreateAccessGrant(types.WithPrincipal(ctx, principal), f.ref, time.Hour)
		require.ErrorIs(t, err, access.ErrForbidden)
	}
	token := f.issue(ctx, t)
	require.NoError(t, f.db.Exec(`UPDATE resource_access_grants SET issuer_principal_type='embed_visitor'`).Error)
	_, err := f.catalog.ResolveAccessGrant(context.Background(), token)
	require.Error(t, err)
}

func TestMachineGrantCrossTenantRequiresLiveShare(t *testing.T) {
	for _, kind := range []string{types.PrincipalMCPEndpoint, types.PrincipalIMUser, types.PrincipalEmbedSession} {
		t.Run(kind, func(t *testing.T) {
			f := newGrantAuthorityFixture(t)
			ctx := machineFixtureContext(t, f, kind)
			require.NoError(t, f.db.Exec(`UPDATE knowledge_bases SET tenant_id=99 WHERE id=?`, f.kbID).Error)
			require.NoError(t, f.db.Exec(`UPDATE knowledges SET tenant_id=99 WHERE id=?`, f.docID).Error)
			require.NoError(t, f.db.Exec(`UPDATE resources SET tenant_id=99`).Error)
			require.NoError(t, f.db.Exec(`UPDATE resource_bindings SET tenant_id=99`).Error)
			_, err := f.catalog.CreateAccessGrant(ctx, f.ref, time.Hour)
			require.Error(t, err)
			f.shares.shared[f.kbID] = types.OrgRoleViewer
			token := f.issue(ctx, t)
			live, err := f.loader.RevalidateIssuedGrantContext(ctx, storedMachineGrant(t, f))
			require.NoError(t, err)
			require.EqualValues(t, 1, types.CallerFromContext(live).TenantID)
			tenant, ok := types.TenantIDFromContext(live)
			require.True(t, ok)
			require.EqualValues(t, 99, tenant)
			delete(f.shares.shared, f.kbID)
			_, err = f.catalog.ResolveAccessGrant(context.Background(), token)
			require.Error(t, err)
		})
	}
}

func TestMachineGrantMessageAndTemporaryOwnerIsolation(t *testing.T) {
	for _, kind := range []string{types.PrincipalMCPEndpoint, types.PrincipalIMUser, types.PrincipalEmbedSession} {
		for _, temporary := range []bool{false, true} {
			t.Run(kind+map[bool]string{false: "/message", true: "/temporary"}[temporary], func(t *testing.T) {
				f := newGrantAuthorityFixture(t)
				ctx := machineFixtureContext(t, f, kind)
				p, _ := types.PrincipalFromContext(ctx)
				sessionID := ""
				if kind != types.PrincipalEmbedSession {
					session := &types.Session{TenantID: 1, UserID: p.StorageID()}
					require.NoError(t, f.db.Create(session).Error)
					sessionID = session.ID
				} else {
					sessionID = strings.SplitN(p.ID, ":", 3)[2]
				}
				if kind == types.PrincipalIMUser {
					require.NoError(t, f.db.Exec(`INSERT INTO im_channel_sessions
(id,platform,user_id,chat_id,session_id,tenant_id,agent_id,im_channel_id,status)
VALUES('mapping','feishu','external-user','chat',?,1,'agent-1','channel-1','active')`, sessionID).Error)
				}
				ref, err := f.catalog.Register(ctx, 1, "local://1/machine.png", interfaces.ResourceRegistration{
					ContentHash: "machine-content", OriginalName: "machine.png",
				})
				require.NoError(t, err)
				ownerType := types.ResourceOwnerMessage
				var ownerID string
				if temporary {
					ownerType, ownerID = types.ResourceOwnerTemporaryDocument, "machine-temp"
					require.NoError(t, f.db.Create(&types.TemporaryDocument{
						ID: ownerID, TenantID: 1, SessionID: sessionID, ResourceRef: ref,
						Status: types.TemporaryDocumentStatusReady, ExpiresAt: time.Now().Add(time.Hour),
					}).Error)
				} else {
					message := &types.Message{SessionID: sessionID, Content: ref}
					require.NoError(t, f.db.Create(message).Error)
					ownerID = message.ID
				}
				require.NoError(t, f.catalog.Bind(ctx, ref, ownerType, ownerID, types.ResourceRelationExtractedImage))
				token, err := f.catalog.CreateAccessGrant(ctx, ref, time.Hour)
				require.NoError(t, err)
				issued := storedMachineGrant(t, f)
				require.Equal(t, ownerID, issued.OwnerID, "the capability names the row created by the real hook")
				require.Equal(t, string(types.ResourceRead), issued.Operation, "the fixture binds a derived image")
				_, err = f.catalog.ResolveAccessGrant(context.Background(), token)
				require.NoError(t, err)
				switch kind {
				case types.PrincipalIMUser:
					require.NoError(t, f.db.Exec(`UPDATE im_channel_sessions SET user_id='other-user'`).Error)
				case types.PrincipalEmbedSession:
					other := &types.Session{
						TenantID: 1, UserID: p.StorageID(),
						Description: EmbedSessionDescription("embed-1"),
					}
					require.NoError(t, f.db.Create(other).Error)
					ownerTable := "messages"
					if temporary {
						ownerTable = "temporary_documents"
					}
					require.NoError(t, f.db.Table(ownerTable).Where("id=?", ownerID).
						Update("session_id", other.ID).Error)
				default:
					require.NoError(t, f.db.Exec(
						`UPDATE sessions SET user_id='other-owner' WHERE id=?`, sessionID).Error)
				}
				_, err = f.catalog.ResolveAccessGrant(context.Background(), token)
				require.Error(t, err)
				_, err = f.catalog.CreateAccessGrant(ctx, ref, time.Hour)
				require.Error(t, err)
			})
		}
	}
}

func TestMachineGrantCurrentDocumentPolicyAndDownload(t *testing.T) {
	f := newGrantAuthorityFixture(t)
	ctx := machineFixtureContext(t, f, types.PrincipalMCPEndpoint)
	token := f.issue(ctx, t)
	// Enabling a policy without a machine-compatible verifier must fail closed;
	// a previously minted URL cannot retain the old disabled-policy decision.
	f.loader.document = NewDocumentReadPolicy(true, nil)
	_, err := f.catalog.ResolveAccessGrant(context.Background(), token)
	require.Error(t, err)
	_, err = f.catalog.CreateAccessGrant(ctx, f.ref, time.Hour)
	require.ErrorIs(t, err, access.ErrForbidden)
	f.loader.document = NewDocumentReadPolicy(true, access.NewDocumentReader(true,
		repository.NewEnterpriseAccessRepository(f.db), &access.LiveDocumentBaseVerifier{}, nil))
	_, err = f.catalog.CreateAccessGrant(ctx, f.ref, time.Hour)
	require.ErrorIs(t, err, access.ErrUnauthorized, "an incidental human is not stable machine delegation")
	f.loader.document = NewDocumentReadPolicy(false, nil)
	require.NoError(t, f.catalog.Bind(ctx, f.ref, types.ResourceOwnerKnowledge,
		f.docID, types.ResourceRelationSourceFile))
	_, err = f.catalog.ResolveAccessGrant(context.Background(), token)
	require.Error(t, err)
	_, err = f.catalog.CreateAccessGrant(ctx, f.ref, time.Hour)
	require.ErrorIs(t, err, access.ErrForbidden)
}

func bindMachineFixtureOwner(ctx context.Context, t *testing.T, f *grantAuthorityFixture, ownerType string) {
	t.Helper()
	p, _ := types.PrincipalFromContext(ctx)
	sessionID := ""
	if p.Type == types.PrincipalMCPEndpoint {
		session := &types.Session{TenantID: f.tenantID, UserID: p.StorageID()}
		require.NoError(t, f.db.Create(session).Error)
		sessionID = session.ID
	} else {
		sessionID = strings.SplitN(p.ID, ":", 3)[2]
	}
	ownerID := "independent-owner"
	if ownerType == types.ResourceOwnerMessage {
		message := &types.Message{SessionID: sessionID, Role: "assistant", Content: "![](" + f.ref + ")"}
		require.NoError(t, f.db.Create(message).Error)
		ownerID = message.ID
	} else {
		require.NoError(t, f.db.Create(&types.TemporaryDocument{
			ID: ownerID, TenantID: f.tenantID, SessionID: sessionID, ResourceRef: f.ref,
			FileName: "image.png", FileType: "png", Status: types.TemporaryDocumentStatusReady,
			ExpiresAt: time.Now().Add(time.Hour),
		}).Error)
	}
	require.NoError(t, f.catalog.Bind(ctx, f.ref, ownerType, ownerID, types.ResourceRelationExtractedImage))
}

func TestMachineGrantAskEndpointCanUseIndependentOwner(t *testing.T) {
	for _, ownerType := range []string{types.ResourceOwnerMessage, types.ResourceOwnerTemporaryDocument} {
		t.Run(ownerType, func(t *testing.T) {
			f := newGrantAuthorityFixture(t)
			ctx := machineFixtureContext(t, f, types.PrincipalMCPEndpoint)
			// A scoped endpoint can still serve its own independent chat upload;
			// that upload does not claim bytes from an out-of-scope knowledge.
			useIndependentMachineChatResource(ctx, t, f)
			require.NoError(t, f.db.Exec(`UPDATE mcp_endpoints SET tools='["ask"]',
knowledge_base_ids='["other-kb"]'`).Error)
			bindMachineFixtureOwner(ctx, t, f, ownerType)
			token := f.issue(ctx, t)
			require.Equal(t, ownerType, storedMachineGrant(t, f).OwnerType)
			_, err := f.catalog.ResolveAccessGrant(context.Background(), token)
			require.NoError(t, err)
			require.NoError(t, f.db.Exec(`UPDATE mcp_endpoints SET enabled=0`).Error)
			_, err = f.catalog.ResolveAccessGrant(context.Background(), token)
			require.Error(t, err)
			_, err = f.catalog.CreateAccessGrant(ctx, f.ref, time.Hour)
			require.ErrorIs(t, err, access.ErrForbidden)
			require.NoError(t, f.db.Exec(`UPDATE mcp_endpoints SET enabled=1,token_hash=''`).Error)
			_, err = f.catalog.CreateAccessGrant(ctx, f.ref, time.Hour)
			require.ErrorIs(t, err, access.ErrForbidden)
		})
	}
}

func TestMachineGrantIndependentSecondKnowledgeOwner(t *testing.T) {
	f := newGrantAuthorityFixture(t)
	ctx := machineFixtureContext(t, f, types.PrincipalMCPEndpoint)
	require.NoError(t, f.db.Exec(`INSERT INTO knowledge_bases
(id,tenant_id,name,type,embedding_model_id,summary_model_id) VALUES('allowed-kb',1,'Allowed','document','','')`).Error)
	require.NoError(t, f.db.Exec(`INSERT INTO knowledges
(id,tenant_id,knowledge_base_id,type,title,source,file_name,file_hash,parse_status,enable_status,channel)
VALUES('z-allowed-doc',1,'allowed-kb','file','Allowed','synthetic-local','allowed.png','allowed-hash',
'completed','enabled','web')`).Error)
	require.NoError(t, f.catalog.Bind(ctx, f.ref, types.ResourceOwnerKnowledge,
		"z-allowed-doc", types.ResourceRelationExtractedImage))
	require.NoError(t, f.db.Exec(`UPDATE mcp_endpoints SET knowledge_base_ids='["allowed-kb"]'`).Error)
	token := f.issue(ctx, t)
	grant := storedMachineGrant(t, f)
	require.Equal(t, "z-allowed-doc", grant.OwnerID)
	require.Equal(t, "allowed-kb", grant.KnowledgeBaseID)
	_, err := f.catalog.ResolveAccessGrant(context.Background(), token)
	require.NoError(t, err)
	require.NoError(t, f.db.Exec(`UPDATE mcp_endpoints SET knowledge_base_ids='["denied-kb"]'`).Error)
	_, err = f.catalog.ResolveAccessGrant(context.Background(), token)
	require.Error(t, err)
}

func TestMachineGrantOwnerFallbackPropagatesDependencyAndCancellationErrors(t *testing.T) {
	f := newGrantAuthorityFixture(t)
	ctx := machineFixtureContext(t, f, types.PrincipalMCPEndpoint)
	bindMachineFixtureOwner(ctx, t, f, types.ResourceOwnerMessage)
	dependencyErr := errors.New("synthetic machine policy dependency failure")
	require.NoError(t, f.db.Callback().Query().Before("gorm:query").Register("test:machine-dependency",
		func(tx *gorm.DB) {
			if tx.Statement.Table == "knowledges" {
				_ = tx.AddError(dependencyErr)
			}
		}))
	_, err := f.catalog.CreateAccessGrant(ctx, f.ref, time.Hour)
	require.ErrorIs(t, err, dependencyErr, "dependency failure cannot fall through to the message owner")
	require.Zero(t, f.grantCount(t))
	require.NoError(t, f.db.Callback().Query().Remove("test:machine-dependency"))
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = f.catalog.CreateAccessGrant(cancelled, f.ref, time.Hour)
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, f.grantCount(t))
}

func TestMachineGrantCredentialRotationRetractsEveryOwnerClass(t *testing.T) {
	for _, kind := range []string{types.PrincipalMCPEndpoint, types.PrincipalEmbedSession} {
		for _, ownerType := range []string{
			types.ResourceOwnerKnowledge, types.ResourceOwnerMessage, types.ResourceOwnerTemporaryDocument,
		} {
			t.Run(kind+"/"+ownerType, func(t *testing.T) {
				f := newGrantAuthorityFixture(t)
				ctx := machineFixtureContext(t, f, kind)
				if ownerType != types.ResourceOwnerKnowledge {
					ref, err := f.catalog.Register(ctx, f.tenantID, "local://1/credential-image.png",
						interfaces.ResourceRegistration{
							OriginalName: "image.png", ContentHash: "credential-image-content",
						})
					require.NoError(t, err)
					f.ref = ref
					bindMachineFixtureOwner(ctx, t, f, ownerType)
				}
				token := f.issue(ctx, t)
				grant := storedMachineGrant(t, f)
				require.Equal(t, ownerType, grant.OwnerType)
				resource, err := f.catalog.ResolveAccessGrant(context.Background(), token)
				require.NoError(t, err)
				originalHash := resource.ContentHash
				require.NotEqual(t, originalHash, grant.ContentHash, "authority pin does not replace the byte hash")
				if kind == types.PrincipalMCPEndpoint {
					require.NoError(t, f.db.Exec(`UPDATE mcp_endpoints
SET token_hash='rotated-synthetic-credential'`).Error)
				} else {
					require.NoError(t, f.db.Exec(`UPDATE embed_channels
SET publish_token='rotated-synthetic-credential'`).Error)
				}
				_, err = f.catalog.ResolveAccessGrant(context.Background(), token)
				require.Error(t, err, "a different nonempty credential retracts the previous URL")
				_, err = f.loader.RevalidateIssuedGrantContext(ctx, grant)
				require.Error(t, err)
				newToken := f.issue(ctx, t)
				require.NotEqual(t, token, newToken)
				resource, err = f.catalog.ResolveAccessGrant(context.Background(), newToken)
				require.NoError(t, err)
				require.Equal(t, originalHash, resource.ContentHash)
			})
		}
	}
}
