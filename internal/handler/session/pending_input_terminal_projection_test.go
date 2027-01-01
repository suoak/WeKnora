package session

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/application/service"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/stream"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

type pendingTerminalProjectionRead struct {
	row     *types.Message
	receipt *interfaces.PendingInputState
}

// Observe the real service projection and finalizer without changing either.
type pendingTerminalProjectionMessages struct {
	interfaces.MessageService
	interfaces.MessageStreamEvidenceService
	interfaces.MessageFailureTerminalService
	queue         interfaces.PendingInputLifecycle
	reads         []pendingTerminalProjectionRead
	finalizations int
}

func (m *pendingTerminalProjectionMessages) GetMessageStreamAuth(ctx context.Context,
	session, id string,
) (*types.Message, error) {
	row, err := m.MessageStreamEvidenceService.GetMessageStreamAuth(ctx, session, id)
	if err != nil {
		return nil, err
	}
	receipt, err := m.queue.LookupPendingInput(ctx, session)
	if err != nil {
		return nil, err
	}
	m.reads = append(m.reads, pendingTerminalProjectionRead{row: row, receipt: receipt})
	return row, nil
}

func (m *pendingTerminalProjectionMessages) FinalizeMessageFailure(ctx context.Context,
	session, id, request string, payload []byte,
) error {
	m.finalizations++
	return m.MessageFailureTerminalService.FinalizeMessageFailure(ctx, session, id, request, payload)
}

func TestPendingInputStopUsesPersistedTerminalProjection(t *testing.T) {
	for _, outcome := range []string{"failed", "successful"} {
		t.Run(outcome, func(t *testing.T) {
			failed := outcome == "failed"
			root := webPrincipalContext("user-a", 1, types.TenantRoleOwner)
			owned := &types.Session{ID: "s", TenantID: 1, UserID: "user-a"}
			key := interfaces.PendingInputKey{
				TenantID: owned.TenantID, OwnerID: owned.UserID, SessionID: owned.ID,
				SourceMessage: "m", SourceRun: "r",
			}
			db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
			require.NoError(t, err)
			conn, err := db.DB()
			require.NoError(t, err)
			conn.SetMaxOpenConns(1)
			t.Cleanup(func() { require.NoError(t, conn.Close()) })
			require.NoError(t, db.AutoMigrate(&types.Session{}, &types.Message{}, &types.MessageArtifactRecord{}))
			// The real session lookup checks for an IM binding. This Web session has none.
			imSchema := "CREATE TABLE im_channel_sessions (session_id TEXT NOT NULL, platform TEXT)"
			require.NoError(t, db.Exec(imSchema).Error)
			seed := db.Session(&gorm.Session{SkipHooks: true}) // Preserve the bound fixture IDs.
			require.NoError(t, seed.Create(owned).Error)
			row := &types.Message{
				ID: key.SourceMessage, RequestID: key.SourceRun, SessionID: owned.ID, Role: "assistant",
			}
			if !failed {
				row.IsCompleted, row.Content = true, "persisted successful answer"
			}
			require.NoError(t, seed.Create(row).Error)
			repo := repository.NewMessageRepository(db)
			sessions := repository.NewSessionRepository(db)
			messages := service.NewMessageService(repo, sessions, nil, nil, nil, nil, nil, nil)
			evidence := messages.(interfaces.MessageStreamEvidenceService)
			finalizer := messages.(interfaces.MessageFailureTerminalService)
			frame := interfaces.StreamEvent{ID: "original-terminal", Type: types.ResponseTypeComplete, Done: true}
			if failed {
				payload, err := json.Marshal(&types.MessageExecutionTerminal{
					State: types.MessageExecutionTerminalStateFailed, Code: "execution_error", Stage: "agent_execution",
				})
				require.NoError(t, err)
				require.NoError(t, finalizer.FinalizeMessageFailure(root, owned.ID, row.ID, row.RequestID, payload))
				frame.Type = types.ResponseTypeError
			}
			before, err := repo.GetMessage(root, owned.ID, row.ID)
			require.NoError(t, err)
			require.True(t, before.IsCompleted)
			require.Nil(t, before.ExecutionContext.KnowledgeScope)
			if failed {
				require.NotNil(t, before.ExecutionContext.ExecutionTerminal)
				require.Equal(t, "execution_error", before.ExecutionContext.ExecutionTerminal.Code)
			} else {
				require.Nil(t, before.ExecutionContext.ExecutionTerminal)
			}

			queue := stream.NewMemoryStreamManager()
			require.NoError(t, queue.SetLiveRun(root, owned.ID, row.ID, row.RequestID))
			require.NoError(t, queue.AppendEvent(root, owned.ID, row.ID, frame))
			require.NoError(t, queue.AppendSteerEvents(root, owned.ID, row.ID, []interfaces.StreamEvent{
				steerEventWithDelivery("next", "retained input", steerDeliveryAfter),
			}))
			require.NoError(t, queue.RetainPendingInputSourceExit(root, key))
			known, err := queue.PendingInputSourceCompleted(root, key, "")
			require.NoError(t, err)
			require.False(t, known, "the exit receipt starts without a success fact")
			framesBefore, _, err := queue.GetEvents(root, owned.ID, row.ID, 0)
			require.NoError(t, err)
			observed := &pendingTerminalProjectionMessages{
				MessageService: messages, MessageStreamEvidenceService: evidence,
				MessageFailureTerminalService: finalizer, queue: queue,
			}
			session := &pendingLifecycleSession{
				row: owned, entered: make(chan context.Context, 1), finished: make(chan struct{}),
			}
			h := &Handler{messageService: observed, sessionService: session, streamManager: queue}
			response := pendingLifecycleHTTP(root, t, h, http.MethodPost, "/sessions/s/stop", `{"message_id":"m"}`)
			require.Equal(t, http.StatusOK, response.Code)
			require.NotEmpty(t, observed.reads)
			first := observed.reads[0]
			require.NotNil(t, first.receipt)
			require.Equal(t, "failed", first.receipt.Phase, "the bound result was re-read before the Stop fence")
			require.Equal(t, key, first.receipt.Key)
			require.NotNil(t, first.row)
			require.Equal(t, key.SourceMessage, first.row.ID)
			require.Equal(t, key.SourceRun, first.row.RequestID)
			require.Equal(t, key.SessionID, first.row.SessionID)
			require.Equal(t, before.ExecutionContext.ExecutionTerminal, first.row.ExecutionContext.ExecutionTerminal)
			if failed {
				require.NotSame(t, first.row.ExecutionTerminal, first.row.ExecutionContext.ExecutionTerminal)
			}
			require.Equal(t, before.ExecutionContext.ExecutionTerminal, first.row.ExecutionTerminal)

			known, err = queue.PendingInputSourceCompleted(root, key, "")
			require.NoError(t, err)
			framesAfter, _, err := queue.GetEvents(root, owned.ID, row.ID, 0)
			require.NoError(t, err)
			assert.Equal(t, !failed, known, "only a persisted success may set SourceCompleted")
			if failed {
				assert.Equal(t, 1, observed.finalizations, "a failed source still takes the bound Stop finalizer")
				if assert.Len(t, framesAfter, len(framesBefore)+1) {
					assert.Equal(t, framesBefore, framesAfter[:len(framesBefore)])
					assert.Equal(t, types.ResponseType(event.EventStop), framesAfter[len(framesBefore)].Type)
				}
			} else {
				assert.Zero(t, observed.finalizations)
				assert.Equal(t, framesBefore, framesAfter)
			}
			after, err := repo.GetMessage(root, owned.ID, row.ID)
			require.NoError(t, err)
			assert.Equal(t, before, after, "Stop must preserve the original stored result")
			ready, err := queue.PendingInputStopReady(root, key, "")
			require.NoError(t, err)
			require.True(t, ready)
			require.NoError(t, h.rejectIfOtherAgentRunLive(root, &qaRequestContext{sessionID: owned.ID}))
			var count int64
			require.NoError(t, db.Model(&types.Message{}).Count(&count).Error)
			require.EqualValues(t, 1, count, "Stop did not replay the source or create a child pair")
			require.Zero(t, session.calls.Load())
		})
	}
}
