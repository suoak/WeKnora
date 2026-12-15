package session

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/models/vlm"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

func TestMessageExecutionContextEvidenceRoundTripAndLegacyOmission(t *testing.T) {
	updated := time.Date(2026, 12, 15, 8, 0, 0, 0, time.UTC)
	execution := types.MessageExecutionContext{
		KnowledgeScope: &types.KnowledgeScope{
			Mode: types.KnowledgeScopeModeSelected, TenantIDs: []uint64{2}, KnowledgeBaseIDs: []string{"kb-b"},
		},
		KnowledgeEvidence: types.References{{
			KnowledgeID: "doc-b", KnowledgeBaseID: "kb-b",
			Metadata: map[string]string{
				"tenant_id":             "2",
				"web_source_updated_at": updated.Format(time.RFC3339Nano),
			},
		}},
		KnowledgeEvidenceVerified: true,
	}
	encoded, err := execution.Value()
	require.NoError(t, err)
	var raw map[string]interface{}
	require.NoError(t, json.Unmarshal(encoded.([]byte), &raw))
	require.Contains(t, raw, "knowledge_evidence")
	require.NotContains(t, raw, "knowledge_evidence_provider")
	require.NotContains(t, raw, "knowledge_scope_admitted")
	var decoded types.MessageExecutionContext
	require.NoError(t, decoded.Scan(encoded))
	require.True(t, decoded.KnowledgeEvidenceVerified)
	require.Len(t, decoded.KnowledgeEvidence, 1)
	require.Equal(t, "doc-b", decoded.KnowledgeEvidence[0].KnowledgeID)
	require.Equal(t, "kb-b", decoded.KnowledgeEvidence[0].KnowledgeBaseID)
	require.Equal(t, "2", decoded.KnowledgeEvidence[0].Metadata["tenant_id"])
	require.Equal(t, updated.Format(time.RFC3339Nano), decoded.KnowledgeEvidence[0].Metadata["web_source_updated_at"])

	// A proven empty closure must survive persistence distinctly from missing proof.
	empty := types.MessageExecutionContext{
		KnowledgeScope:            &types.KnowledgeScope{Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces},
		KnowledgeEvidence:         types.References{},
		KnowledgeEvidenceVerified: true,
	}
	emptyEncoded, err := empty.Value()
	require.NoError(t, err)
	var emptyDecoded types.MessageExecutionContext
	require.NoError(t, emptyDecoded.Scan(emptyEncoded))
	require.Empty(t, emptyDecoded.KnowledgeEvidence,
		"empty closure may serialize omitted but stays distinct via the verified flag")
	require.True(t, emptyDecoded.KnowledgeEvidenceVerified)

	// Legacy turns omit evidence fields and remain unverified when deserialized.
	var legacy types.MessageExecutionContext
	legacyEncoded, err := legacy.Value()
	require.NoError(t, err)
	require.NotContains(t, string(legacyEncoded.([]byte)), "knowledge_evidence")
	var legacyDecoded types.MessageExecutionContext
	require.NoError(t, legacyDecoded.Scan(legacyEncoded))
	require.Nil(t, legacyDecoded.KnowledgeEvidence)
	require.False(t, legacyDecoded.KnowledgeEvidenceVerified)

	// A legacy message's serialized JSON must not carry knowledge scope or
	// server evidence proof fields, and proof is never accepted from clients.
	messageJSON, err := json.Marshal(&types.Message{ID: "m", ExecutionContext: execution})
	require.NoError(t, err)
	require.NotContains(t, string(messageJSON), "knowledge_evidence")
	require.NotContains(t, string(messageJSON), "knowledge_scope")
}

func TestBuildQARequestBindsServerEvidenceProvider(t *testing.T) {
	rc := &qaRequestContext{
		session:          &types.Session{ID: "s"},
		assistantMessage: &types.Message{ID: "m"},
		knowledgeScope:   &types.KnowledgeScope{Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces},
	}
	require.Nil(t, rc.buildQARequest().BindKnowledgeEvidence,
		"legacy requests without a stream context have no provider binding")

	streamCtx := &sseStreamContext{}
	rc.streamCtx = streamCtx
	req := rc.buildQARequest()
	require.NotNil(t, req.BindKnowledgeEvidence)
	refs := types.References{{KnowledgeID: "doc-b", KnowledgeBaseID: "kb-b"}}
	req.BindKnowledgeEvidence(func(context.Context) (types.References, error) { return refs, nil })
	got, proven := streamCtx.resolveKnowledgeEvidence(context.Background())
	require.True(t, proven)
	require.Equal(t, refs, got)
}

func TestCompleteAssistantMessagePersistsServerEvidence(t *testing.T) {
	ctx := context.WithValue(context.Background(), types.TenantIDContextKey, uint64(42))
	scopedMessage := func() *types.Message {
		return &types.Message{
			ID: "assistant-1", SessionID: "session-1", Role: "assistant", Content: "answer",
			ExecutionContext: types.MessageExecutionContext{
				KnowledgeScope: &types.KnowledgeScope{Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces},
				KnowledgeEvidence: types.References{{
					KnowledgeID: "doc-forged", KnowledgeBaseID: "kb-forged",
				}},
				KnowledgeEvidenceVerified: true,
			},
		}
	}
	updated := time.Date(2026, 12, 15, 8, 0, 0, 0, time.UTC)
	providerRefs := func() types.References {
		return types.References{{
			KnowledgeID: "doc-b", KnowledgeBaseID: "kb-b",
			Content: "server content",
			Metadata: map[string]string{
				"tenant_id":             "2",
				"web_source_updated_at": updated.Format(time.RFC3339Nano),
			},
			SubChunkID:      []string{"sub-1"},
			EvidenceHandles: []string{"resource://handle"},
			ChunkMetadata:   types.JSON(`{"q":"x"}`),
			SourceLocators:  types.SourceLocators{{BBox: []float64{1, 2}}},
			CitationSources: []*types.SearchResult{{
				KnowledgeID: "doc-child", KnowledgeBaseID: "kb-b",
				Metadata: map[string]string{"tenant_id": "2"},
			}},
		}}
	}

	t.Run("verified provider is resolved before persistence and deep-copied", func(t *testing.T) {
		messages := &usageMessageServiceStub{}
		h := &Handler{messageService: messages}
		refs := providerRefs()
		streamCtx := &sseStreamContext{}
		streamCtx.setKnowledgeEvidenceProvider(func(context.Context) (types.References, error) { return refs, nil })
		message := scopedMessage()
		require.NoError(t, h.completeAssistantMessageWithEvidence(ctx, streamCtx, message, "", ""))
		require.True(t, messages.updated)
		require.True(t, message.IsCompleted)
		require.True(t, message.ExecutionContext.KnowledgeEvidenceVerified)
		require.Len(t, message.ExecutionContext.KnowledgeEvidence, 1)
		require.Equal(t, "doc-b", message.ExecutionContext.KnowledgeEvidence[0].KnowledgeID)
		// Later mutation of provider-owned data must not alter persisted evidence.
		refs[0].KnowledgeID = "mutated"
		refs[0].Metadata["tenant_id"] = "999"
		refs[0].SubChunkID[0] = "mutated"
		refs[0].EvidenceHandles[0] = "mutated"
		refs[0].SourceLocators[0].BBox[0] = 99
		refs[0].CitationSources[0].KnowledgeID = "mutated"
		got := message.ExecutionContext.KnowledgeEvidence[0]
		require.Equal(t, "doc-b", got.KnowledgeID)
		require.Equal(t, "2", got.Metadata["tenant_id"])
		require.Equal(t, []string{"sub-1"}, got.SubChunkID)
		require.Equal(t, []string{"resource://handle"}, got.EvidenceHandles)
		require.Equal(t, float64(1), got.SourceLocators[0].BBox[0])
		require.Equal(t, "doc-child", got.CitationSources[0].KnowledgeID)
	})

	t.Run("proven empty closure persists non-nil evidence and verified flag", func(t *testing.T) {
		messages := &usageMessageServiceStub{}
		h := &Handler{messageService: messages}
		streamCtx := &sseStreamContext{}
		streamCtx.setKnowledgeEvidenceProvider(func(context.Context) (types.References, error) {
			return types.References{}, nil
		})
		message := scopedMessage()
		require.NoError(t, h.completeAssistantMessageWithEvidence(ctx, streamCtx, message, "", ""))
		require.True(t, message.ExecutionContext.KnowledgeEvidenceVerified)
		require.NotNil(t, message.ExecutionContext.KnowledgeEvidence)
		require.Empty(t, message.ExecutionContext.KnowledgeEvidence)
	})

	for name, provider := range map[string]types.KnowledgeEvidenceProvider{
		"nil provider": nil,
		"nil evidence": func(context.Context) (types.References, error) { return nil, nil },
		"provider error": func(context.Context) (types.References, error) {
			return types.References{{KnowledgeID: "doc-b", KnowledgeBaseID: "kb-b"}}, errors.New("revoked")
		},
	} {
		t.Run(name+" clears preexisting proof", func(t *testing.T) {
			messages := &usageMessageServiceStub{}
			h := &Handler{messageService: messages}
			streamCtx := &sseStreamContext{}
			if provider != nil {
				streamCtx.setKnowledgeEvidenceProvider(provider)
			}
			message := scopedMessage()
			require.True(t, message.ExecutionContext.KnowledgeEvidenceVerified)
			require.NoError(t, h.completeAssistantMessageWithEvidence(ctx, streamCtx, message, "", ""))
			require.True(t, message.IsCompleted)
			require.False(t, message.ExecutionContext.KnowledgeEvidenceVerified)
			require.Nil(t, message.ExecutionContext.KnowledgeEvidence)
		})
	}

	t.Run("cancelled context provider cannot prove evidence", func(t *testing.T) {
		messages := &usageMessageServiceStub{}
		h := &Handler{messageService: messages}
		streamCtx := &sseStreamContext{}
		streamCtx.setKnowledgeEvidenceProvider(func(providerCtx context.Context) (types.References, error) {
			if err := providerCtx.Err(); err != nil {
				return nil, err
			}
			return types.References{}, nil
		})
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		message := scopedMessage()
		require.NoError(t, h.completeAssistantMessageWithEvidence(cancelled, streamCtx, message, "", ""))
		require.False(t, message.ExecutionContext.KnowledgeEvidenceVerified)
		require.Nil(t, message.ExecutionContext.KnowledgeEvidence)
	})

	t.Run("stop path without stream context leaves scoped proof unverified", func(t *testing.T) {
		messages := &usageMessageServiceStub{}
		h := &Handler{messageService: messages}
		message := scopedMessage()
		require.NoError(t, h.completeAssistantMessage(ctx, message, "", ""))
		require.True(t, message.IsCompleted)
		require.False(t, message.ExecutionContext.KnowledgeEvidenceVerified)
		require.Nil(t, message.ExecutionContext.KnowledgeEvidence)
	})

	t.Run("legacy message keeps legacy fields untouched", func(t *testing.T) {
		messages := &usageMessageServiceStub{}
		h := &Handler{messageService: messages}
		streamCtx := &sseStreamContext{}
		streamCtx.setKnowledgeEvidenceProvider(func(context.Context) (types.References, error) {
			return types.References{{KnowledgeID: "doc-b", KnowledgeBaseID: "kb-b"}}, nil
		})
		message := &types.Message{ID: "legacy", SessionID: "s", Role: "assistant", Content: "answer"}
		require.NoError(t, h.completeAssistantMessageWithEvidence(ctx, streamCtx, message, "", ""))
		require.Nil(t, message.ExecutionContext.KnowledgeScope)
		require.Nil(t, message.ExecutionContext.KnowledgeEvidence)
		require.False(t, message.ExecutionContext.KnowledgeEvidenceVerified)
	})
}

type legacySideEffectMessageService struct {
	interfaces.MessageService
	mu        sync.Mutex
	indexed   int
	updatedAt time.Time
}

func (s *legacySideEffectMessageService) UpdateMessage(_ context.Context, message *types.Message) error {
	s.mu.Lock()
	s.updatedAt = message.UpdatedAt
	s.mu.Unlock()
	return nil
}

func (s *legacySideEffectMessageService) IndexMessageToKB(context.Context, string, string, string, string) {
	s.mu.Lock()
	s.indexed++
	s.mu.Unlock()
}

type legacySideEffectSuggestions struct {
	interfaces.MessageSuggestionService
	called chan struct{}
}

func (s *legacySideEffectSuggestions) EnsureFollowUps(
	context.Context, string, string, bool,
) (*types.MessageSuggestionSet, error) {
	select {
	case s.called <- struct{}{}:
	default:
	}
	return nil, nil
}

func (s *legacySideEffectSuggestions) GetFollowUps(
	context.Context, string, string,
) (*types.MessageSuggestionSet, error) {
	return nil, nil
}

func (s *legacySideEffectSuggestions) RecordEvent(context.Context, string, string, string, string) error {
	return nil
}

func (s *legacySideEffectSuggestions) ValidateAttribution(
	context.Context, string, string, *types.SuggestionAttribution,
) error {
	return nil
}

func TestScopedCompletionSkipsLegacyDerivedWrites(t *testing.T) {
	ctx := context.WithValue(context.Background(), types.TenantIDContextKey, uint64(1))
	ctx = context.WithValue(ctx, types.TenantInfoContextKey, &types.Tenant{ID: 1, Status: "active"})
	for _, scoped := range []bool{true, false} {
		name := "legacy indexes and generates suggestions"
		if scoped {
			name = "scoped skips legacy transcript index and derived writes"
		}
		t.Run(name, func(t *testing.T) {
			messages := &legacySideEffectMessageService{}
			suggestions := &legacySideEffectSuggestions{called: make(chan struct{}, 1)}
			h := &Handler{messageService: messages, suggestionService: suggestions}
			message := &types.Message{ID: "m", SessionID: "s", Role: "assistant", Content: "answer"}
			if scoped {
				message.ExecutionContext.KnowledgeScope = &types.KnowledgeScope{
					Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces,
				}
			}
			require.NoError(t, h.completeAssistantMessage(ctx, message, "what is this?", "user-1"))
			require.True(t, message.IsCompleted)
			if scoped {
				require.Never(t, func() bool {
					messages.mu.Lock()
					defer messages.mu.Unlock()
					return messages.indexed > 0
				}, 100*time.Millisecond, 10*time.Millisecond)
				select {
				case <-suggestions.called:
					t.Fatal("scoped completion must not generate follow-up suggestions")
				case <-time.After(50 * time.Millisecond):
				}
				return
			}
			require.Eventually(t, func() bool {
				messages.mu.Lock()
				defer messages.mu.Unlock()
				return messages.indexed > 0
			}, time.Second, 5*time.Millisecond)
			select {
			case <-suggestions.called:
			case <-time.After(time.Second):
				t.Fatal("legacy completion must keep generating follow-up suggestions")
			}
		})
	}
}

func TestValidateScopedAgentOwner(t *testing.T) {
	require.NoError(t, types.LoadBuiltinAgentsConfig(filepath.Join("..", "..", "..", "config")))
	h, _ := webScopeFixture()
	ctx := webPrincipalContext("user-a", 1, types.TenantRoleOwner)
	allScope := &types.KnowledgeScope{Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces}
	wsAccess, err := h.webWorkspaceAccess.Resolve(ctx, allScope)
	require.NoError(t, err)
	selectedB := &types.KnowledgeScope{
		Mode: types.KnowledgeScopeModeSelected, TenantIDs: []uint64{2},
	}
	wsSelectedB, err := h.webWorkspaceAccess.Resolve(ctx, selectedB)
	require.NoError(t, err)
	require.True(t, wsAccess.AllowsTenant(1))
	require.True(t, wsAccess.AllowsTenant(2))
	require.False(t, wsAccess.AllowsTenant(3))

	cases := []struct {
		name    string
		ws      *access.WebWorkspaceAccess
		agent   *types.CustomAgent
		allowed bool
	}{
		{name: "nil agent legacy", ws: wsAccess, agent: nil, allowed: true},
		{
			name: "builtin flag", ws: wsAccess, allowed: true,
			agent: &types.CustomAgent{ID: "custom-but-builtin", IsBuiltin: true, TenantID: 3},
		},
		{
			name: "builtin id", ws: wsAccess, allowed: true,
			agent: &types.CustomAgent{ID: types.BuiltinQuickAnswerID, TenantID: 3},
		},
		{
			name: "current space custom agent A with all scope", ws: wsAccess, allowed: true,
			agent: &types.CustomAgent{ID: "agent-a", TenantID: 1},
		},
		{
			name: "authorized B custom agent allowed", ws: wsAccess, allowed: true,
			agent: &types.CustomAgent{ID: "agent-b", TenantID: 2},
		},
		{name: "foreign D custom agent rejected", ws: wsAccess, agent: &types.CustomAgent{ID: "agent-d", TenantID: 3}},
		{
			name: "current space agent A with selected B only", ws: wsSelectedB, allowed: true,
			agent: &types.CustomAgent{ID: "agent-a", TenantID: 1},
		},
		{
			name: "authorized B agent with selected B allowed", ws: wsSelectedB, allowed: true,
			agent: &types.CustomAgent{ID: "agent-b", TenantID: 2},
		},
		{
			name: "foreign D agent with selected B rejected", ws: wsSelectedB,
			agent: &types.CustomAgent{ID: "agent-d", TenantID: 3},
		},
		{
			name: "nil workspace preserves legacy pass-through", ws: nil, allowed: true,
			agent: &types.CustomAgent{ID: "agent-a", TenantID: 1},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateScopedAgentOwner(tc.ws, tc.agent)
			if tc.allowed {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
		})
	}
}

type webScopeKBsLookup struct{ webScopeKBs }

func (s *webScopeKBsLookup) GetKnowledgeBaseByIDOnly(_ context.Context, id string) (*types.KnowledgeBase, error) {
	return s.byID[id], nil
}

type vlmSessionStub struct {
	interfaces.SessionService
	owned *types.Session
	err   error
	calls int
}

func (s *vlmSessionStub) GetOwnedSession(context.Context, string) (*types.Session, error) {
	s.calls++
	if s.err != nil {
		return nil, s.err
	}
	return s.owned, nil
}

type vlmModelStub struct {
	mu       sync.Mutex
	calls    int
	captured []context.Context
	err      error
}

func (m *vlmModelStub) Predict(ctx context.Context, _ [][]byte, _ string) (string, error) {
	m.mu.Lock()
	m.calls++
	m.captured = append(m.captured, ctx)
	m.mu.Unlock()
	if m.err != nil {
		return "", m.err
	}
	return "caption", nil
}
func (m *vlmModelStub) GetModelName() string { return "test-vlm" }
func (m *vlmModelStub) GetModelID() string   { return "vlm-1" }
func (m *vlmModelStub) callCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls
}

type vlmModelServiceStub struct {
	interfaces.ModelService
	model vlm.VLM
	err   error
}

func (s *vlmModelServiceStub) GetVLMModel(context.Context, string) (vlm.VLM, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.model, nil
}

func vlmScopedHandler(t *testing.T, scope *types.KnowledgeScope) (
	*Handler, *vlmModelStub, *vlmSessionStub, context.Context, *access.WebWorkspaceAccessResolver,
) {
	t.Helper()
	h, _ := webScopeFixture()
	users := &webScopeUsers{users: map[string]*types.User{
		"user-a": {ID: "user-a", IsActive: true},
	}}
	members := &webScopeMembers{rows: []*types.TenantMember{
		{UserID: "user-a", TenantID: 1, Role: types.TenantRoleOwner, Status: types.TenantMemberStatusActive},
		{UserID: "user-a", TenantID: 2, Role: types.TenantRoleViewer, Status: types.TenantMemberStatusActive},
	}}
	tenants := &webScopeTenants{tenants: map[uint64]*types.Tenant{
		1: {ID: 1, Name: "Alpha", Status: "active"},
		2: {ID: 2, Name: "Beta", Status: "active"},
	}}
	// Exercise the real resolver on a fresh fixture so the test can revalidate
	// membership and disable the user.
	h.webWorkspaceAccess = access.NewWebWorkspaceAccessResolver(users, members, tenants)
	model := &vlmModelStub{}
	h.modelService = &vlmModelServiceStub{model: model}
	session := &types.Session{ID: "session-1", TenantID: 2, UserID: "user-a"}
	sessions := &vlmSessionStub{owned: session}
	h.sessionService = sessions
	base := webUserContextWithTenantInfo("user-a", 1, types.TenantRoleOwner)
	ws, err := h.webWorkspaceAccess.Resolve(base, scope)
	require.NoError(t, err)
	ctx, err := ws.Context(base)
	require.NoError(t, err)
	return h, model, sessions, ctx, h.webWorkspaceAccess
}

func webUserContextWithTenantInfo(userID string, tenantID uint64, role types.TenantRole) context.Context {
	ctx := webPrincipalContext(userID, tenantID, role)
	return context.WithValue(ctx, types.TenantInfoContextKey, &types.Tenant{ID: tenantID, Status: "active"})
}

func newVLMAnalysisStreamCtx(ctx context.Context, message *types.Message) *sseStreamContext {
	bus := event.NewEventBus()
	return &sseStreamContext{
		eventBus:         bus,
		asyncCtx:         ctx,
		assistantMessage: message,
	}
}

func vlmReqCtx(session *types.Session, agent *types.CustomAgent) *qaRequestContext {
	return &qaRequestContext{
		sessionID:   session.ID,
		session:     session,
		customAgent: agent,
		knowledgeScope: &types.KnowledgeScope{
			Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces,
		},
		images: []ImageAttachment{{
			Data: "data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte("png-bytes")),
		}},
		query: "describe the image",
	}
}

func TestScopedVLMAnalysisUsesLocalEmptyKBChildScope(t *testing.T) {
	agent := &types.CustomAgent{
		ID: types.BuiltinQuickAnswerID, IsBuiltin: true, TenantID: 1,
		Config: types.CustomAgentConfig{VLMModelID: "vlm-1", AgentMode: "quick-answer"},
	}
	for _, tc := range []struct {
		name  string
		scope *types.KnowledgeScope
	}{
		{
			name:  "all accessible workspaces",
			scope: &types.KnowledgeScope{Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces},
		},
		{
			name:  "selected workspaces",
			scope: &types.KnowledgeScope{Mode: types.KnowledgeScopeModeSelected, TenantIDs: []uint64{2}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, model, sessions, ctx, _ := vlmScopedHandler(t, tc.scope)
			session := &types.Session{ID: "session-1", TenantID: 2, UserID: "user-a"}
			reqCtx := vlmReqCtx(session, agent)
			streamCtx := newVLMAnalysisStreamCtx(ctx, &types.Message{ID: "assistant-1", SessionID: session.ID})
			h.runVLMAnalysisIfNeeded(streamCtx, reqCtx, qaModeAgent)
			require.Equal(t, 1, model.callCount(), "ordinary uploaded-image VLM analysis must run under a scoped turn")
			require.Equal(t, 1, sessions.calls)
			require.Equal(t, agent.Config.VLMModelID, "vlm-1")

			// The child scope is local to the VLM call only; asyncCtx never gains
			// a strict knowledge scope or admits knowledge evidence.
			_, strict, err := access.WebKnowledgeReadScopeFromContext(streamCtx.asyncCtx)
			require.True(t, strict)
			require.Error(t, err, "workspace-only async context stays denied by the strict model guard")
			require.Nil(t, streamCtx.asyncCtx.Value(types.WebKnowledgeAccessContextKey))
			captured := model.captured[0]
			childScope, strict, err := access.WebKnowledgeReadScopeFromContext(captured)
			require.True(t, strict)
			require.NoError(t, err)
			require.NotNil(t, childScope)
			require.Empty(t, childScope.KnowledgeBaseIDs())
			ws, err := access.WebWorkspaceAccessFromContext(captured)
			require.NoError(t, err)
			require.NoError(t, ws.Revalidate(captured))
		})
	}
}

func TestScopedVLMAnalysisDeniesWithoutOwnedSessionAndKeepsGuardStrict(t *testing.T) {
	agent := &types.CustomAgent{
		ID: types.BuiltinQuickAnswerID, IsBuiltin: true, TenantID: 1,
		Config: types.CustomAgentConfig{VLMModelID: "vlm-1", AgentMode: "quick-answer"},
	}
	t.Run("workspace-only context fails the model guard", func(t *testing.T) {
		h, model, _, ctx, _ := vlmScopedHandler(t, &types.KnowledgeScope{
			Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces,
		})
		child, err := h.emptyKnowledgeScopeForVLM(ctx,
			vlmReqCtx(&types.Session{ID: "session-1", TenantID: 2, UserID: "user-a"}, agent))
		require.NoError(t, err)
		// A workspace-only context is strict-but-invalid for the general guard.
		_, strict, guardErr := access.WebKnowledgeReadScopeFromContext(ctx)
		require.True(t, strict)
		require.Error(t, guardErr)
		require.NotNil(t, child)
		require.Equal(t, 0, model.callCount())
	})
	t.Run("session service reports revoked or foreign session", func(t *testing.T) {
		h, model, sessions, ctx, _ := vlmScopedHandler(t, &types.KnowledgeScope{
			Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces,
		})
		sessions.owned = &types.Session{ID: "session-1", TenantID: 2, UserID: "someone-else"}
		reqCtx := vlmReqCtx(&types.Session{ID: "session-1", TenantID: 2, UserID: "user-a"}, agent)
		streamCtx := newVLMAnalysisStreamCtx(ctx, &types.Message{ID: "assistant-1", SessionID: "session-1"})
		h.runVLMAnalysisIfNeeded(streamCtx, reqCtx, qaModeAgent)
		require.Equal(t, 1, sessions.calls)
		require.Equal(t, 0, model.callCount())
	})
	t.Run("session lookup error fails closed", func(t *testing.T) {
		h, model, sessions, ctx, _ := vlmScopedHandler(t, &types.KnowledgeScope{
			Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces,
		})
		sessions.err = errors.New("database down")
		reqCtx := vlmReqCtx(&types.Session{ID: "session-1", TenantID: 2, UserID: "user-a"}, agent)
		streamCtx := newVLMAnalysisStreamCtx(ctx, &types.Message{ID: "assistant-1", SessionID: "session-1"})
		h.runVLMAnalysisIfNeeded(streamCtx, reqCtx, qaModeAgent)
		require.Equal(t, 0, model.callCount())
	})
	t.Run("mismatched session tenant fails closed", func(t *testing.T) {
		h, model, _, ctx, _ := vlmScopedHandler(t, &types.KnowledgeScope{
			Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces,
		})
		reqCtx := vlmReqCtx(&types.Session{ID: "session-1", TenantID: 1, UserID: "user-a"}, agent)
		streamCtx := newVLMAnalysisStreamCtx(ctx, &types.Message{ID: "assistant-1", SessionID: "session-1"})
		h.runVLMAnalysisIfNeeded(streamCtx, reqCtx, qaModeAgent)
		require.Equal(t, 0, model.callCount())
	})
	t.Run("missing session id context fails closed", func(t *testing.T) {
		h, model, _, ctx, _ := vlmScopedHandler(t, &types.KnowledgeScope{
			Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces,
		})
		reqCtx := vlmReqCtx(&types.Session{ID: "session-1", TenantID: 2, UserID: "user-a"}, agent)
		reqCtx.sessionID = "other-session"
		streamCtx := newVLMAnalysisStreamCtx(ctx, &types.Message{ID: "assistant-1", SessionID: "session-1"})
		h.runVLMAnalysisIfNeeded(streamCtx, reqCtx, qaModeAgent)
		require.Equal(t, 0, model.callCount())
	})
	t.Run("disabled user fails closed", func(t *testing.T) {
		h, model, _, ctx, resolver := vlmScopedHandler(t, &types.KnowledgeScope{
			Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces,
		})
		ws, err := access.WebWorkspaceAccessFromContext(ctx)
		require.NoError(t, err)
		// Revoke the live membership after the grant was issued.
		resolver.Members.(*webScopeMembers).rows[0].Status = types.TenantMemberStatusSuspended
		require.Error(t, ws.Revalidate(ctx))
		reqCtx := vlmReqCtx(&types.Session{ID: "session-1", TenantID: 2, UserID: "user-a"}, agent)
		streamCtx := newVLMAnalysisStreamCtx(ctx, &types.Message{ID: "assistant-1", SessionID: "session-1"})
		h.runVLMAnalysisIfNeeded(streamCtx, reqCtx, qaModeAgent)
		require.Equal(t, 0, model.callCount())
	})
	t.Run("existing strict scope context is reused without widening", func(t *testing.T) {
		h, model, sessions, ctx, _ := vlmScopedHandler(t, &types.KnowledgeScope{
			Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces,
		})
		ws, err := access.WebWorkspaceAccessFromContext(ctx)
		require.NoError(t, err)
		kbs := &webScopeKBsLookup{webScopeKBs{
			byID: map[string]*types.KnowledgeBase{"kb-b1": {ID: "kb-b1", TenantID: 2}},
		}}
		scope, err := access.NewWebKnowledgeReadScope(ctx, ws, []*types.KnowledgeBase{kbs.byID["kb-b1"]}, kbs, nil)
		require.NoError(t, err)
		strictCtx, err := scope.Context(ctx)
		require.NoError(t, err)
		streamCtx := newVLMAnalysisStreamCtx(strictCtx, &types.Message{ID: "assistant-1", SessionID: "session-1"})
		reqCtx := vlmReqCtx(&types.Session{ID: "session-1", TenantID: 2, UserID: "user-a"}, agent)
		h.runVLMAnalysisIfNeeded(streamCtx, reqCtx, qaModeAgent)
		require.Equal(t, 1, model.callCount())
		require.Zero(t, sessions.calls, "existing strict scope is validated, not replaced")
		gotScope, strict, err := access.WebKnowledgeReadScopeFromContext(model.captured[0])
		require.True(t, strict)
		require.NoError(t, err)
		require.Equal(t, []string{"kb-b1"}, gotScope.KnowledgeBaseIDs())
	})
	t.Run("analysis failure does not synthesize scope", func(t *testing.T) {
		h, model, _, ctx, _ := vlmScopedHandler(t, &types.KnowledgeScope{
			Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces,
		})
		model.err = errors.New("provider unavailable")
		reqCtx := vlmReqCtx(&types.Session{ID: "session-1", TenantID: 2, UserID: "user-a"}, agent)
		streamCtx := newVLMAnalysisStreamCtx(ctx, &types.Message{ID: "assistant-1", SessionID: "session-1"})
		h.runVLMAnalysisIfNeeded(streamCtx, reqCtx, qaModeAgent)
		require.Equal(t, 1, model.callCount())
		_, strict, err := access.WebKnowledgeReadScopeFromContext(streamCtx.asyncCtx)
		require.True(t, strict)
		require.Error(t, err)
		require.Nil(t, streamCtx.asyncCtx.Value(types.WebKnowledgeAccessContextKey))
	})
}

func TestAgentGateRejectsForeignAgentWhenScopeIncludesOtherWorkspace(t *testing.T) {
	h, _ := webScopeFixture()
	ctx := webPrincipalContext("user-a", 1, types.TenantRoleOwner)
	for _, scope := range []*types.KnowledgeScope{
		{Mode: types.KnowledgeScopeModeSelected, TenantIDs: []uint64{2}},
		{Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces},
	} {
		_, requestScope, wsAccess, err := h.admitKnowledgeScope(ctx, &CreateKnowledgeQARequest{
			KnowledgeScope: scope,
		}, nil)
		require.NoError(t, err)
		require.NotNil(t, requestScope)
		require.NotNil(t, wsAccess)
		require.NoError(t, validateScopedAgentOwner(wsAccess, &types.CustomAgent{ID: "agent-a", TenantID: 1}))
		require.Error(t, validateScopedAgentOwner(wsAccess, &types.CustomAgent{ID: "agent-d", TenantID: 3}))
	}
}
