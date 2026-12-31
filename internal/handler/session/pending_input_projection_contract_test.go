package session

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

type pendingProjectionContractCase struct {
	name        string
	top, nested *types.MessageExecutionTerminal
	wantSuccess bool
}

func pendingProjectionContractCases() []pendingProjectionContractCase {
	failure := &types.MessageExecutionTerminal{
		State: types.MessageExecutionTerminalStateFailed, Code: "execution_error",
	}
	denial := &types.MessageExecutionTerminal{State: types.MessageExecutionTerminalStateFailed, Code: "access_denied"}
	return []pendingProjectionContractCase{
		{name: "success", wantSuccess: true},
		{name: "top_level_failure", top: failure},
		{name: "nested_failure", nested: failure},
		{name: "matching_failure", top: failure, nested: failure},
		{name: "conflicting_failures", top: failure, nested: denial},
		{name: "unknown_top_level_terminal", top: &types.MessageExecutionTerminal{}},
	}
}

func TestPendingInputStoredSuccessRejectsEitherTerminalProjection(t *testing.T) {
	for _, tc := range pendingProjectionContractCases() {
		t.Run(tc.name, func(t *testing.T) {
			row := &types.Message{ID: "m", SessionID: "s", RequestID: "r", Role: "assistant", IsCompleted: true}
			row.ExecutionTerminal, row.ExecutionContext.ExecutionTerminal = tc.top, tc.nested
			require.Equal(t, tc.wantSuccess, pendingStoredSourceSuccess(row, "s", "m", "r"))
			row.ExecutionContext.KnowledgeScope = &types.KnowledgeScope{Mode: types.KnowledgeScopeModeSelected}
			require.False(t, pendingStoredSourceSuccess(row, "s", "m", "r"), "unverified scope is never success")
			row.ExecutionContext.KnowledgeEvidenceVerified = true
			require.Equal(t, tc.wantSuccess, pendingStoredSourceSuccess(row, "s", "m", "r"))
			require.False(t, pendingStoredSourceSuccess(row, "s", "m", "other-request"))
		})
	}
}

type pendingProjectionContractMessages struct {
	*pendingLifecycleMessages
	target string
	view   pendingProjectionContractCase
}

func (m *pendingProjectionContractMessages) GetMessageStreamAuth(ctx context.Context,
	session, id string,
) (*types.Message, error) {
	row, err := m.pendingLifecycleMessages.GetMessageStreamAuth(ctx, session, id)
	if err == nil && row != nil && id == m.target {
		row.IsCompleted, row.ExecutionContext.KnowledgeEvidenceVerified = true, true
		row.ExecutionTerminal, row.ExecutionContext.ExecutionTerminal = m.view.top, m.view.nested
	}
	return row, err
}

func TestPendingInputExitSuccessChecksFreshTerminalProjection(t *testing.T) {
	for _, phase := range []string{"issued", "complete"} {
		for _, tc := range pendingProjectionContractCases() {
			t.Run(phase+"/"+tc.name, func(t *testing.T) {
				h, root, previous, source, store, queue, _ := pendingLifecycleFixture(t, "projection_contract")
				follow := h.finishAgentQATurn(root, previous, source)
				require.NotNil(t, follow)
				defer follow.pendingHandoffCancel()
				require.NoError(t, h.issuePendingStartup(follow.ctx, follow, follow.buildQARequest()))
				if phase == "complete" {
					require.NoError(t, queue.FinishPendingInput(root,
						*follow.pendingLifecycleKey, follow.pendingLifecycleToken, true))
				}
				h.messageService = &pendingProjectionContractMessages{
					pendingLifecycleMessages: store, target: follow.assistantMessage.ID, view: tc,
				}
				before := store.finalizeCalls
				require.Equal(t, tc.wantSuccess, h.finishPendingExit(root, follow))
				if !tc.wantSuccess {
					h.finishPendingSource(root, follow, &sseStreamContext{
						assistantMessage: follow.assistantMessage, asyncCtx: follow.ctx,
					})
					state, err := queue.LookupPendingInput(root, "s")
					require.NoError(t, err)
					require.NotNil(t, state)
					require.Equal(t, *follow.pendingLifecycleKey, state.Key,
						"failure cannot create a successful source")
					completed, err := queue.PendingInputSourceCompleted(root, state.Key, state.Token)
					require.NoError(t, err)
					require.False(t, completed)
				}
				require.Equal(t, before, store.finalizeCalls, "an already persisted failure is never replaced")
			})
		}
	}
}
