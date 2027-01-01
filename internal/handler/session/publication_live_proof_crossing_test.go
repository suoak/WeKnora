package session

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Tencent/WeKnora/internal/agent"
	agenttools "github.com/Tencent/WeKnora/internal/agent/tools"
	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

type crossingProofDocuments struct {
	synthesisRevocationDocuments
	reads map[string]int
}

func (d *crossingProofDocuments) GetKnowledgeByIDOnly(
	ctx context.Context, id string,
) (*types.Knowledge, error) {
	d.reads[id]++
	return d.synthesisRevocationDocuments.GetKnowledgeByIDOnly(ctx, id)
}

func TestScopedStreamLiveProofSuccessfulQueryCrossesPhaseDeadline(t *testing.T) {
	for _, mode := range []string{"authorized", "membership_suspended", "uncited_document_changed"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				runLiveProofSuccessfulQueryCrossing(t, mode)
			})
		})
	}
}

func runLiveProofSuccessfulQueryCrossing(t *testing.T, mode string) {
	t.Helper()
	h, root, stream, messages, base, user, _ := scopedStreamFixture(t)
	documents := synthesisRevocationDocuments{streamProofDocuments: h.knowledgeService.(streamProofDocuments)}
	uncited := *documents.row
	uncited.ID = "crossing-uncited"
	documents.uncited = &uncited
	docs := &crossingProofDocuments{synthesisRevocationDocuments: documents, reads: make(map[string]int)}
	h.knowledgeService = docs
	members := h.webWorkspaceAccess.Members.(*webScopeMembers)
	member, err := members.GetMembership(root, user.ID, documents.row.TenantID)
	require.NoError(t, err)
	require.NotNil(t, member)
	require.Equal(t, types.TenantMemberStatusActive, member.Status)
	ws, err := access.WebWorkspaceAccessFromContext(root)
	require.NoError(t, err)
	kbs := h.knowledgebaseService.(streamProofKBs)
	scope, err := access.NewWebKnowledgeReadScope(root, ws,
		[]*types.KnowledgeBase{kbs.byID[documents.row.KnowledgeBaseID]}, kbs, nil, docs)
	require.NoError(t, err)
	root, err = scope.Context(root)
	require.NoError(t, err)
	root = context.WithValue(root, types.SessionTenantIDContextKey, uint64(1))
	root = context.WithValue(root, types.RequestIDContextKey, stream.assistantMessage.RequestID)
	parent, cancel := context.WithTimeout(root, 5*time.Minute)
	defer cancel()
	stream.asyncCtx, stream.cancel = parent, cancel

	// The third metadata read belongs to live_proof, after the new checkpoint.
	// Block the first real user query in that gate on the actual child timer.
	// A successful lookup may return its valid row after that timer expires.
	liveProofEntered := false
	queryReturned := false
	queryStarted := make(chan struct{})
	queryFinished := make(chan struct{})
	h.messageService = &checkpointProofMessages{streamProofMessages: messages, afterRead: func(
		ctx context.Context, reads int,
	) error {
		if reads == 3 {
			require.NoError(t, ctx.Err())
			liveProofEntered = true
		}
		return nil
	}}
	users := &checkpointProofUsers{
		webScopeUsers: h.webWorkspaceAccess.Users.(*webScopeUsers),
		beforeRead: func(ctx context.Context) error {
			if liveProofEntered && !queryReturned {
				require.NoError(t, ctx.Err())
				require.NoError(t, parent.Err())
				close(queryStarted)
				<-ctx.Done()
				require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
				require.NoError(t, parent.Err())
				queryReturned = true
				close(queryFinished)
			}
			// Do not replace the result with ctx.Err(): the underlying real
			// resolver must consume the successful synthetic repository row.
			return nil
		},
	}
	h.webWorkspaceAccess.Users = users
	snapshots := 0
	var snapshotErr error
	stream.setKnowledgeEvidenceProvider(func(ctx context.Context) (types.References, error) {
		snapshots++
		refs, err := scope.EvidenceSnapshot(ctx)
		snapshotErr = err
		return refs, err
	})
	manager := &scopedProofStreamManager{StreamManager: base, handler: h, stream: stream, tenant: 1}
	h.streamManager = manager
	bus := event.NewEventBus()
	handler := NewAgentStreamHandler(parent, "s", "m", "r", 1, time.Time{}, stream.assistantMessage,
		manager, bus, nil, nil, nil)
	handler.streamContext, stream.streamHandler = stream, handler
	drafts, recoveryReads, recoveryUncitedReads := 0, 0, 0
	bus.On(event.EventAgentFinalAnswer, func(ctx context.Context, evt event.Event) error {
		err := handler.handleFinalAnswer(ctx, evt)
		if evt.Data.(event.AgentFinalAnswerData).Content != checkpointDraft {
			return err
		}
		drafts++
		require.True(t, liveProofEntered)
		require.True(t, queryReturned)
		select {
		case <-queryStarted:
		default:
			t.Fatal("live proof query was not entered")
		}
		select {
		case <-queryFinished:
		default:
			t.Fatal("live proof query did not return after expiry")
		}
		// This marker now comes from CommitPublication after live proof
		// succeeded, not from the checkpoint before the live query.
		require.True(t, event.IsUncommittedPhaseDeadline(err))
		require.NoError(t, parent.Err())
		require.Empty(t, base.events, "the expired source frame never reaches the stream")
		require.Empty(t, handler.finalAnswer)
		require.Zero(t, messages.clears)
		require.False(t, stream.proofSealed)
		require.Nil(t, stream.getFailureTerminal())
		// Pending evidence may already have been persisted. This is a
		// source-frame no-append contract, not a zero-storage-write claim.
		require.Positive(t, messages.updates)
		require.True(t, messages.row.ExecutionContext.KnowledgeEvidenceVerified)
		require.Len(t, messages.row.ExecutionContext.KnowledgeEvidence, 2)
		recoveryReads, recoveryUncitedReads = users.reads, docs.reads[uncited.ID]
		switch mode {
		case "membership_suspended":
			member.Status = types.TenantMemberStatusSuspended
		case "uncited_document_changed":
			uncited.UpdatedAt = uncited.UpdatedAt.Add(time.Second)
		}
		return err
	})
	bus.On(event.EventError, handler.handleError)
	references := 0
	bus.On(event.EventAgentReferences, func(ctx context.Context, evt event.Event) error {
		references++
		return handler.handleReferences(ctx, evt)
	})
	var completions []event.AgentCompleteData
	bus.On(event.EventAgentComplete, func(ctx context.Context, evt event.Event) error {
		completions = append(completions, evt.Data.(event.AgentCompleteData))
		return handler.handleComplete(ctx, evt)
	})
	registry := agenttools.NewToolRegistry()
	search := &synthesisRevocationSearch{
		BaseTool: agenttools.NewBaseTool(agenttools.ToolSearchKnowledge, "synthetic search",
			json.RawMessage(`{"type":"object"}`)),
		scope: scope, docs: documents,
	}
	registry.RegisterTool(search)
	model := &checkpointRecoveryChat{synthesisRevocationChat: &synthesisRevocationChat{}}
	engine := agent.NewAgentEngine(&types.AgentConfig{MaxIterations: 2}, model, registry, bus,
		nil, nil, "s", "")
	require.NotNil(t, engine)
	state, executeErr := engine.Execute(parent, "s", "m", "synthetic crossing question", nil)
	h.completeStreamAssistantMessage(parent, stream, "", "")
	require.Equal(t, 1, search.calls)
	require.Equal(t, 1, drafts)
	require.Len(t, model.opts, 3, "one search, one expired round and one bounded synthesis")
	require.NotEmpty(t, model.opts[1].Tools)
	require.Empty(t, model.opts[2].Tools)
	require.Equal(t, "none", model.opts[2].ToolChoice)
	require.False(t, model.deadlines[1].IsZero())
	require.Equal(t, 60*time.Second, model.deadlines[2].Sub(model.deadlines[1]))
	parentDeadline, ok := parent.Deadline()
	require.True(t, ok)
	require.False(t, model.deadlines[2].After(parentDeadline))
	require.Greater(t, users.reads, recoveryReads, "recovery must read live identity again")
	require.Greater(t, snapshots, 1, "recovery must revalidate the full observed closure")
	require.Len(t, completions, 1)
	for _, frame := range base.events {
		require.NotContains(t, frame.Content, checkpointDraft)
	}
	if mode != "authorized" {
		require.Error(t, executeErr)
		require.Nil(t, state)
		require.ErrorIs(t, snapshotErr, access.ErrForbidden)
		require.Zero(t, references)
		require.NotNil(t, completions[0].Failure)
		require.Empty(t, completions[0].FinalAnswer)
		require.Empty(t, completions[0].KnowledgeRefs)
		require.Empty(t, handler.finalAnswer)
		require.Empty(t, messages.row.Content)
		require.Empty(t, messages.row.KnowledgeReferences)
		require.Empty(t, messages.row.ExecutionContext.KnowledgeEvidence)
		require.False(t, messages.row.ExecutionContext.KnowledgeEvidenceVerified)
		require.True(t, stream.proofSealed)
		require.False(t, stream.proofFinished)
		require.Zero(t, messages.messageUpdates, "no successful answer persistence")
		require.Equal(t, 1, messages.finalizeCalls)
		failure := messages.row.ExecutionContext.ExecutionTerminal
		require.NotNil(t, failure)
		require.Equal(t, "access_denied", failure.Code)
		for _, frame := range base.events {
			require.Equal(t, types.ResponseTypeError, frame.Type)
		}
		if mode == "uncited_document_changed" {
			require.Greater(t, docs.reads[uncited.ID], recoveryUncitedReads)
		}
		return
	}
	require.NoError(t, executeErr)
	require.NotNil(t, state)
	require.True(t, state.IsComplete)
	require.Equal(t, checkpointFinal, state.FinalAnswer)
	require.Equal(t, state.FinalAnswer, messages.row.Content)
	require.Nil(t, completions[0].Failure)
	require.NoError(t, snapshotErr)
	require.Greater(t, docs.reads[uncited.ID], recoveryUncitedReads)
	require.Zero(t, messages.clears)
	require.Zero(t, messages.finalizeCalls)
	require.Equal(t, 1, messages.messageUpdates)
	require.True(t, stream.proofFinished)
	var body strings.Builder
	done := 0
	for _, frame := range base.events {
		if frame.Type == types.ResponseTypeAnswer {
			body.WriteString(frame.Content)
			if frame.Done {
				done++
			}
		}
	}
	require.Equal(t, checkpointFinal, body.String())
	require.Equal(t, 1, done)
}
