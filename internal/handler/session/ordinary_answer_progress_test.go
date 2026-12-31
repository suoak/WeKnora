package session

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Tencent/WeKnora/internal/answerwindow"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/stream"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

// Preserve the real completion handler's reference payload in the test store,
// in addition to the evidence/content fields supported by the shared fixture.
type ordinaryProgressMessages struct{ *streamProofMessages }

func (m ordinaryProgressMessages) UpdateMessage(ctx context.Context, row *types.Message) error {
	if err := m.streamProofMessages.UpdateMessage(ctx, row); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.row.KnowledgeReferences = cloneEvidenceReferences(row.KnowledgeReferences)
	return nil
}

func TestOrdinaryAnswerProgressRealPublicationAndPersistence(t *testing.T) {
	for _, mode := range []string{"saved", "revoked", "parent_cancel"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h, root, s, messages, _, user, refs := scopedStreamFixture(t)
				h.messageService = ordinaryProgressMessages{messages}
				parent, cancel := context.WithCancel(root)
				defer cancel()
				s.asyncCtx = parent
				s.setKnowledgeEvidenceProvider(func(context.Context) (types.References, error) { return refs, nil })
				store := stream.NewMemoryStreamManager()
				manager := &scopedProofStreamManager{StreamManager: store, handler: h, stream: s, tenant: 1}
				bus := event.NewEventBus()
				handler := NewAgentStreamHandler(parent, "s", "m", "r", 1, time.Time{},
					s.assistantMessage, manager, bus, nil, nil, nil)
				handler.streamContext, s.streamHandler = s, handler
				handler.Subscribe()
				start := time.Now()
				phase, window := answerwindow.New(parent, parent, start.Add(180*time.Second),
					start.Add(240*time.Second), 60*time.Second, true,
					func(context.Context) (bool, error) { return false, nil })
				defer window.Close()
				phase = event.CapturePublications(phase)
				var full strings.Builder
				for i, at := range []time.Duration{134 * time.Second, 170 * time.Second, 200 * time.Second} {
					time.Sleep(time.Until(start.Add(at)))
					if i == 2 {
						switch mode {
						case "revoked":
							user.IsActive = false
						case "parent_cancel":
							cancel()
						}
					}
					text := "Verified continued body. "
					candidate := time.Now()
					err := bus.Emit(phase, event.Event{
						ID: "same-answer", Type: event.EventAgentFinalAnswer, SessionID: "s",
						Data: event.AgentFinalAnswerData{Content: text},
					})
					if i == 2 && mode != "saved" {
						require.Error(t, err)
						frames, _, readErr := store.GetEvents(root, "s", "m", 0)
						require.NoError(t, readErr)
						bodies := 0
						for _, frame := range frames {
							require.NotEqual(t, types.ResponseTypeReferences, frame.Type)
							if frame.Type == types.ResponseTypeAnswer {
								bodies++
								require.False(t, frame.Done)
							}
						}
						require.Equal(t, 2, bodies)
						return
					}
					require.NoError(t, err)
					require.NoError(t, window.AuthorizedBody(candidate))
					full.WriteString(text)
				}
				time.Sleep(time.Until(start.Add(230 * time.Second)))
				require.NoError(t, window.Check())
				require.NoError(t, bus.Emit(phase, event.Event{
					Type: event.EventAgentReferences, SessionID: "s",
					Data: event.AgentReferencesData{References: []*types.SearchResult(refs)},
				}))
				require.NoError(t, bus.Emit(event.AnswerCommitted(phase), event.Event{
					ID: "same-answer", Type: event.EventAgentFinalAnswer, SessionID: "s",
					Data: event.AgentFinalAnswerData{Done: true},
				}))
				require.NoError(t, bus.Emit(root, event.Event{
					Type: event.EventAgentComplete, SessionID: "s",
					Data: event.AgentCompleteData{MessageID: "m", FinalAnswer: full.String()},
				}))
				h.completeStreamAssistantMessage(root, s, "", "")
				stored, err := h.streamAuthMessage(root, "s", "m")
				require.NoError(t, err)
				require.NotNil(t, stored)
				require.True(t, stored.IsCompleted)
				require.Equal(t, full.String(), stored.Content)
				require.Equal(t, refs, stored.KnowledgeReferences)
				require.True(t, stored.ExecutionContext.KnowledgeEvidenceVerified)
				require.NoError(t, h.authorizeStreamMessage(root, stored), "reload uses the full stored closure")
				require.Zero(t, messages.clears)
				require.Equal(t, 1, messages.messageUpdates)
				frames, _, err := store.GetEvents(root, "s", "m", 0)
				require.NoError(t, err)
				done, cited := 0, 0
				for _, frame := range frames {
					if frame.Type == types.ResponseTypeAnswer {
						require.Equal(t, "same-answer", frame.ID)
						if frame.Done {
							done++
						}
					}
					if frame.Type == types.ResponseTypeReferences {
						cited++
					}
				}
				require.Equal(t, 1, done)
				require.Equal(t, 1, cited)
			})
		})
	}
}
