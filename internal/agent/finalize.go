package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	agenttools "github.com/Tencent/WeKnora/internal/agent/tools"
	"github.com/Tencent/WeKnora/internal/common"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/models/api"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/synthesistiming"
	"github.com/Tencent/WeKnora/internal/types"
)

// generationFailure marks an actual final generation failure. Admission
// failures (including an already expired parent) never receive this marker.
type generationFailure struct{ cause error }

func (e *generationFailure) Error() string { return e.cause.Error() }
func (e *generationFailure) Unwrap() error { return e.cause }

const defaultFinalAnswerPrompt = "Tool execution has ended for this run. Respond to the current task, including " +
	"the latest user corrections and source restrictions in the conversation. Base claims on " +
	"the evidence actually obtained; distinguish completed work from remaining work and explain " +
	"any missing evidence. Use the user's requested language and format. Do not claim that an " +
	"unperformed action succeeded."

// streamFinalAnswerToEventBus streams the final answer generation through EventBus
func (e *AgentEngine) streamFinalAnswerToEventBus(
	ctx context.Context,
	query string,
	state *types.AgentState,
	sessionID string,
	conversation []chat.Message,
) error {
	return e.streamFinalAnswerWithPrompt(ctx, query, state, sessionID, conversation, defaultFinalAnswerPrompt)
}

// streamFinalAnswerWithPrompt is the internal synthesis entry that lets a
// bounded retrieval turn state why new tools stopped while keeping one
// tool-free prompt appended to the live transcript.
func (e *AgentEngine) streamFinalAnswerWithPrompt(
	ctx context.Context,
	query string,
	state *types.AgentState,
	sessionID string,
	conversation []chat.Message,
	userPrompt string,
) (retErr error) {
	ctx, timing := synthesistiming.Begin(ctx)
	defer func() {
		fields := timing.Close(retErr != nil, retErr == nil && state != nil && state.IsComplete)
		common.PipelineInfo(context.Background(), "Agent", "synthesis_timing", fields)
	}()
	turn := executionFromContext(ctx)
	if turn == nil {
		// Without an explicit turn, the supplied context is the authorization
		// root. A phase context must carry its original turn to distinguish a
		// stage deadline from cancellation of the request itself.
		turn = &turnExecution{parent: ctx, state: state}
		ctx = context.WithValue(ctx, turnExecutionKey{}, turn)
	}
	work, cancel, err := turn.admitSynthesis(ctx, e.currentTime())
	if err != nil {
		return err
	}
	defer cancel()
	defer func() {
		if retErr != nil && turn.retrieval != nil && turn.retrieval.active() &&
			turn.parentErr() == nil && !isNonTimeoutAccessDenied(retErr) &&
			!errors.Is(retErr, context.Canceled) {
			retErr = &generationFailure{cause: retErr}
		}
		turn.finishSynthesis(retErr)
	}()
	// Retrieval admission can rebuild work from the original authorization
	// parent. Carry only the observation onto that unchanged admitted context.
	work = timing.Attach(work)
	ctx = event.CapturePublications(event.PublicationParent(work, turn.parent))
	if turn.retrieval != nil && turn.retrieval.active() {
		deadline, _ := ctx.Deadline()
		parentDeadline, _ := turn.parent.Deadline()
		fields := turn.retrieval.synthesisBudgetFields(e.currentTime(), deadline, parentDeadline)
		logSynthesisBudget("synthesis_budget_start", fields)
		started := time.Now()
		defer func() {
			synthesisBudgetEndFields(ctx, turn.parent, fields, retErr, started, time.Now())
			logSynthesisBudget("synthesis_budget_end", fields)
		}()
	}
	totalToolCalls := countTotalToolCalls(state.RoundSteps)
	logger.Infof(ctx, "[Agent][FinalAnswer] Synthesizing from %d steps, %d tool calls",
		len(state.RoundSteps), totalToolCalls)
	common.PipelineInfo(ctx, "Agent", "final_answer_start", map[string]interface{}{
		"session_id":   sessionID,
		"query":        query,
		"steps":        len(state.RoundSteps),
		"tool_results": totalToolCalls,
	})

	// Reuse the live transcript, including history, images, compaction and steer
	// messages. Tool output must retain its role and call ID; never promote it
	// into user instructions during error recovery or iteration-limit synthesis.
	messages := append([]chat.Message(nil), conversation...)
	messages = append(messages, chat.Message{Role: "user", Content: userPrompt})

	// Generate a single ID for this entire final answer stream
	answerID := generateEventID("answer")
	logger.Debugf(ctx, "[Agent][FinalAnswer] AnswerID: %s", answerID)
	splitter := agenttools.NewThinkStreamSplitter()
	pendingTerminalContent := ""
	emitVisible := func(content string) error {
		if content == "" {
			return nil
		}
		return e.emitSynthesisPublication(ctx, event.Event{
			ID: answerID, Type: event.EventAgentFinalAnswer, SessionID: sessionID,
			Data: event.AgentFinalAnswerData{Content: content},
		})
	}
	coalescer := &synthesisCoalescer{
		maxBytes: synthesisCoalesceMaxBytes,
		maxHold:  synthesisCoalesceMaxHold,
		now:      e.currentTime,
		emit:     emitVisible,
	}
	coalescer.resetSegment()
	defer coalescer.discard()
	terminalRejected := false
	// A timer flush publishes synchronously through the original EventBus
	// path, so every custom frame still runs its live authorization and
	// CommitPublication checks. Re-check cancel/denial before flushing.
	timerWait := &synthesisStreamWait{
		timer: coalescer.timerChannel,
		fire: func() error {
			if terminalRejected || coalescer.rejected {
				return nil
			}
			if turn.retrieval != nil && isNonTimeoutAccessDenied(turn.retrieval.accessDenied) {
				return turn.retrieval.accessDenied
			}
			if err := turn.parentErr(); err != nil {
				return err
			}
			if turn.retrieval != nil && turn.retrieval.accessDenied != nil {
				return turn.retrieval.accessDenied
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := event.CheckPublication(ctx); err != nil {
				return err
			}
			if err := event.PublicationFailure(ctx); err != nil {
				return err
			}
			return coalescer.flush()
		},
		abort: func() {
			terminalRejected = true
			pendingTerminalContent = ""
			coalescer.reject()
		},
	}

	// Tool-free synthesis defaults to explicit thinking off without mutating
	// the configured user preference. A protocol client with proven legacy
	// built-in eligibility may adopt this server-only snapshot instead.
	var configuredThinking *bool
	if e.config.Thinking != nil {
		thinking := *e.config.Thinking
		configuredThinking = &thinking
	}
	llmResult, err := e.streamLLMToEventBusWithInputCheck(
		ctx,
		messages,
		&chat.ChatOptions{
			Temperature:     e.config.Temperature,
			PromptCacheKey:  sessionID,
			ToolChoice:      "none",
			Thinking:        new(false),
			ReasoningEffort: api.ReasoningOff,
			FinalSynthesisPreferences: &api.FinalSynthesisPreferences{
				Thinking: configuredThinking,
				ReasoningEffort: chat.SanitizeReasoningEffort(
					ctx, e.config.ReasoningEffort, "agent config"),
				LegacyBuiltinThinkingDefault: e.config.LegacyBuiltinThinkingDefault,
			},
		},
		func(chunk *types.StreamResponse, _ string) {
			if terminalRejected || coalescer.rejected {
				return
			}
			// Defensive filter: only emit answer content, skip thinking chunks.
			// A thought segment is a publication boundary: flush the prior body
			// segment synchronously and start the next segment with an immediate
			// first increment instead of merging across the boundary.
			if chunk.ResponseType == types.ResponseTypeThinking {
				if err := coalescer.segmentBoundary(); err != nil {
					coalescer.fail(err)
				}
				return
			}
			if chunk.ResponseType != types.ResponseTypeAnswer {
				if err := coalescer.segmentBoundary(); err != nil {
					return
				}
			}
			// A provider Done chunk is provisional until the whole stream validates.
			// If more text follows it, preserve text order without declaring success.
			if pendingTerminalContent != "" {
				if err := coalescer.segmentBoundary(); err != nil {
					return
				}
				if err := coalescer.feed(pendingTerminalContent); err != nil {
					coalescer.fail(err)
					return
				}
				if err := coalescer.segmentBoundary(); err != nil {
					return
				}
				pendingTerminalContent = ""
			}
			_, visible := splitter.Feed(chunk.Content)
			if chunk.Done {
				pendingTerminalContent = visible
				return
			}
			if err := coalescer.feed(visible); err != nil {
				coalescer.fail(err)
			}
		},
		timerWait,
		true,
	)
	// Parent authorization wins over both a provider result and a provider
	// error. Only expiration of the bounded child phase can preserve a valid
	// completed answer.
	if turn.retrieval != nil && isNonTimeoutAccessDenied(turn.retrieval.accessDenied) {
		return turn.retrieval.accessDenied
	}
	if parentErr := turn.parentErr(); parentErr != nil {
		return parentErr
	}
	if turn.retrieval != nil && turn.retrieval.accessDenied != nil {
		return turn.retrieval.accessDenied
	}
	if err != nil {
		logger.Errorf(ctx, "[Agent][FinalAnswer] Final answer generation failed: %v", err)
		common.PipelineError(ctx, "Agent", "final_answer_stream_failed", map[string]interface{}{
			"session_id": sessionID,
			"error":      err.Error(),
		})
		return err
	}
	if publishErr := event.PublicationFailure(ctx); publishErr != nil {
		return publishErr
	}

	// Safety net: strip any residual <think> blocks that may have leaked through
	fullAnswer := agenttools.StripThinkBlocks(llmResult.Content)
	if len(llmResult.ToolCalls) > 0 {
		return errRetrievalSynthesisRequestedTools
	}
	if strings.TrimSpace(fullAnswer) == "" {
		return errRetrievalSynthesisEmpty
	}
	_, tail := splitter.Flush()
	truncated := isLengthFinishReason(llmResult.FinishReason)
	if turn.retrieval != nil && turn.retrieval.stopReason == retrievalStopGenerationReserve &&
		(truncated || !isNaturalStopFinishReason(llmResult.FinishReason)) {
		return errIncompleteAgentTurn
	}
	if err := turn.parentErr(); err != nil {
		return err
	}
	// Drain any buffered visible increments in order only after the
	// completion validations above succeed and before references or the
	// terminal Done event. A failed drain discards the remainder and never
	// becomes a successful answer.
	if err := coalescer.flush(); err != nil {
		if failure := event.PublicationFailure(ctx); failure != nil {
			return failure
		}
		return err
	}
	if err := event.PublicationFailure(ctx); err != nil {
		return err
	}
	if truncated {
		state.RoundSteps = append(state.RoundSteps, types.AgentStep{
			Iteration: state.CurrentRound, Thought: fullAnswer, Timestamp: time.Now(), Truncated: true,
			UserMessagesBefore: append([]string(nil), state.PendingSteerMessages...),
		})
		state.PendingSteerMessages = nil
	}
	// Commit the authorized result before notifying subscribers. A subscriber
	// may cancel on Done to stop transport; that is after this success point.
	terminalContent := pendingTerminalContent + tail
	terminalParts := splitSynthesisBody(terminalContent, synthesisCoalesceMaxPublicationBytes)
	terminalDoneContent := ""
	if len(terminalParts) > 0 {
		for i, part := range terminalParts {
			if i == len(terminalParts)-1 {
				terminalDoneContent = part
				break
			}
			if err := turn.parentErr(); err != nil {
				return err
			}
			if err := event.CheckPublication(ctx); err != nil {
				return err
			}
			if err := emitVisible(part); err != nil {
				if failure := event.PublicationFailure(ctx); failure != nil {
					return failure
				}
				return err
			}
			if err := turn.parentErr(); err != nil {
				return err
			}
			if err := event.PublicationFailure(ctx); err != nil {
				return err
			}
		}
	}
	if err := turn.parentErr(); err != nil {
		return err
	}
	if err := event.CheckPublication(ctx); err != nil {
		// The stream already validated a whole answer. A child deadline can
		// still stop uncommitted tail parts, but a single terminal frame
		// remains eligible for the parent and live reference checks below.
		if len(terminalParts) > 1 || err != context.DeadlineExceeded || ctx.Err() != context.DeadlineExceeded {
			return err
		}
	}
	if err := event.PublicationFailure(ctx); err != nil {
		return err
	}
	if err := e.commitAnswerReferences(ctx, state, fullAnswer, sessionID); err != nil {
		return err
	}
	if err := turn.parentErr(); err != nil {
		return err
	}
	state.FinalAnswer = fullAnswer
	state.IsComplete = true
	// Only a validated, nonempty result may emit the single successful terminal.
	_ = e.emitSynthesisPublication(event.AnswerCommitted(ctx), event.Event{
		ID: answerID, Type: event.EventAgentFinalAnswer, SessionID: sessionID,
		Data: event.AgentFinalAnswerData{Content: terminalDoneContent, Done: true, Truncated: truncated},
	})
	logger.Infof(ctx, "[Agent][FinalAnswer] Final answer generated: %d characters", len(fullAnswer))
	common.PipelineInfo(ctx, "Agent", "final_answer_done", map[string]interface{}{
		"session_id": sessionID,
		"answer_len": len(fullAnswer),
	})
	return nil
}

// This measures synchronous answer/reference subscribers, including Done.
// Reference authorization is separate; scoped append/proof observations also
// include failure events carrying this context. Outside synthesis it is a no-op
// observation around the same synchronous emit.
func (e *AgentEngine) emitSynthesisPublication(ctx context.Context, evt event.Event) error {
	span := synthesistiming.Start(ctx, synthesistiming.Publication)
	err := e.eventBus.Emit(ctx, evt)
	span.End(err)
	if err == nil {
		synthesistiming.Observe(ctx, synthesistiming.FirstPublicationReturned)
	}
	return err
}

// handleMaxIterations generates a final answer when the agent loop exhausted all iterations
// without the LLM producing a natural stop. Only validated synthesis marks the state complete.
func (e *AgentEngine) handleMaxIterations(
	ctx context.Context, query string, state *types.AgentState, sessionID string, messages []chat.Message,
) error {
	logger.Info(ctx, "Reached max iterations, generating final answer")
	common.PipelineWarn(ctx, "Agent", "max_iterations_reached", map[string]interface{}{
		"iterations": state.CurrentRound,
		"max":        e.config.MaxIterations,
	})

	// Stream final answer generation through EventBus
	if err := e.streamFinalAnswerToEventBus(ctx, query, state, sessionID, messages); err != nil {
		logger.Errorf(ctx, "Failed to synthesize final answer: %v", err)
		common.PipelineError(ctx, "Agent", "final_answer_failed", map[string]interface{}{
			"error": err.Error(),
		})
		return fmt.Errorf("final answer synthesis failed: %w", err)
	}
	return nil
}

// emitCompletionEvent emits the EventAgentComplete event with execution summary.
func (e *AgentEngine) emitCompletionEvent(
	ctx context.Context, state *types.AgentState, sessionID, messageID string, startTime time.Time,
) {
	steps := state.RoundSteps
	if len(state.PendingSteerMessages) > 0 {
		// A stop or model failure can arrive after delivery but before the next
		// response exists. Preserve that boundary without inventing an answer.
		steps = append(append([]types.AgentStep(nil), steps...), types.AgentStep{
			Iteration: state.CurrentRound, UserMessagesBefore: state.PendingSteerMessages,
		})
	}
	// Convert knowledge refs to interface{} slice for event data
	knowledgeRefsInterface := make([]interface{}, 0, len(state.KnowledgeRefs))
	for _, ref := range state.KnowledgeRefs {
		knowledgeRefsInterface = append(knowledgeRefsInterface, ref)
	}

	e.eventBus.Emit(ctx, event.Event{
		ID:        generateEventID("complete"),
		Type:      event.EventAgentComplete,
		SessionID: sessionID,
		Data: event.AgentCompleteData{
			FinalAnswer:     state.FinalAnswer,
			KnowledgeRefs:   knowledgeRefsInterface,
			AgentSteps:      steps,
			Usage:           turnUsage(state),
			UsageSettlement: types.CloneAgentUsageSettlement(state.UsageSettlement),
			TotalSteps:      len(state.RoundSteps),
			TotalDurationMs: time.Since(startTime).Milliseconds(),
			MessageID:       messageID, // Include message ID for proper message update
			Failure:         types.CloneMessageExecutionTerminal(state.LifecycleFailure),
		},
	})

	logger.Infof(ctx, "Agent execution completed in %d rounds", state.CurrentRound)
}

// turnUsage returns the turn's aggregated LLM usage, or nil when no round
// reported usage so the field stays absent from the completion event and the
// persisted message alike.
func turnUsage(state *types.AgentState) *types.TokenUsage {
	// A token scale is worth persisting on its own: the next turn's history
	// loading is calibrated by it even when this provider reported no total.
	if state == nil || (state.TurnUsage.TotalTokens == 0 && state.TurnUsage.ContextTokenScale <= 0) {
		return nil
	}
	usage := state.TurnUsage
	return &usage
}

// synthesisCoalescer merges consecutive visible body increments of the same
// final-answer event and segment into bounded synchronous publications. It has
// no background timer: byte and wall-time bounds are checked on the stream
// path, and callers explicitly drain on success or discard on failure/cancel.
type synthesisCoalescer struct {
	maxBytes int
	maxHold  time.Duration
	now      func() time.Time
	emit     func(string) error
	buf      []byte
	since    time.Time
	first    bool
	err      error
	timer    *time.Timer
	timerC   <-chan time.Time
	rejected bool
}

const (
	synthesisCoalesceMaxBytes            = 512
	synthesisCoalesceMaxHold             = 80 * time.Millisecond
	synthesisCoalesceMaxPublicationBytes = 2048
)

func (c *synthesisCoalescer) resetSegment() {
	if c == nil {
		return
	}
	c.first = true
}

func (c *synthesisCoalescer) feed(content string) error {
	if c == nil || content == "" {
		return nil
	}
	if c.err != nil {
		return c.err
	}
	if c.rejected {
		return nil
	}
	if c.first {
		c.first = false
		return c.publish(content)
	}
	if len(c.buf) == 0 {
		c.since = c.now()
		c.armTimer()
	}
	c.buf = append(c.buf, content...)
	if len(c.buf) >= c.maxBytes || c.now().Sub(c.since) >= c.maxHold {
		return c.flush()
	}
	return nil
}

func (c *synthesisCoalescer) armTimer() {
	if c == nil || c.maxHold <= 0 {
		return
	}
	c.stopTimer()
	c.timer = time.NewTimer(c.maxHold)
	c.timerC = c.timer.C
}

func (c *synthesisCoalescer) stopTimer() {
	if c == nil {
		return
	}
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
	c.timerC = nil
}

func (c *synthesisCoalescer) timerChannel() <-chan time.Time {
	if c == nil {
		return nil
	}
	return c.timerC
}

func (c *synthesisCoalescer) segmentBoundary() error {
	if c == nil || c.rejected {
		return nil
	}
	if err := c.flush(); err != nil {
		return err
	}
	c.resetSegment()
	return nil
}

func (c *synthesisCoalescer) flush() error {
	if c == nil {
		return nil
	}
	c.stopTimer()
	if c.rejected {
		return nil
	}
	if len(c.buf) == 0 {
		if c.err != nil {
			return c.err
		}
		return nil
	}
	if c.err != nil {
		return c.err
	}
	content := string(c.buf)
	c.buf = nil
	c.since = time.Time{}
	return c.publish(content)
}

func (c *synthesisCoalescer) publish(content string) error {
	if c.err != nil {
		return c.err
	}
	for _, part := range splitSynthesisBody(content, synthesisCoalesceMaxPublicationBytes) {
		if err := c.emit(part); err != nil {
			c.fail(err)
			return c.err
		}
	}
	return nil
}

// splitSynthesisBody bounds each publication while preserving every UTF-8
// code point at the split boundary.
func splitSynthesisBody(content string, maxBytes int) []string {
	if content == "" {
		return nil
	}
	if maxBytes <= 0 {
		return []string{content}
	}
	parts := make([]string, 0, len(content)/maxBytes+1)
	for len(content) > maxBytes {
		cut := maxBytes
		for cut > 0 && !utf8.RuneStart(content[cut]) {
			cut--
		}
		if cut == 0 {
			_, size := utf8.DecodeRuneInString(content)
			if size <= 0 {
				size = 1
			}
			cut = size
		}
		parts = append(parts, content[:cut])
		content = content[cut:]
	}
	if content != "" {
		parts = append(parts, content)
	}
	return parts
}

func (c *synthesisCoalescer) fail(err error) {
	if c == nil || err == nil {
		return
	}
	if c.err == nil {
		c.err = err
	}
	c.discard()
}

func (c *synthesisCoalescer) reject() {
	if c == nil {
		return
	}
	c.rejected = true
	c.stopTimer()
	c.buf = nil
	c.since = time.Time{}
	c.first = false
}

func (c *synthesisCoalescer) discard() {
	if c == nil {
		return
	}
	c.stopTimer()
	c.buf = nil
	c.since = time.Time{}
	c.first = false
}
