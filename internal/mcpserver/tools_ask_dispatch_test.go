package mcpserver

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

// askDispatchSessionService records which QA path was called and the deadline
// the QA path received. Only one of KnowledgeQA / AgentQA is expected per run.
type askDispatchSessionService struct {
	imageAskSessionService
	knowledgeCalls int
	agentCalls     int
	deadline       time.Time
	hasDeadline    bool
}

func (s *askDispatchSessionService) record(ctx context.Context) {
	s.hasDeadline = false
	if deadline, ok := ctx.Deadline(); ok {
		s.hasDeadline = true
		s.deadline = deadline
	}
}

func (s *askDispatchSessionService) KnowledgeQA(ctx context.Context, _ *types.QARequest, bus *event.EventBus) error {
	s.knowledgeCalls++
	s.record(ctx)
	return s.answering(ctx, bus, "quick-answer reply")
}

func (s *askDispatchSessionService) AgentQA(ctx context.Context, _ *types.QARequest, bus *event.EventBus) error {
	s.agentCalls++
	s.record(ctx)
	if err := s.answering(ctx, bus, "agent reply"); err != nil {
		return err
	}
	return bus.EmitAndWait(ctx, event.Event{
		Type: event.EventAgentComplete, Data: event.AgentCompleteData{},
	})
}

func (s *askDispatchSessionService) answering(ctx context.Context, bus *event.EventBus, text string) error {
	if err := bus.EmitAndWait(ctx, event.Event{
		Type: event.EventAgentReferences, Data: event.AgentReferencesData{References: []*types.SearchResult{{
			ID: "chunk-1", KnowledgeID: "doc-1", Content: "Source passage",
		}}},
	}); err != nil {
		return err
	}
	return bus.EmitAndWait(ctx, event.Event{
		Type: event.EventAgentFinalAnswer,
		Data: event.AgentFinalAnswerData{Content: text, Done: true},
	})
}

func newAskDispatchServer(t *testing.T, mode string) (*Server, *askDispatchSessionService) {
	t.Helper()
	sessions := &askDispatchSessionService{}
	messages := &recordingAskMessageService{}
	agent := &types.CustomAgent{
		ID: "agent-1", TenantID: 1,
		Config: types.CustomAgentConfig{AgentMode: mode, KBSelectionMode: "selected", KnowledgeBases: []string{"kb-1"}},
	}
	srv := &Server{
		kbService: &stubKBService{kbs: map[string]*types.KnowledgeBase{
			"kb-1": {ID: "kb-1", TenantID: 1},
		}},
		sessionService: sessions,
		messageService: messages,
		agentService:   &stubAgentService{agents: map[string]*types.CustomAgent{agent.ID: agent}},
	}
	return srv, sessions
}

func askEndpoint(agentID string) *types.MCPEndpoint {
	return &types.MCPEndpoint{
		ID: "ep-1", TenantID: 1, Enabled: true, Name: "endpoint",
		DefaultAgentID: agentID,
		Tools:          types.StringArray{types.MCPEndpointToolAsk},
	}
}

func TestAskRoutesAgentModeToAgentQAAndQuickAnswerToKnowledgeQA(t *testing.T) {
	for _, tc := range []struct {
		name          string
		mode          string
		wantAgent     int
		wantKnowledge int
		wantText      string
	}{
		{
			name:          "agent mode runs AgentQA only",
			mode:          types.AgentModeSmartReasoning,
			wantAgent:     1,
			wantKnowledge: 0,
			wantText:      "agent reply",
		},

		{
			name:          "quick-answer runs KnowledgeQA only",
			mode:          types.AgentModeQuickAnswer,
			wantAgent:     0,
			wantKnowledge: 1,
			wantText:      "quick-answer reply",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, sessions := newAskDispatchServer(t, tc.mode)
			result, err := srv.handleAsk(mcpCallContext(1, askEndpoint("agent-1")), mcp.CallToolRequest{
				Params: mcp.CallToolParams{Arguments: map[string]any{"question": "Explain the procedure"}},
			})
			require.NoError(t, err)
			require.False(t, result.IsError, "%#v", result.Content)
			require.Equal(t, tc.wantAgent, sessions.agentCalls)
			require.Equal(t, tc.wantKnowledge, sessions.knowledgeCalls)
			structured := result.StructuredContent.(map[string]any)
			require.Equal(t, tc.wantText, structured["answer"])
			require.True(t, sessions.hasDeadline, "runQA still attaches its bounded ask deadline")
			// askTimeout stays the original four-minute cap and is not
			// replaced by the retrieval engine's 180/240s limits.
			after := time.Now()
			require.False(t, sessions.deadline.After(after.Add(askTimeout)),
				"the ask deadline is bounded by the original four-minute cap")
			require.True(t, sessions.deadline.After(after.Add(askTimeout-time.Minute)),
				"the ask deadline is not shortened to the retrieval budgets")
		})
	}
}

func TestAskInheritsShorterParentDeadline(t *testing.T) {
	srv, sessions := newAskDispatchServer(t, types.AgentModeSmartReasoning)
	ep := askEndpoint("agent-1")
	parent, cancel := context.WithTimeout(mcpCallContext(1, ep), 2*time.Second)
	defer cancel()
	result, err := srv.handleAsk(parent, mcp.CallToolRequest{
		Params: mcp.CallToolParams{Arguments: map[string]any{"question": "Explain the procedure"}},
	})
	require.NoError(t, err)
	require.False(t, result.IsError)
	require.Equal(t, 1, sessions.agentCalls)
	require.True(t, sessions.hasDeadline)
	parentDeadline, _ := parent.Deadline()
	require.False(t, sessions.deadline.After(parentDeadline),
		"ask must not outlive a shorter caller parent deadline")
}

// The Personal server keeps its curated read-only surface: no ask tool, so
// its search/read paths never enter the AgentEngine retrieval detector.
func TestPersonalServerSurfaceHasNoAskAndGuardRejectsIt(t *testing.T) {
	tools := NewPersonalServer(false, nil).readTools()
	require.NotEmpty(t, tools)
	for _, tool := range tools {
		require.NotEqual(t, types.MCPEndpointToolAsk, tool.Name, "personal MCP must not expose workspace ask")
		require.False(t, strings.HasPrefix(tool.Name, "ask"), "personal tool %q must not be ask", tool.Name)
	}
}
