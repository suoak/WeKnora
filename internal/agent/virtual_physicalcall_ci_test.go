package agent

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/models/api"
	"github.com/Tencent/WeKnora/internal/models/api/openaicompletions"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/models/physicalcall"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/utils"
	"github.com/stretchr/testify/require"
)

// CI-only recorder: retains content-free physical attempts independently of
// Agent's logical usage/settlement. Never installed in the product branch.
type virtualPhysicalRecorder struct {
	mu       sync.Mutex
	started  []physicalcall.Started
	finished []physicalcall.Finished
}

func (r *virtualPhysicalRecorder) Start(_ context.Context, s physicalcall.Started) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.started = append(r.started, s)
	return nil
}
func (*virtualPhysicalRecorder) RequestWritten(context.Context, string, time.Time, string) error {
	return nil
}
func (*virtualPhysicalRecorder) ResponseHeaders(context.Context, physicalcall.Headers) error {
	return nil
}
func (r *virtualPhysicalRecorder) Finish(_ context.Context, f physicalcall.Finished) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.finished = append(r.finished, f)
	return nil
}

func TestVirtualPhysicalcallForcedSynthesis(t *testing.T) {
	utils.SetSSRFWhitelistFromRaw("127.0.0.1")
	t.Cleanup(utils.ResetSSRFWhitelistForTest)
	// A new request following a blocked request must not inherit recovery state.
	for _, mode := range []string{"ordinary", "recovery", "cancel_before_commit", "unresolved_blocked", "fresh_after_block"} {
		t.Run(mode, func(t *testing.T) {
			var httpCalls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				httpCalls.Add(1)
				if r.Header.Get("Authorization") != "" {
					t.Error("unexpected credentials")
				}
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"verified joint answer\"},\"finish_reason\":null}]}\n\n")
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":9,\"total_tokens\":12}}\n\ndata: [DONE]\n\n")
			}))
			defer server.Close()
			recorder := &virtualPhysicalRecorder{}
			parent, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			metadata := physicalcall.Metadata{TenantID: 7, LogicalOperationID: "joint", ModelID: "loopback", PromptHash: "fixed-prompt"}
			if mode != "ordinary" {
				parent = physicalcall.WithSourceRecovery(parent, "synthetic-plan", "synthetic-source", "v1")
				physicalcall.ApplySourceRecovery(parent, &metadata)
			}
			parent = physicalcall.WithScope(parent, recorder, metadata)
			if mode == "unresolved_blocked" {
				physicalcall.NoteSourceRecoveryUnresolved(parent)
			}
			client := server.Client()
			client.Transport = physicalcall.Transport{Base: client.Transport}
			settings := api.DefaultOpenAICompletions()
			model := openaicompletions.New(openaicompletions.Config{
				Endpoint: api.Endpoint{BaseURL: server.URL + "/v1", Model: "loopback", Auth: api.NoAuth(), Client: client}, Settings: settings,
			})
			observer := &synthesisWireObserver{synthesisWireChat: model, options: make(chan chat.ChatOptions, 2)}
			if mode == "cancel_before_commit" {
				observer.afterStream = cancel
			}
			e := newTestEngine(t, observer)
			e.config.MaxIterations = 0
			done, settlements, settledUsage := 0, 0, 0
			e.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
				if evt.Data.(event.AgentFinalAnswerData).Done {
					done++
				}
				return nil
			})
			e.eventBus.On(event.EventAgentComplete, func(_ context.Context, evt event.Event) error {
				settlements++
				settledUsage = evt.Data.(event.AgentCompleteData).Usage.(*types.TokenUsage).TotalTokens
				return nil
			})
			s, err := e.executeLoop(parent, &types.AgentState{TurnUsage: types.TokenUsage{TotalTokens: 5}}, "q", emptyMessages(), nil, "s", "m")
			require.Equal(t, 1, settlements)
			require.EqualValues(t, 1, observer.calls.Load(), "one forced attempt, including rejected physical admission")
			require.Equal(t, "none", (<-observer.options).ToolChoice)
			recorder.mu.Lock()
			defer recorder.mu.Unlock()
			if mode == "unresolved_blocked" {
				require.ErrorIs(t, err, physicalcall.ErrOutcomeUnknown)
				require.Zero(t, httpCalls.Load())
				require.Empty(t, recorder.started)
				require.Empty(t, recorder.finished)
				require.False(t, s.IsComplete)
				require.Empty(t, s.FinalAnswer)
				require.Zero(t, done)
				require.Equal(t, 5, s.TurnUsage.TotalTokens)
				require.Equal(t, 5, settledUsage)
				return
			}
			require.EqualValues(t, 1, httpCalls.Load())
			require.Len(t, recorder.started, 1)
			require.Len(t, recorder.finished, 1)
			require.Equal(t, recorder.started[0].PhysicalCallID, recorder.finished[0].PhysicalCallID)
			require.Equal(t, 17, s.TurnUsage.TotalTokens)
			require.Equal(t, 17, settledUsage)
			if mode == "cancel_before_commit" {
				require.ErrorIs(t, err, context.Canceled)
				require.False(t, s.IsComplete)
				require.Empty(t, s.FinalAnswer)
				require.Zero(t, done)
			} else {
				require.NoError(t, err)
				require.True(t, s.IsComplete)
				require.Equal(t, "verified joint answer", s.FinalAnswer)
				require.Equal(t, 1, done)
			}
		})
	}
}
