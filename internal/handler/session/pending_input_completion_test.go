package session

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

type pendingCompletionMessages struct {
	*pendingLifecycleMessages
	beforeSave func()
	fail       bool
}

func (m *pendingCompletionMessages) UpdateMessage(ctx context.Context, row *types.Message) error {
	if row.ID == m.row.ID {
		return m.streamProofMessages.UpdateMessage(ctx, row)
	}
	if m.beforeSave != nil {
		m.beforeSave()
	}
	if m.fail {
		return errors.New("fixture completion write failed")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	stored := m.created.byID[row.ID]
	if stored == nil || stored.SessionID != row.SessionID || stored.RequestID != row.RequestID || stored.IsCompleted {
		return access.ErrForbidden
	}
	detached := *row
	m.created.byID[row.ID] = &detached
	return nil
}

func TestPendingInputHealthySuccessorAdvancesOnlyAfterPersistedCompletion(t *testing.T) {
	for _, failed := range []bool{false, true} {
		t.Run(map[bool]string{false: "success", true: "write_failure"}[failed], func(t *testing.T) {
			h, root, previous, source, store, queue, _ := pendingLifecycleFixture(t, "completion")
			first := h.finishAgentQATurn(root, previous, source)
			require.NotNil(t, first)
			defer first.pendingHandoffCancel()
			require.NoError(t, h.issuePendingStartup(first.ctx, first, first.buildQARequest()))
			savedBeforeMove := false
			wrapper := &pendingCompletionMessages{pendingLifecycleMessages: store, fail: failed}
			wrapper.beforeSave = func() {
				rows, err := queue.ReadSteerEventsStrict(root, "s", first.assistantMessage.ID)
				require.NoError(t, err)
				require.Len(t, rows, 1)
				require.Equal(t, "second", rows[0].ID)
				require.False(t, steerEventConsumed(rows[0]), "completion must precede next-task consumption")
				savedBeforeMove = true
			}
			h.messageService = wrapper
			nextStream := &sseStreamContext{asyncCtx: first.ctx, assistantMessage: first.assistantMessage}
			doc := h.knowledgeService.(streamProofDocuments).row
			nextStream.setKnowledgeEvidenceProvider(func(context.Context) (types.References, error) {
				return types.References{{
					KnowledgeID: doc.ID, KnowledgeBaseID: doc.KnowledgeBaseID,
					Metadata: map[string]string{
						"tenant_id": "2", "web_source_updated_at": doc.UpdatedAt.Format(time.RFC3339Nano),
					},
				}}, nil
			})
			next := h.finishAgentQATurn(root, first, nextStream)
			require.True(t, savedBeforeMove)
			if failed {
				require.Nil(t, next)
				require.Equal(t, 2, store.created.n, "a failed completion cannot prepare another task")
				state, err := queue.LookupPendingInput(root, "s")
				require.NoError(t, err)
				require.Equal(t, "failed", state.Phase)
				rows, err := queue.ReadSteerEventsStrict(root, "s", first.assistantMessage.ID)
				require.NoError(t, err)
				require.Len(t, rows, 1)
				require.False(t, steerEventConsumed(rows[0]))
				return
			}
			require.NotNil(t, next)
			defer next.pendingHandoffCancel()
			require.Equal(t, "second explicit task", next.query)
			require.Equal(t, 4, store.created.n)
			require.NotNil(t, next.pendingLifecycleKey, "healthy continuation uses the same atomic startup gate")
			rows, err := queue.ReadSteerEventsStrict(root, "s", "m")
			require.NoError(t, err)
			require.True(t, steerEventConsumed(rows[0]),
				"only verified persisted completion acknowledges the first task")
		})
	}
}
