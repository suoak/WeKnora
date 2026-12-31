package agent

import (
	"context"

	"github.com/Tencent/WeKnora/internal/models/api"
	"github.com/Tencent/WeKnora/internal/types"
)

func (t *turnExecution) refreshUsage() {
	if t == nil || t.usage == nil || t.state == nil {
		return
	}
	v := t.usage.View()
	scale := t.state.TurnUsage.ContextTokenScale
	t.state.TurnUsage = v.Usage
	t.state.TurnUsage.ContextTokenScale = scale
}

func (t *turnExecution) cutUsage() {
	if t == nil || t.usage == nil || t.state == nil {
		return
	}
	v := t.usage.Cut()
	scale := t.state.TurnUsage.ContextTokenScale
	t.state.TurnUsage = v.Usage
	t.state.TurnUsage.ContextTokenScale = scale
	// Normalize counters once for state and every projection; calibration is
	// message metadata, never proof that any tokens were reported.
	if u := types.NormalizeTerminalUsage(&t.state.TurnUsage); u != nil {
		t.state.TurnUsage = *u
	}
	t.state.UsageSettlement = &types.AgentUsageSettlement{
		SessionID: v.Identity.SessionID, MessageID: v.Identity.MessageID,
		RequestID: v.Identity.RequestID, TurnID: v.Identity.TurnID,
		Usage: turnUsage(t.state), Partial: v.Partial,
	}
}

func newExecutionUsage(ctx context.Context, sessionID, messageID string, seed types.TokenUsage) *api.UsageBook {
	requestID, _ := types.RequestIDFromContext(ctx)
	return api.NewUsageBook(api.UsageIdentity{SessionID: sessionID, MessageID: messageID, RequestID: requestID}, seed)
}
