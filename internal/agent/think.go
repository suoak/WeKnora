package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Tencent/WeKnora/internal/agent/compaction"
	agenttools "github.com/Tencent/WeKnora/internal/agent/tools"
	"github.com/Tencent/WeKnora/internal/answerwindow"
	"github.com/Tencent/WeKnora/internal/common"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/modelcontext"
	"github.com/Tencent/WeKnora/internal/models/api"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/synthesistiming"
	"github.com/Tencent/WeKnora/internal/types"
)

var errLLMStreamStalled = errors.New("LLM stream stalled")

// streamLLMResult holds accumulated output from a streaming LLM call.
type streamLLMResult struct {
	Content          string
	ReasoningContent string // accumulated reasoning content, kept separate from answer
	// ReasoningSignature / ReasoningMetadata arrive on the closing chunk's
	// Data and must be persisted with the step for replay.
	ReasoningSignature string
	ReasoningMetadata  types.ProviderMetadata
	ToolCalls          []types.LLMToolCall
	Usage              *types.TokenUsage
	FinishReason       string // actual finish_reason from LLM (captured from last stream chunk)
	StreamError        string // error message from stream (e.g., timeout), kept separate from Content
}

// streamTerminalState tracks the answer-level terminal state of one provider
// stream. A single boolean cannot express the protocol: thinking-phase
// completion (ThinkingEmitter.Finish / StreamAssembler.Finish) is not an
// answer terminal, trailing usage chunks may follow a terminal answer, a new
// payload after a claimed terminal invalidates it, and a stream whose channel
// closes silently (guard adapters, cancelled contexts) never completed.
type streamTerminalState uint8

const (
	// streamStateOpen means no valid whole-response terminal has arrived yet,
	// or a previously observed terminal was invalidated by a later payload.
	streamStateOpen streamTerminalState = iota
	// streamStateCompleted means the provider delivered a legitimate
	// whole-response terminal; only payload-free trailing metadata/phase-close
	// frames keep this state.
	streamStateCompleted
	// streamStateIncomplete means the provider marked the response incomplete
	// (FinishReasonIncomplete); it can never transition back to Completed.
	streamStateIncomplete
	// streamStateError means an error chunk or stall was observed; absorbing.
	streamStateError
)

// advanceStreamTerminal applies one non-error chunk to the terminal state
// machine. The table mirrors the production emitters:
//   - Thinking frames are phase markers; an empty Done thinking frame after a
//     completed tool-call answer (StreamAssembler.Finish on the thinking+tool
//     path) keeps Completed, while new thinking content invalidates it.
//   - Tool-call notification frames are never terminals and invalidate any
//     earlier Completed state.
//   - Answer frames (including the historical empty ResponseType) complete on
//     Done=true unless they carry FinishReasonIncomplete; Done=false frames
//     keep Completed only when they carry no new answer content or tool calls.
func advanceStreamTerminal(state streamTerminalState, chunk *types.StreamResponse) streamTerminalState {
	if state == streamStateError || state == streamStateIncomplete {
		return state
	}
	switch chunk.ResponseType {
	case types.ResponseTypeThinking:
		if state == streamStateCompleted && (chunk.Content != "" || !chunk.Done) {
			return streamStateOpen
		}
		return state
	case types.ResponseTypeToolCall:
		return streamStateOpen
	case types.ResponseTypeAnswer, "":
		if chunk.FinishReason == types.FinishReasonIncomplete {
			return streamStateIncomplete
		}
		if chunk.Done {
			return streamStateCompleted
		}
		if state == streamStateCompleted && (chunk.Content != "" || len(chunk.ToolCalls) > 0) {
			return streamStateOpen
		}
		return state
	default:
		return state
	}
}

// synthesisStreamWait optionally lets a consumer wait for a bounded
// coalescing flush on the same goroutine that reads provider frames. It never
// runs its callback asynchronously.
type synthesisStreamWait struct {
	timer func() <-chan time.Time
	fire  func() error
	abort func()
	// Ordinary pending text must not be promoted by a decoder's EOF flush.
	// Forced synthesis retains its separately validated terminal contract.
	rejectIncompleteEOF bool
	originDecoder       *modelcontext.OriginStreamDecoder
	originEmit          func(*types.StreamResponse, []modelcontext.OriginSpan, uint64, time.Time) error
	originFail          func(error)
}

func (w *synthesisStreamWait) reject() {
	if w != nil && w.abort != nil {
		w.abort()
	}
}

// streamLLMToEventBus streams LLM response through EventBus (generic method)
// emitFunc: callback to emit each chunk event
func (e *AgentEngine) streamLLMToEventBus(
	ctx context.Context,
	messages []chat.Message,
	opts *chat.ChatOptions,
	emitFunc func(chunk *types.StreamResponse, fullContent string),
) (*streamLLMResult, error) {
	return e.streamLLMToEventBusWithWait(ctx, messages, opts, emitFunc, nil)
}

func (e *AgentEngine) streamLLMToEventBusWithWait(
	ctx context.Context,
	messages []chat.Message,
	opts *chat.ChatOptions,
	emitFunc func(chunk *types.StreamResponse, fullContent string),
	wait *synthesisStreamWait,
) (*streamLLMResult, error) {
	return e.streamLLMToEventBusWithInputCheck(ctx, messages, opts, emitFunc, wait, false)
}

func (e *AgentEngine) streamLLMToEventBusWithInputCheck(
	ctx context.Context,
	messages []chat.Message,
	opts *chat.ChatOptions,
	emitFunc func(chunk *types.StreamResponse, fullContent string),
	wait *synthesisStreamWait,
	checkFinalInput bool,
) (*streamLLMResult, error) {
	if window := answerwindow.FromContext(ctx); window != nil {
		if err := window.Check(); err != nil {
			return nil, err
		}
		if window.NoFurtherRequests() {
			return nil, errSynthesisAlreadyAttempted
		}
	}
	logger.Debugf(ctx, "[Agent][Stream] Starting LLM stream with %d messages", len(messages))

	// No wall-clock deadline here: a round that streams a large tool-call
	// payload (a whole file body inside write_sandbox_file) legitimately runs
	// for minutes while producing output the entire time. Cutting it off by
	// total elapsed time discards the half-assembled call. What must be caught
	// is a stream that stops producing, which the watchdog below handles.
	// The provider transport still applies its own overall ceiling.
	llmCtx, llmCancel := context.WithCancel(ctx)
	defer llmCancel()

	// Seeded before the request goes out so the watchdog also bounds
	// time-to-first-token, not just the gaps between chunks.
	var lastChunkAt atomic.Int64
	lastChunkAt.Store(time.Now().UnixNano())

	if checkFinalInput {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	// Encode once because replay can register handles used by subsequent encodes.
	// Final synthesis estimates and sends this same model-context view.
	messages = e.modelContext.EncodeMessages(messages)
	if checkFinalInput {
		budget, err := e.finalInputCompletionBudget(ctx, messages)
		if err != nil {
			return nil, err
		}
		finalOptions := *opts
		finalOptions.MaxCompletionTokens = budget
		opts = &finalOptions
		// Preflight spends the synthesis deadline, outside the stream stall window.
		lastChunkAt.Store(time.Now().UnixNano())
	}
	reportModelContextLeaks(ctx, "Agent", e.modelContext, messages)
	prefixFingerprint := chat.PromptPrefixFingerprint(messages, opts)
	llmCtx = types.WithLLMCallMetadata(llmCtx, "agent_round", prefixFingerprint)
	turn := executionFromContext(ctx)
	var usageCall *api.UsageCall
	if turn != nil && turn.usage != nil {
		var beginErr error
		usageCall, beginErr = turn.usage.Begin()
		if beginErr != nil {
			return nil, beginErr
		}
		llmCtx = api.WithUsageCall(llmCtx, usageCall)
	}
	// Every dispatched ChatStream invocation is an attempt, including an
	// error whose network-send outcome is unknown. No tokens are invented.
	stallTimeout := e.getLLMStallTimeout()
	stalled, stopWatchdog := watchStreamStall(llmCtx, llmCancel, stallTimeout, &lastChunkAt)
	defer stopWatchdog()
	call := synthesistiming.Start(ctx, synthesistiming.ChatStream)
	stream, err := e.chatModel.ChatStream(llmCtx, messages, opts)
	call.End(err)
	if err != nil {
		if failure := answerwindow.CheckContext(ctx); failure != nil {
			return nil, failure
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if stalled.Load() {
			return nil, fmt.Errorf("%w: no output for %s", errLLMStreamStalled, stallTimeout)
		}
		logger.Errorf(ctx, "[Agent][Stream] Failed to start LLM stream: %v", err)
		return nil, err
	}

	result := &streamLLMResult{}
	// Refresh from the per-attempt snapshot set. Parser-owned snapshots
	// survive dropped final consumer frames; non-parser legacy calls retain
	// their existing consumer-frame path. The sole final cut is in executeLoop.
	if turn != nil {
		defer func() {
			if usageCall != nil {
				if result.Usage != nil {
					usageCall.ObserveLegacy(ctx, *result.Usage, result.StreamError == "" && ctx.Err() == nil)
				}
				turn.refreshUsage() // replace from the call set; never add twice
			} else if result.Usage != nil {
				// Standalone legacy/test turnExecution without a U1 book.
				turn.state.TurnUsage.Accumulate(*result.Usage)
			}
		}()
	}
	terminal := streamStateOpen
	streamStopped := func() (*streamLLMResult, error) {
		if failure := event.PublicationFailure(ctx); failure != nil {
			return result, failure
		}
		if failure := answerwindow.CheckContext(ctx); failure != nil {
			return result, failure
		}
		if stalled.Load() {
			return result, fmt.Errorf("%w: no output for %s", errLLMStreamStalled, stallTimeout)
		}
		if terminal == streamStateCompleted {
			return result, nil
		}
		return result, llmCtx.Err()
	}
	chunkCount := 0
	responseTypeCounts := make(map[string]int)
	firstChunkTime := time.Time{}
	answerDecoder := e.modelContext.StreamDecoder()
	thinkingDecoder := e.modelContext.StreamDecoder()
	timerExpired := false
	var expiredTimer <-chan time.Time
	readyWhileTimer := 0
	const maxReadyWhileTimer = 8
	var frameOrigin uint64
	flushTimer := func() (bool, error) {
		if err := ctx.Err(); err != nil {
			if terminal == streamStateCompleted {
				return true, nil
			}
			return true, err
		}
		if err := wait.fire(); err != nil {
			if failure := event.PublicationFailure(ctx); failure != nil {
				return true, failure
			}
			return true, err
		}
		timerExpired = false
		expiredTimer = nil
		readyWhileTimer = 0
		return false, nil
	}

	for {
		var chunk types.StreamResponse
		var open bool
		haveChunk := false
		// Prefer an already available terminal/usage frame. This preserves a
		// completed response at the boundary, but never waits indefinitely on
		// an idle provider after the admitted phase has expired.
		if event.HasPublicationCapture(ctx) {
			if timerExpired &&
				(wait == nil || wait.timer == nil || wait.timer() != expiredTimer) {
				timerExpired = false
				expiredTimer = nil
				readyWhileTimer = 0
			}
			if timerExpired {
				if readyWhileTimer < maxReadyWhileTimer {
					select {
					case chunk, open = <-stream:
						haveChunk = true
						readyWhileTimer++
					default:
					}
				}
				if !haveChunk {
					if stop, err := flushTimer(); stop {
						return result, err
					}
					continue
				}
			}
			if !haveChunk {
				select {
				case chunk, open = <-stream:
				default:
					var timerC <-chan time.Time
					if wait != nil && wait.timer != nil &&
						terminal != streamStateError && terminal != streamStateIncomplete {
						timerC = wait.timer()
					}
					select {
					case chunk, open = <-stream:
					case <-timerC:
						// A terminal or usage frame may become ready with the
						// timer. Drain a bounded quota of ready provider frames
						// before the synchronous flush so terminal/usage/refusal
						// state is recorded first, while starving no timer.
						timerExpired = true
						expiredTimer = timerC
						readyWhileTimer = 0
						continue
					case <-llmCtx.Done():
						return streamStopped()
					}
				}
			}
		} else {
			select {
			case chunk, open = <-stream:
			default:
				select {
				case chunk, open = <-stream:
				case <-llmCtx.Done():
					return streamStopped()
				}
			}
		}
		if !open {
			synthesistiming.Observe(ctx, synthesistiming.StreamInputClosed)
			break
		}
		if window := answerwindow.FromContext(ctx); window != nil {
			// The Web guard observes raw tools before its potentially slow proof.
			// This also covers models that need no Web guard wrapper.
			if len(chunk.ToolCalls) != 0 || chunk.ResponseType == types.ResponseTypeToolCall {
				if err := window.Tools(); err != nil {
					return result, err
				}
			}
			if chunk.Usage != nil {
				result.Usage = chunk.Usage // Already received billed metadata.
			}
			if err := window.Check(); err != nil {
				return result, err
			}
		}
		lastChunkAt.Store(time.Now().UnixNano())
		chunkCount++
		if chunkCount == 1 {
			firstChunkTime = time.Now()
		}
		responseTypeCounts[string(chunk.ResponseType)]++

		// Capture error messages from the stream (e.g., "context deadline exceeded")
		// but do NOT append them to result.Content — they would leak to the user
		// as if they were part of the LLM answer. The tool calls and finish
		// reason riding along on the error chunk are what the provider had
		// assembled when the stream broke; keeping them lets the caller log and
		// reason about a partial call instead of seeing a clean empty response.
		if chunk.ResponseType == types.ResponseTypeError {
			if window := answerwindow.FromContext(ctx); window != nil {
				window.Withdraw()
			}
			terminal = streamStateError
			wait.reject()
			timerExpired = false
			expiredTimer = nil
			readyWhileTimer = 0
			result.StreamError = chunk.Content
			if result.StreamError == "" {
				result.StreamError = "LLM stream error"
			}
			if len(chunk.ToolCalls) > 0 {
				result.ToolCalls = chunk.ToolCalls
			}
			if chunk.FinishReason != "" {
				result.FinishReason = chunk.FinishReason
			}
			// A provider error frame may carry usage already billed; keep it
			// even though the response is not a usable answer.
			if chunk.Usage != nil {
				result.Usage = chunk.Usage
			}
			continue
		}
		frameOrigin++
		candidateAt := time.Now()
		var originSpans []modelcontext.OriginSpan
		if chunk.ResponseType == types.ResponseTypeThinking {
			chunk.Content = thinkingDecoder.Feed(chunk.Content)
			if chunk.Done {
				chunk.Content += thinkingDecoder.Flush()
			}
		} else if wait != nil && wait.originDecoder != nil {
			var decodeErr error
			originSpans, decodeErr = wait.originDecoder.Feed(chunk.Content, frameOrigin)
			if decodeErr != nil {
				if wait.originFail != nil {
					wait.originFail(decodeErr)
				}
				return result, decodeErr
			}
			if chunk.Done {
				tail, decodeErr := wait.originDecoder.Flush()
				if decodeErr != nil {
					if wait.originFail != nil {
						wait.originFail(decodeErr)
					}
					return result, decodeErr
				}
				originSpans = append(originSpans, tail...)
			}
			chunk.Content = decodedOriginText(originSpans)
		} else {
			chunk.Content = answerDecoder.Feed(chunk.Content)
			if chunk.Done {
				chunk.Content += answerDecoder.Flush()
			}
		}
		e.modelContext.DecodeToolCalls(chunk.ToolCalls)

		if chunk.Content != "" {
			isExtracted := chunk.Data != nil && chunk.Data["source"] != nil
			if !isExtracted {
				if chunk.ResponseType == types.ResponseTypeThinking {
					result.ReasoningContent += chunk.Content
				} else {
					result.Content += chunk.Content
				}
			}
		}

		if len(chunk.ToolCalls) > 0 {
			result.ToolCalls = chunk.ToolCalls
		}

		terminal = advanceStreamTerminal(terminal, &chunk)
		if terminal == streamStateError || terminal == streamStateIncomplete {
			if window := answerwindow.FromContext(ctx); window != nil {
				window.Withdraw()
			}
			wait.reject()
			timerExpired = false
			expiredTimer = nil
			readyWhileTimer = 0
		}

		if chunk.Usage != nil {
			result.Usage = chunk.Usage
		}

		if chunk.FinishReason != "" {
			result.FinishReason = chunk.FinishReason
		}
		if sig, ok := chunk.Data["reasoning_signature"].(string); ok && sig != "" {
			result.ReasoningSignature = sig
		}
		if md, ok := chunk.Data["reasoning_metadata"].(types.ProviderMetadata); ok && len(md) > 0 {
			result.ReasoningMetadata = md
		}

		if wait != nil && wait.originEmit != nil {
			if err := wait.originEmit(&chunk, originSpans, frameOrigin, candidateAt); err != nil {
				return result, err
			}
		} else if emitFunc != nil {
			emitFunc(&chunk, result.Content)
		}
		if err := event.PublicationFailure(ctx); err != nil {
			return result, err
		}
		// A continuously readable provider must not starve an expired
		// coalescing timer. After this frame's terminal/rejection/usage
		// handling, record expiry so the next loop probe prioritizes a
		// bounded quota of ready provider frames before the flush.
		if wait != nil && wait.timer != nil &&
			terminal != streamStateError && terminal != streamStateIncomplete &&
			!timerExpired {
			if timerC := wait.timer(); timerC != nil {
				select {
				case <-timerC:
					timerExpired = true
					expiredTimer = timerC
					readyWhileTimer = 0
				default:
				}
			}
		}
	}
	if wait != nil && wait.rejectIncompleteEOF && terminal != streamStateCompleted {
		wait.reject()
	}
	answerTail := ""
	var originTail []modelcontext.OriginSpan
	if wait != nil && wait.originDecoder != nil {
		var decodeErr error
		originTail, decodeErr = wait.originDecoder.Flush()
		if decodeErr != nil {
			if wait.originFail != nil {
				wait.originFail(decodeErr)
			}
			return result, decodeErr
		}
		answerTail = decodedOriginText(originTail)
	} else {
		answerTail = answerDecoder.Flush()
	}
	thinkingTail := thinkingDecoder.Flush()
	result.Content += answerTail
	result.ReasoningContent += thinkingTail
	if wait != nil && wait.originEmit != nil {
		// Release old attributed prose before queued display boundaries. A real
		// terminal Flush alone decides unresolved private protocol disposition.
		frameOrigin++
		tailChunk := &types.StreamResponse{ResponseType: types.ResponseTypeAnswer, Content: answerTail}
		if err := wait.originEmit(tailChunk, originTail, frameOrigin, time.Now()); err != nil {
			return result, err
		}
		if thinkingTail != "" {
			frameOrigin++
			tailChunk := &types.StreamResponse{ResponseType: types.ResponseTypeThinking, Content: thinkingTail}
			if err := wait.originEmit(tailChunk, nil, frameOrigin, time.Now()); err != nil {
				return result, err
			}
		}
	} else if emitFunc != nil {
		if thinkingTail != "" {
			emitFunc(&types.StreamResponse{ResponseType: types.ResponseTypeThinking, Content: thinkingTail}, result.Content)
		}
		if answerTail != "" {
			emitFunc(&types.StreamResponse{ResponseType: types.ResponseTypeAnswer, Content: answerTail}, result.Content)
		}
	}
	// Some providers stream tool-call argument fragments but expose the
	// accumulated call in the final chunk. Decode once more after assembly so
	// handles split across provider chunks cannot leak into tool execution.
	e.modelContext.DecodeToolCalls(result.ToolCalls)
	if err := event.PublicationFailure(ctx); err != nil {
		return result, err
	}
	if terminal != streamStateError && terminal != streamStateIncomplete {
		if err := answerwindow.CheckContext(ctx); err != nil {
			return result, err
		}
	}
	for _, toolCall := range result.ToolCalls {
		if len(toolCall.UnresolvedHandles) == 0 {
			continue
		}
		logger.Warnf(ctx,
			"[Agent][Stream] Tool %s (%s) contains unresolvable model handle(s): %v",
			toolCall.Function.Name, toolCall.ID, toolCall.UnresolvedHandles,
		)
	}
	if orphans := e.modelContext.OrphanResourceHandles(result.Content); len(orphans) > 0 {
		logger.Warnf(ctx, "[Agent][Stream] Model emitted %d unresolvable resource handle(s): %v",
			len(orphans), orphans)
	}

	// Stream diagnostic summary: helps identify non-streaming patterns
	streamDuration := time.Duration(0)
	if !firstChunkTime.IsZero() {
		streamDuration = time.Since(firstChunkTime)
	}
	logger.Infof(ctx, "[Agent][Stream] Completed: chunks=%d, content_len=%d, tool_calls=%d, "+
		"stream_duration=%dms, type_distribution=%v",
		chunkCount, len(result.Content), len(result.ToolCalls),
		streamDuration.Milliseconds(), responseTypeCounts)

	// Resolve the stream's final disposition after the channel closes:
	//  1. watchdog stall is always an error;
	//  2. explicit error / incomplete frames stay errors;
	//  3. a stream that closes without any provider response terminal is
	//     partial: a cancelled context is reported as the wrapped context error
	//     (so errors.Is keeps DeadlineExceeded/Canceled and Canceled is not
	//     retried), while a silent close with a live context is an early end;
	//  4. a legitimately completed response is returned as success even if the
	//     context deadline fires right after the terminal arrived.
	if stalled.Load() {
		result.StreamError = fmt.Sprintf("LLM stream stalled: no output for %s", stallTimeout)
		return result, fmt.Errorf("%w: no output for %s", errLLMStreamStalled, stallTimeout)
	}
	switch terminal {
	case streamStateError:
		if result.StreamError == "" {
			result.StreamError = "LLM stream error"
		}
		return result, fmt.Errorf("LLM stream error: %s", result.StreamError)
	case streamStateIncomplete:
		result.StreamError = types.StreamEndedEarlyError
		return result, fmt.Errorf("LLM stream error: %s", result.StreamError)
	case streamStateOpen:
		if ctxErr := ctx.Err(); ctxErr != nil {
			result.StreamError = ctxErr.Error()
			return result, fmt.Errorf("LLM stream error: %w", ctxErr)
		}
		result.StreamError = types.StreamEndedEarlyError
		return result, fmt.Errorf("LLM stream error: %s", result.StreamError)
	}
	return result, nil
}

// watchStreamStall cancels an LLM stream that stops producing output for
// stallTimeout. It deliberately does not bound total duration: a round that
// streams a large tool-call payload keeps producing for minutes and must be
// left alone. Returns the stall flag and a stop function the caller must defer.
func watchStreamStall(
	ctx context.Context,
	cancel context.CancelFunc,
	stallTimeout time.Duration,
	lastChunkAt *atomic.Int64,
) (*atomic.Bool, func()) {
	stalled := &atomic.Bool{}
	done := make(chan struct{})

	go func() {
		// Poll well inside the window so the detected gap stays close to the
		// configured timeout instead of rounding up to twice it.
		ticker := time.NewTicker(stallTimeout / 4)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-done:
				return
			case <-ticker.C:
				idle := time.Since(time.Unix(0, lastChunkAt.Load()))
				if idle < stallTimeout {
					continue
				}
				logger.Errorf(ctx,
					"[Agent][Stream] No output for %s (stall timeout %s); cancelling LLM stream",
					idle.Truncate(time.Second), stallTimeout)
				stalled.Store(true)
				synthesistiming.Observe(ctx, synthesistiming.StreamStalled)
				cancel()
				return
			}
		}
	}()

	var once sync.Once
	return stalled, func() { once.Do(func() { close(done) }) }
}

// streamGenerationDecision buffers the control response: neither its marker
// nor an unvalidated partial answer belongs in the user's answer stream.
func (e *AgentEngine) streamGenerationDecision(ctx context.Context, messages []chat.Message,
	tools []chat.Tool, sessionID string,
) (*types.ChatResponse, error) {
	parallel := true
	opts := &chat.ChatOptions{
		Temperature:         e.config.Temperature,
		MaxCompletionTokens: e.clampCompletionBudgetToContext(e.tokenEstimator.EstimateMessages(messages)),
		Tools:               tools, Thinking: e.config.Thinking,
		ReasoningEffort:   chat.SanitizeReasoningEffort(ctx, e.config.ReasoningEffort, "agent config"),
		ParallelToolCalls: &parallel, PromptCacheKey: sessionID,
		LegacyBuiltinThinkingDefault: e.config.LegacyBuiltinThinkingDefault,
	}
	result, err := e.streamLLMToEventBus(ctx, messages, opts, func(*types.StreamResponse, string) {})
	if err != nil {
		return nil, err
	}
	response := &types.ChatResponse{
		Content: agenttools.StripThinkBlocks(result.Content), ToolCalls: result.ToolCalls,
		FinishReason: result.FinishReason, ReasoningContent: result.ReasoningContent,
		ReasoningSignature: result.ReasoningSignature, ReasoningMetadata: result.ReasoningMetadata,
	}
	if result.Usage != nil {
		response.Usage = *result.Usage
	}
	return response, nil
}

// streamThinkingToEventBus streams the thinking process through EventBus
func (e *AgentEngine) streamThinkingToEventBus(
	ctx context.Context,
	messages []chat.Message,
	tools []chat.Tool,
	iteration int,
	sessionID string,
) (*types.ChatResponse, error) {
	budget := e.clampCompletionBudgetToContext(e.tokenEstimator.EstimateMessages(messages))
	logger.Debugf(ctx, "[Agent][Thinking] Iteration-%d: temp=%.2f, tools=%d, thinking=%v, max_tokens=%d",
		iteration+1, e.config.Temperature, len(tools), e.config.Thinking, budget)

	parallelToolCalls := true
	opts := &chat.ChatOptions{
		Temperature:         e.config.Temperature,
		MaxCompletionTokens: budget,
		Tools:               tools,
		Thinking:            e.config.Thinking,
		ReasoningEffort:     chat.SanitizeReasoningEffort(ctx, e.config.ReasoningEffort, "agent config"),
		ParallelToolCalls:   &parallelToolCalls,
		PromptCacheKey:      sessionID,
	}
	opts.LegacyBuiltinThinkingDefault = e.config.LegacyBuiltinThinkingDefault

	pendingToolCalls := make(map[string]bool)
	thinkingToolIDs := make(map[string]string) // tool_call_id -> event ID for thinking tool streams

	// Track which event types we emitted for diagnostics
	emittedEventTypes := make(map[string]int)

	// Generate IDs for this stream
	thinkingID := generateEventID("thinking")
	answerID := generateEventID("answer")

	// Routing state shared across chunk callbacks:
	//   - splitter separates inline <think>…</think> reasoning from answer text
	//     in the plain `content` channel (models that don't use reasoning_content).
	//   - thinkingOpen tracks whether the thought stream still needs a Done marker.
	//   - answerStreamed records that user-facing answer text was sent live to
	//     the final-answer area, so the natural-stop branch only emits Done.
	splitter := agenttools.NewThinkStreamSplitter()
	thinkingOpen := false
	answerStreamed := false

	emitThought := func(content string, done bool) {
		if content == "" && !done {
			return
		}
		emittedEventTypes["thought_chunk"]++
		_ = e.eventBus.Emit(ctx, event.Event{
			ID:        thinkingID,
			Type:      event.EventAgentThought,
			SessionID: sessionID,
			Data: event.AgentThoughtData{
				Content:   content,
				Iteration: iteration,
				Done:      done,
			},
		})
	}
	// closeThinking emits the thought Done marker once, used right before the
	// first answer chunk so the UI flips the thinking card to "completed"
	// instead of leaving it spinning while the answer streams.
	closeThinking := func() {
		if thinkingOpen {
			emitThought("", true)
			thinkingOpen = false
		}
	}
	var publishedAnswer strings.Builder
	var answerPublishErr error
	emitAnswerNow := func(content string, candidateAt time.Time) {
		if content == "" || answerPublishErr != nil || event.PublicationFailure(ctx) != nil {
			return
		}
		closeThinking()
		if event.PublicationFailure(ctx) != nil {
			return
		}
		emittedEventTypes["final_answer_chunk"]++
		answerPublishErr = e.eventBus.Emit(ctx, event.Event{
			ID:        answerID,
			Type:      event.EventAgentFinalAnswer,
			SessionID: sessionID,
			Data: event.AgentFinalAnswerData{
				Content: content,
				Done:    false,
			},
		})
		if answerPublishErr != nil || event.PublicationFailure(ctx) != nil {
			return
		}
		publishedAnswer.WriteString(content)
		answerStreamed = true
		if strings.TrimSpace(content) != "" {
			if window := answerwindow.FromContext(ctx); window != nil {
				if err := window.AuthorizedBody(candidateAt); err != nil {
					window.Reject(err)
				}
			}
		}
	}
	emitAnswer := emitAnswerNow
	var ordinary *ordinaryAnswerCoalescer
	var ordinaryWait *synthesisStreamWait
	// Only an admitted ordinary answer window coalesces. Forced synthesis and
	// legacy/non-window streams retain their original publication contracts.
	if answerwindow.FromContext(ctx) != nil && event.HasPublicationCapture(ctx) {
		ordinary = newOrdinaryAnswerCoalescer(ctx, emitAnswerNow)
		defer ordinary.body.discard()
		emitAnswer = ordinary.feed
		ordinaryWait = ordinary.wait()
	}

	var answerGuard streamAnswerGuard
	// Admit leading whitespace only alongside visible text from this Feed.
	// The bounded writer may split an admitted indent into whitespace frames.
	emitFeedAnswers := func(parts []agenttools.ThinkAnswerSource) {
		if !answerStreamed {
			visible := false
			for _, part := range parts {
				if strings.TrimSpace(part.Content) != "" {
					visible = true
					break
				}
			}
			if !visible {
				return
			}
		}
		var prefix strings.Builder
		started := false
		var lastAt time.Time
		for _, part := range parts {
			lastAt = part.At
			if !started && strings.TrimSpace(part.Content) == "" {
				prefix.WriteString(part.Content)
				continue
			}
			if !started {
				// Whitespace has no renewal candidate of its own. Its first
				// real word keeps that word's exact source timestamp.
				part.Content = prefix.String() + part.Content
				started = true
			}
			emitAnswer(part.Content, part.At)
		}
		if !started && prefix.Len() > 0 {
			emitAnswer(prefix.String(), lastAt)
		}
	}
	var sourceCandidateAt time.Time
	emitChunk := func(chunk *types.StreamResponse, _ string) {
		if ordinary != nil {
			if ordinary.body.err != nil {
				return
			}
			bodyFrame := chunk.ResponseType == types.ResponseTypeAnswer || chunk.ResponseType == ""
			if ordinary.body.rejected && bodyFrame {
				return
			}
			boundary := chunk.ResponseType != types.ResponseTypeAnswer && chunk.ResponseType != ""
			if boundary || len(chunk.ToolCalls) > 0 {
				if !ordinary.boundary() {
					return
				}
			}
		}
		if chunk.ResponseType == types.ResponseTypeToolCall && chunk.Data != nil {
			toolCallID, _ := chunk.Data["tool_call_id"].(string)
			toolName, _ := chunk.Data["tool_name"].(string)
			args, _ := chunk.Data["arguments"].(map[string]any)

			if toolCallID != "" && toolName != "" && !pendingToolCalls[toolCallID] {
				pendingToolCalls[toolCallID] = true
				emittedEventTypes["tool_call_pending"]++
				_ = e.eventBus.Emit(ctx, event.Event{
					ID:        fmt.Sprintf("%s-tool-call-pending", toolCallID),
					Type:      event.EventAgentToolCall,
					SessionID: sessionID,
					Data: event.AgentToolCallData{
						ToolCallID: toolCallID,
						ToolName:   toolName,
						Arguments:  args,
						Iteration:  iteration,
					},
				})
			} else if toolCallID != "" && pendingToolCalls[toolCallID] && args != nil {
				emittedEventTypes["tool_call_progress"]++
				_ = e.eventBus.Emit(ctx, event.Event{
					ID:        fmt.Sprintf("%s-tool-call-progress", toolCallID),
					Type:      event.EventAgentToolCall,
					SessionID: sessionID,
					Data: event.AgentToolCallData{
						ToolCallID: toolCallID,
						ToolName:   toolName,
						Arguments:  args,
						Iteration:  iteration,
					},
				})
			}
		}

		// Handle thinking tool's streaming thought content
		if chunk.ResponseType == types.ResponseTypeThinking && chunk.Data != nil {
			if source, _ := chunk.Data["source"].(string); source == "thinking_tool" {
				toolCallID, _ := chunk.Data["tool_call_id"].(string)
				eventID, exists := thinkingToolIDs[toolCallID]
				if !exists {
					eventID = generateEventID("thinking-tool")
					thinkingToolIDs[toolCallID] = eventID
				}
				emittedEventTypes["thinking_tool_chunk"]++
				_ = e.eventBus.Emit(ctx, event.Event{
					ID:        eventID,
					Type:      event.EventAgentThought,
					SessionID: sessionID,
					Data: event.AgentThoughtData{
						Content:   chunk.Content,
						Iteration: iteration,
						Done:      false,
					},
				})
				return
			}
		}

		// reasoning_content (separate thinking channel, e.g. DeepSeek V4) →
		// thought area. Forward the Done marker the provider sends when it
		// transitions from reasoning to answer.
		if chunk.ResponseType == types.ResponseTypeThinking {
			if chunk.Content != "" {
				thinkingOpen = true
				emitThought(chunk.Content, false)
			} else if chunk.Done && thinkingOpen {
				closeThinking()
			}
			return
		}

		// Plain content channel. Streamed live to the answer area
		// (optimistically rendered as the final answer). If the round turns
		// out to call tools, this was a preamble; the subsequent tool-call
		// events let the UI retract it from the answer area and relocate it
		// into the steps. Split out any inline <think> reasoning so it goes
		// to the thought area instead.
		var thinkPart, tailThought string
		var answerParts, tailAnswers []agenttools.ThinkAnswerSource
		candidateAt := sourceCandidateAt
		if candidateAt.IsZero() {
			candidateAt = time.Now()
		}
		if chunk.Content != "" {
			thinkPart, answerParts = splitter.FeedWithSource(chunk.Content, candidateAt)
		}
		if chunk.Done {
			tailThought, tailAnswers = splitter.FlushWithSource()
		}

		if thinkPart != "" {
			if ordinary != nil && !ordinary.boundary() {
				return
			}
			thinkingOpen = true
			emitThought(thinkPart, false)
		}
		emitFeedAnswers(answerGuard.feed(answerParts))
		if chunk.Done {
			if tailThought != "" {
				if ordinary != nil && !ordinary.boundary() {
					return
				}
				thinkingOpen = true
				emitThought(tailThought, false)
			}
			emitFeedAnswers(answerGuard.feed(tailAnswers))
			closeThinking()
		}
	}
	if ordinary != nil {
		display := &ordinaryDisplayOrigins{decoder: e.modelContext.OriginStreamDecoder()}
		defer display.discard()
		display.emit = func(chunk *types.StreamResponse, at time.Time) error {
			sourceCandidateAt = at
			emitChunk(chunk, "")
			sourceCandidateAt = time.Time{}
			if ordinary.body.err != nil {
				return ordinary.body.err
			}
			return ordinary.check()
		}
		ordinaryWait.originDecoder = display.decoder
		ordinaryWait.originFail = ordinary.fail
		ordinaryWait.originEmit = func(chunk *types.StreamResponse, spans []modelcontext.OriginSpan,
			origin uint64, at time.Time,
		) error {
			if ordinary.body.rejected {
				return nil // Abort discards undecided body and deferred displays, never replays them.
			}
			err := display.push(chunk, spans, origin, at)
			ordinary.fail(err)
			return err
		}
		abort := ordinaryWait.abort
		ordinaryWait.abort = func() { abort(); display.discard() }
	}
	llmResult, err := e.streamLLMToEventBusWithWait(ctx, messages, opts, emitChunk, ordinaryWait)
	if ordinary != nil && ordinary.body.err != nil {
		return nil, ordinary.body.err
	}
	if err != nil {
		logger.Errorf(ctx, "[Agent][Thinking] Iteration-%d failed: %v", iteration+1, err)
		return nil, err
	}
	// EOF is not completion. Drain only after the original terminal/usage and
	// error checks accepted the whole stream; all other exits discard the tail.
	// A provider Done can be invalidated by later content, so it is too early
	// to release the guard's ambiguous suffix in the frame callback.
	emitFeedAnswers(answerGuard.finish())
	if ordinary != nil {
		if err := ordinary.body.flush(); err != nil {
			return nil, err
		}
	}

	if answerPublishErr != nil {
		return nil, answerPublishErr
	}

	// Emit diagnostics: helps identify when answer content went to "thought" vs "final_answer" events
	logger.Infof(ctx, "[Agent][Thinking] Iteration-%d completed: content=%d chars, tool_calls=%d, emitted_events=%v",
		iteration+1, len(llmResult.Content), len(llmResult.ToolCalls), emittedEventTypes)

	fullContent := terminalAnswerText(publishedAnswer.String(), answerStreamed)

	// Use actual finish_reason from LLM stream instead of hardcoding "stop".
	// Fallback to "stop" when the stream did not report a finish_reason
	// (e.g., certain Ollama models or providers that omit the field).
	finishReason := llmResult.FinishReason
	if finishReason == "" {
		finishReason = "stop"
	}

	resp := &types.ChatResponse{
		Content:            fullContent,
		ReasoningContent:   llmResult.ReasoningContent,
		ReasoningSignature: llmResult.ReasoningSignature,
		ReasoningMetadata:  llmResult.ReasoningMetadata,
		ToolCalls:          llmResult.ToolCalls,
		FinishReason:       finishReason,
		AnswerStreamed:     answerStreamed,
	}
	if answerStreamed {
		resp.AnswerEventID = answerID
	}
	if llmResult.Usage != nil {
		resp.Usage = *llmResult.Usage
	}
	return resp, nil
}

// callLLMWithRetry logs messages, sanitizes them, calls the LLM with retry on transient errors,
// and handles graceful degradation when prior tool results exist.
// Returns nil response (with state.IsComplete=true) when graceful degradation succeeds.
// Returns a non-nil error only when the call fails irrecoverably.
// callLLMWithRetry runs one ReAct round's LLM call with retry and graceful
// degradation. messagesPtr is a pointer because an overflow recovery compacts
// the history in place: the caller has to keep the compacted list, or the next
// round rebuilds the request that was just rejected.
func (e *AgentEngine) callLLMWithRetry(
	ctx context.Context, messagesPtr *[]chat.Message, tools []chat.Tool,
	state *types.AgentState, query string, iteration int, sessionID string,
) (*types.ChatResponse, error) {
	round := iteration + 1
	messages := *messagesPtr

	// Log message summary; only detail the tail messages to avoid repeating what prior rounds already logged
	const maxDetailMsgs = 4
	logger.Infof(ctx, "[Agent][Round-%d] Calling LLM: %d messages, %d tools",
		round, len(messages), len(tools))
	startIdx := 0
	if len(messages) > maxDetailMsgs {
		startIdx = len(messages) - maxDetailMsgs
		logger.Debugf(ctx, "[Agent][Round-%d] (skipping msg[0..%d], already logged in prior rounds)",
			round, startIdx-1)
	}
	for i := startIdx; i < len(messages); i++ {
		msg := messages[i]
		if msg.Role == "tool" {
			logger.Debugf(ctx, "[Agent][Round-%d] msg[%d]: role=tool, name=%s, len=%d",
				round, i, msg.Name, len(msg.Content))
		} else if len(msg.ToolCalls) > 0 {
			tcNames := make([]string, len(msg.ToolCalls))
			for j, tc := range msg.ToolCalls {
				tcNames[j] = tc.Function.Name
			}
			logger.Debugf(ctx, "[Agent][Round-%d] msg[%d]: role=%s, len=%d, tool_calls=%v",
				round, i, msg.Role, len(msg.Content), tcNames)
		} else {
			preview := msg.Content
			if len(preview) > 100 {
				preview = preview[:100] + "..."
			}
			logger.Debugf(ctx, "[Agent][Round-%d] msg[%d]: role=%s, len=%d, content=%s",
				round, i, msg.Role, len(msg.Content), preview)
		}
	}
	common.PipelineInfo(ctx, "Agent", "think_start", map[string]interface{}{
		"iteration": iteration,
		"round":     round,
		"tool_cnt":  len(tools),
	})

	// Sanitize messages before sending to LLM (fix consecutive roles, orphaned tool results)
	messages = agenttools.SanitizeMessages(messages)

	response, err := e.streamThinkingToEventBus(ctx, messages, tools, iteration, sessionID)
	if event.IsPublicationFailure(err) && !event.IsUncommittedPhaseDeadline(err) {
		return nil, err
	}
	if window := answerwindow.FromContext(ctx); window != nil {
		if err != nil && window.NoFurtherRequests() {
			return response, err // Preserve a failure already observed on this stream.
		}
		if err != nil && !window.NoFurtherRequests() {
			window.Withdraw() // A failed physical stream cannot qualify a later retry.
		}
		failure := window.Check()
		if window.NoFurtherRequests() {
			if failure != nil {
				return nil, failure
			}
			return response, err
		}
	}

	// A rejected-for-size request is neither transient nor fatal, and reading
	// it as either is wrong in a specific way: retried unchanged it fails
	// identically every time, and surfaced as an error it ends a turn that a
	// compaction would have rescued. It gets its own one-shot recovery.
	if err != nil && !e.overflowRecovered && compaction.IsOverflowError(err) {
		e.overflowRecovered = true
		logger.Warnf(ctx, "[Agent][Round-%d] Provider rejected the request as too large; "+
			"compacting and retrying once: %v", round, err)
		// The engine's copy stays unsanitized. Sanitizing merges consecutive
		// same-role messages, and the summary is a `user` message that can end
		// up adjacent to a real one — merging them folds live conversation
		// into the summary envelope, where the next compaction cannot read it
		// back out. The provider gets the sanitized view; the engine keeps the
		// structured one.
		compacted := e.forceCompaction(ctx, messages, round)
		*messagesPtr = compacted
		messages = agenttools.SanitizeMessages(compacted)
		e.lastSentMsgCount = len(compacted)
		response, err = e.streamThinkingToEventBus(ctx, messages, tools, iteration, sessionID)
	}

	// Evidence alone does not disable recovery from a transient 429/503.
	// Only a measured stall or insufficient remaining budget favors synthesis.
	if event.IsPublicationFailure(err) && !event.IsUncommittedPhaseDeadline(err) {
		return nil, err
	}
	if err != nil && isTransientError(err) {
		// Retry transient errors (timeout, rate limit, server errors) up to maxLLMRetries times
		for retry := 1; retry <= maxLLMRetries; retry++ {
			retryDelay := llmRetryDelay(err, retry)
			if e.evidenceNeedsSynthesis(ctx, err, retryDelay) {
				break
			}
			logger.Warnf(ctx, "[Agent][Round-%d] LLM transient error (attempt %d/%d), retrying in %v: %v",
				round, retry, maxLLMRetries, retryDelay, err)
			// A stop pressed during the backoff ends the turn now rather than
			// after the delay and one more doomed request.
			select {
			case <-ctx.Done():
			case <-time.After(retryDelay):
			}
			if ctx.Err() != nil {
				break
			}

			response, err = e.streamThinkingToEventBus(ctx, messages, tools, iteration, sessionID)
			if err == nil || !isTransientError(err) {
				break
			}
		}
	}
	if err != nil {
		logger.Errorf(ctx, "[Agent][Round-%d] LLM call failed: %v", round, err)
		common.PipelineError(ctx, "Agent", "think_failed", map[string]interface{}{
			"iteration": iteration,
			"error":     err.Error(),
		})

		// Graceful degradation: if we have tool results from previous rounds,
		// try to synthesize a final answer from them instead of losing everything.
		if totalTC := countTotalToolCalls(state.RoundSteps); totalTC > 0 {
			logger.Warnf(ctx, "[Agent] LLM failed but have %d steps with %d tool calls — "+
				"attempting final answer synthesis from existing results",
				len(state.RoundSteps), totalTC)
			common.PipelineWarn(ctx, "Agent", "llm_failed_synthesizing", map[string]interface{}{
				"steps":      len(state.RoundSteps),
				"tool_calls": totalTC,
			})
			if synthErr := e.streamFinalAnswerToEventBus(ctx, query, state, sessionID, messages); synthErr != nil {
				logger.Errorf(ctx, "[Agent] Final answer synthesis also failed: %v", synthErr)
				return nil, fmt.Errorf("final synthesis failed after LLM error (%v): %w", err, synthErr)
			}
			return nil, nil // graceful degradation succeeded
		}

		return nil, fmt.Errorf("LLM call failed: %w", err)
	}

	common.PipelineInfo(ctx, "Agent", "think_result", map[string]interface{}{
		"iteration":     iteration,
		"finish_reason": response.FinishReason,
		"tool_calls":    len(response.ToolCalls),
		"content_len":   len(response.Content),
	})

	// Log LLM response summary
	if len(response.ToolCalls) > 0 {
		tcNames := make([]string, len(response.ToolCalls))
		for i, tc := range response.ToolCalls {
			tcNames[i] = tc.Function.Name
		}
		logger.Infof(ctx, "[Agent][Round-%d] LLM responded: finish=%s, content=%d chars, tools=%v",
			round, response.FinishReason, len(response.Content), tcNames)
	} else {
		logger.Infof(ctx, "[Agent][Round-%d] LLM responded: finish=%s, content=%d chars, tool_calls=0",
			round, response.FinishReason, len(response.Content))
		// Early signal for natural-stop path: this round will be analyzed as a
		// likely final answer (no tool call branch).
		if isNaturalStopFinishReason(response.FinishReason) {
			logger.Infof(ctx, "[Agent][Round-%d] Natural-stop candidate detected (finish=%s, tool_calls=0, content=%d chars)",
				round, response.FinishReason, len(response.Content))
		}
	}
	if response.Content != "" {
		preview := response.Content
		if len(preview) > 300 {
			preview = preview[:300] + "..."
		}
		logger.Debugf(ctx, "[Agent][Round-%d] LLM content preview:\n%s", round, preview)
	}

	return response, nil
}

// reportModelContextLeaks logs any durable identifier that survived encoding.
// Each line names the producing role or tool so the leak can be fixed at its
// source; see modelcontext/leaks.go.
func reportModelContextLeaks(
	ctx context.Context, scope string, registry *modelcontext.Registry, messages []chat.Message,
) {
	leaks := registry.LeakedIdentifiers(messages)
	if len(leaks) == 0 {
		return
	}
	logger.Warnf(ctx, "[%s][ModelContext] %d message field(s) carry raw identifiers after encoding: %s",
		scope, len(leaks), modelcontext.SummarizeLeaks(leaks))
}

// Keep the original transient retry policy unless an authorized evidence turn
// has actually stalled, or backoff would consume its retrieval/synthesis budget.
func (e *AgentEngine) evidenceNeedsSynthesis(ctx context.Context, err error, delay time.Duration) bool {
	turn := executionFromContext(ctx)
	if turn == nil || turn.retrieval == nil || !turn.retrieval.active() ||
		turn.retrieval.seenCount == 0 || turn.retrieval.accessDenied != nil {
		return false
	}
	if errors.Is(err, errLLMStreamStalled) {
		return true
	}
	p := turn.retrieval
	afterBackoff := e.currentTime().Add(delay)
	return !p.retrievalDeadline().After(afterBackoff) ||
		!p.overallDeadline().After(afterBackoff.Add(p.budgets.resolved().synthesis))
}
