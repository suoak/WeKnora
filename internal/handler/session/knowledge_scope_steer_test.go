package session

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

func TestSteerKnowledgeScopeJSONAndQueueRoundTrip(t *testing.T) {
	var request SteerMessageRequest
	require.NoError(t, json.Unmarshal([]byte(`{"query":"next","knowledge_scope":`+
		`{"mode":"selected","tenant_ids":[2],"knowledge_base_ids":["kb-b1"]}}`), &request))
	event := steerEvent("queued", request.Query, nil, "web")
	event.Data["knowledge_scope"] = request.KnowledgeScope
	encoded, err := json.Marshal(event)
	require.NoError(t, err)
	var restored interfaces.StreamEvent
	require.NoError(t, json.Unmarshal(encoded, &restored))
	scope, err := steerKnowledgeScope(restored.Data)
	require.NoError(t, err)
	require.True(t, knowledgeScopesEquivalent(request.KnowledgeScope, scope))
	require.Contains(t, steerEventToRaw(restored), "knowledge_scope")
	require.Contains(t, pendingSteerQueueItems([]interfaces.StreamEvent{restored}, nil)[0], "knowledge_scope")
	_, err = steerKnowledgeScope(map[string]interface{}{"knowledge_scope": map[string]interface{}{"mode": "selected"}})
	require.Error(t, err)
}

func TestSteerKnowledgeScopeAdmissionAndFrozenInject(t *testing.T) {
	handler, _ := webScopeFixture()
	ctx := webPrincipalContext("user-a", 1, types.TenantRoleOwner)
	current := &types.KnowledgeScope{Mode: types.KnowledgeScopeModeCurrentWorkspace}
	handler.messageService = &steerMessageLookupStub{msg: &types.Message{
		ExecutionContext: types.MessageExecutionContext{KnowledgeScope: current},
	}}
	request := &SteerMessageRequest{KnowledgeScope: &types.KnowledgeScope{
		Mode: types.KnowledgeScopeModeSelected, TenantIDs: []uint64{2},
	}}
	require.Error(t, handler.admitSteerKnowledgeScope(ctx, "session", "answer", request, steerDeliveryInject))
	require.NoError(t, handler.admitSteerKnowledgeScope(ctx, "session", "answer", request, steerDeliveryAfter))
	request.KnowledgeScope.TenantIDs = []uint64{3}
	require.Error(t, handler.admitSteerKnowledgeScope(ctx, "session", "answer", request, steerDeliveryAfter))
	request.KnowledgeScope = nil
	require.NoError(t, handler.admitSteerKnowledgeScope(ctx, "session", "answer", request, steerDeliveryInject))
	require.True(t, knowledgeScopesEquivalent(current, request.KnowledgeScope))
	require.NotSame(t, current, request.KnowledgeScope)
}

func TestSteerKnowledgeScopeFollowUpRefreshesMemberships(t *testing.T) {
	handler, _ := webScopeFixture()
	ctx := webPrincipalContext("user-a", 1, types.TenantRoleOwner)
	previous, _, _, err := handler.admitKnowledgeScope(ctx, &CreateKnowledgeQARequest{
		KnowledgeScope: &types.KnowledgeScope{Mode: types.KnowledgeScopeModeCurrentWorkspace},
	}, nil)
	require.NoError(t, err)
	followUp := &qaRequestContext{ctx: previous, knowledgeScope: &types.KnowledgeScope{
		Mode: types.KnowledgeScopeModeCurrentWorkspace,
	}}
	data := map[string]interface{}{"knowledge_scope": &types.KnowledgeScope{
		Mode: types.KnowledgeScopeModeSelected, TenantIDs: []uint64{2},
	}}
	require.NoError(t, handler.refreshSteerKnowledgeScope(previous, followUp, data))
	grant, err := access.WebWorkspaceAccessFromContext(followUp.ctx)
	require.NoError(t, err)
	require.Equal(t, []uint64{2}, grant.TenantIDs())
	require.Equal(t, types.CallerFromContext(ctx), types.CallerFromContext(followUp.ctx))
	members := handler.webWorkspaceAccess.Members.(*webScopeMembers)
	members.rows = members.rows[:1]
	require.Error(t, handler.refreshSteerKnowledgeScope(previous, followUp, data))
	require.Error(t, handler.refreshSteerKnowledgeScope(context.Background(), followUp, data))
}
