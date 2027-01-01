package agent

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Tencent/WeKnora/internal/agent/compaction"
	"github.com/Tencent/WeKnora/internal/agent/skills"
	agenttoken "github.com/Tencent/WeKnora/internal/agent/token"
	agenttools "github.com/Tencent/WeKnora/internal/agent/tools"
	"github.com/Tencent/WeKnora/internal/answerwindow"
	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/common"
	appconfig "github.com/Tencent/WeKnora/internal/config"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/modelcontext"
	"github.com/Tencent/WeKnora/internal/models/api"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/sandbox"
	"github.com/Tencent/WeKnora/internal/synthesistiming"
	"github.com/Tencent/WeKnora/internal/tracing/langfuse"
	"github.com/Tencent/WeKnora/internal/types"
)

// langfuseQueryPreview caps the query length we ship as the agent.execute
// span input — long quoted-context queries can be many KB of prose.
const langfuseQueryPreview = 2000

// AgentEngine is the core engine for running ReAct agents.
//
// History persistence note: the engine is stateless across turns. Conversation
// history is rebuilt from the DB once per turn by the caller
// (see service.LoadAgentHistory) and passed into Execute as llmContext. The
// engine therefore does not maintain its own cache, system-prompt store, or
// cross-turn buffer.
type AgentEngine struct {
	config               *types.AgentConfig
	toolRegistry         *agenttools.ToolRegistry
	chatModel            chat.Chat
	eventBus             *event.EventBus
	knowledgeBasesInfo   []*KnowledgeBaseInfo    // Detailed knowledge base information for prompt
	selectedDocs         []*SelectedDocumentInfo // User-selected documents (via @ mention)
	pinnedMCPServices    []*PinnedMCPServiceInfo // User @mentioned MCP services for this turn
	pinnedSkills         []*PinnedSkillInfo      // User @mentioned skills for this turn
	questionOrigin       *QuestionOriginInfo     // Source of a picked suggested question, if any
	sessionID            string                  // Session ID for logging and event emission
	systemPromptTemplate string                  // System prompt template (optional, uses default if empty)
	memoryPrompt         string                  // Long-term memory envelope appended to the system prompt
	skillsManager        *skills.Manager         // Skills manager for Progressive Disclosure (optional)
	appConfig            *appconfig.Config       // Application config for prompt template resolution (optional)
	imageDescriber       ImageDescriberFunc      // VLM function for describing images in tool results (optional)
	tokenEstimator       *agenttoken.Estimator   // Token estimator for context window management, calibrated
	rawEstimator         *agenttoken.Estimator   // Same tokenizer at scale 1, for measuring the calibration
	compactor            *compaction.Compactor   // Summarizes older history to fit the context window (nil = disabled)
	lastUsage            types.TokenUsage        // Token usage from the most recent LLM call
	lastSentMsgCount     int                     // Number of messages sent in the most recent LLM call
	// overflowRecovered records that this turn already spent its one
	// compact-and-retry on a context overflow. A second attempt would mean
	// history size was never the problem, and looping on it burns the round
	// budget without changing anything.
	overflowRecovered bool
	// compactionExhaustedAt is the message count at which compaction last
	// reported it could free nothing. Below that count the answer has not
	// changed, so there is no reason to spend another summarization call.
	compactionExhaustedAt int
	// checkpointSink, when set, persists compactions that end on a stored
	// turn so later turns start from them. Nil keeps compaction turn-local.
	checkpointSink types.ContextCheckpointSink
	// calibration learns the provider's tokens per estimated token from
	// consecutive requests (see calibrateEstimator).
	calibration tokenCalibration
	// contextRewrites counts compactions and tool-result trims. Either one
	// changes messages an earlier request already sent, so the next request
	// cannot be compared with that one for calibration.
	contextRewrites int
	modelContext    *modelcontext.Registry // single request-local boundary for every model handle
	// steerSink, when set, lets users append messages into the running turn.
	// Drained at every round boundary; nil disables mid-run injection.
	steerSink         types.SteerSink
	allowSteerOverrun bool // one extra ReAct round after a loop-end inject past MaxIterations
	steerOverruns     int  // how many times this turn has already used the extra round
	mcpUsageRecorder  func(context.Context, types.MCPUsageRecordRequest) error
	workspaceLayout   sandbox.WorkspaceLayout

	// now returns the time used for retrieval budget decisions. Tests replace
	// it with a virtual clock; nil uses the wall clock.
	now func() time.Time
	// retrievalBudgets overrides the bounded retrieval defaults in tests.
	// Zero values resolve to the production 180s/60s/240s limits.
	retrievalBudgets retrievalBudgets
}

func (e *AgentEngine) currentTime() time.Time {
	if e != nil && e.now != nil {
		return e.now()
	}
	return time.Now()
}

// SetMCPUsageRecorder installs a best-effort hook at the logical Agent -> MCP
// invocation boundary. Internal transport/OAuth retries remain one event.
func (e *AgentEngine) SetMCPUsageRecorder(recorder func(context.Context, types.MCPUsageRecordRequest) error) {
	e.mcpUsageRecorder = recorder
}

// maxSteerOverruns caps loop-end injects past MaxIterations. One extra round
// lets a last-moment nudge revise the answer; further injects stay queued for
// a follow-up turn instead of stretching the same run indefinitely.
const maxSteerOverruns = 1

// ImageDescriberFunc generates a text description of an image.
// Signature matches vlm.VLM.Predict so it can be injected without importing the vlm package.
type ImageDescriberFunc func(ctx context.Context, imgBytes []byte, prompt string) (string, error)

// NewAgentEngine creates a new agent engine
func NewAgentEngine(
	config *types.AgentConfig,
	chatModel chat.Chat,
	toolRegistry *agenttools.ToolRegistry,
	eventBus *event.EventBus,
	knowledgeBasesInfo []*KnowledgeBaseInfo,
	selectedDocs []*SelectedDocumentInfo,
	sessionID string,
	systemPromptTemplate string,
) *AgentEngine {
	if eventBus == nil {
		eventBus = event.NewEventBus()
	}
	tokenEst, err := agenttoken.NewEstimator()
	if err != nil {
		return nil
	}
	// The previous turn's measured scale, so this turn's first compaction
	// check is calibrated before it has a provider count of its own.
	tokenEst.SetScale(config.ContextTokenScale)
	engine := &AgentEngine{
		config:               config,
		toolRegistry:         toolRegistry,
		chatModel:            chatModel,
		eventBus:             eventBus,
		knowledgeBasesInfo:   knowledgeBasesInfo,
		selectedDocs:         selectedDocs,
		sessionID:            sessionID,
		systemPromptTemplate: systemPromptTemplate,
		tokenEstimator:       tokenEst,
		rawEstimator:         tokenEst.Unscaled(),
		modelContext:         modelcontext.NewRegistry(config.CitationsEnabled()),
	}

	engine.compactor = compaction.New(chatModel, tokenEst, compaction.Settings{
		Enabled:          true,
		MaxContextTokens: config.MaxContextTokens,
		ReserveTokens:    engine.contextReserveTokens(),
		KeepRecentTokens: config.CompactionKeepRecentTokens,
		MaxSummaryTokens: engine.getCompletionTokenBudget(),
		StallTimeout:     engine.getLLMStallTimeout(),
	})

	return engine
}

// SetQuestionOrigin records the knowledge source of a suggested question the
// user picked for this turn; nil clears it.
func (e *AgentEngine) SetQuestionOrigin(origin *QuestionOriginInfo) {
	e.questionOrigin = origin
}

// SetPinnedMentions sets per-turn @mention scope for MCP services and skills.
func (e *AgentEngine) SetPinnedMentions(mcpServices []*PinnedMCPServiceInfo, skills []*PinnedSkillInfo) {
	e.pinnedMCPServices = mcpServices
	e.pinnedSkills = skills
}

// SetWorkspaceLayout injects the session's real workspace into the system
// prompt. Host sessions must pass the user directory so the model does not
// keep listing /workspace.
func (e *AgentEngine) SetWorkspaceLayout(layout sandbox.WorkspaceLayout) {
	if e == nil {
		return
	}
	e.workspaceLayout = layout
}

func (e *AgentEngine) systemPromptOptions(ctx context.Context) *BuildSystemPromptOptions {
	opts := &BuildSystemPromptOptions{
		Language:         types.LanguageNameFromContext(ctx),
		Config:           e.appConfig,
		SkillInstallMode: e.config.SkillInstallMode(),
		MemoryPrompt:     e.memoryPrompt,
		ProtocolPrompt:   e.modelContext.ProtocolPrompt(),
		WorkspaceLayout:  e.workspaceLayout,
	}
	if e.skillsManager != nil && e.skillsManager.IsEnabled() {
		opts.SkillsMetadata = e.skillsManager.GetAllMetadata()
	}
	if e.toolRegistry != nil {
		opts.SelectedTools = e.toolRegistry.ListTools()
		if _, err := e.toolRegistry.GetTool("local_browser"); err == nil {
			metadata := make([]*skills.SkillMetadata, 0, len(opts.SkillsMetadata))
			for _, item := range opts.SkillsMetadata {
				if item != nil && item.Name != "browser" && item.Name != "browser-skill" {
					metadata = append(metadata, item)
				}
			}
			opts.SkillsMetadata = metadata
		}
		_, err := e.toolRegistry.GetTool(agenttools.ToolShellExec)
		opts.ShellExecEnabled = err == nil
	}
	return opts
}

func (e *AgentEngine) buildSystemPrompt(ctx context.Context) string {
	sections := BuildSystemPromptSections(
		e.knowledgeBasesInfo,
		e.config.WebSearchEnabled,
		e.systemPromptOptions(ctx),
		e.systemPromptTemplate,
	)
	for _, section := range sections {
		logger.Debugf(ctx, "[Agent][Prompt] section=%s bytes=%d", section.Name, len(section.Content))
	}
	return renderSystemPromptSections(sections)
}

// SetMemoryPrompt supplies the long-term memory envelope for this run. Empty
// input leaves the system prompt untouched.
func (e *AgentEngine) SetMemoryPrompt(prompt string) {
	e.memoryPrompt = prompt
}

// NewAgentEngineWithSkills creates a new agent engine with skills support
func NewAgentEngineWithSkills(
	config *types.AgentConfig,
	chatModel chat.Chat,
	toolRegistry *agenttools.ToolRegistry,
	eventBus *event.EventBus,
	knowledgeBasesInfo []*KnowledgeBaseInfo,
	selectedDocs []*SelectedDocumentInfo,
	sessionID string,
	systemPromptTemplate string,
	skillsManager *skills.Manager,
) *AgentEngine {
	engine := NewAgentEngine(
		config,
		chatModel,
		toolRegistry,
		eventBus,
		knowledgeBasesInfo,
		selectedDocs,
		sessionID,
		systemPromptTemplate,
	)
	engine.skillsManager = skillsManager
	return engine
}

// SetAppConfig sets the application config for prompt template resolution.
// This allows the engine to read default prompts from config/prompt_templates/ YAML files.
func (e *AgentEngine) SetAppConfig(cfg *appconfig.Config) {
	e.appConfig = cfg
}

// SetImageDescriber sets the VLM function for generating text descriptions of images
// in tool results. When set, MCP tool result images are automatically analyzed and
// their descriptions are appended to the tool message content.
// This follows the same pattern as Handler.analyzeImageAttachments() in the handler layer.
func (e *AgentEngine) SetImageDescriber(fn ImageDescriberFunc) {
	e.imageDescriber = fn
}

// SetSkillsManager sets the skills manager for the engine
func (e *AgentEngine) SetSkillsManager(manager *skills.Manager) {
	e.skillsManager = manager
}

// GetSkillsManager returns the skills manager
func (e *AgentEngine) GetSkillsManager() *skills.Manager {
	return e.skillsManager
}

// estimateCurrentTokens returns the best estimate of the current context token
// count:
//
//   - When API usage from a previous round is available, that number is the
//     baseline (the provider already billed tools + system + history) and only
//     the messages appended since then are BPE-estimated.
//   - Otherwise it is a pure message-size estimate. Tool schemas are NOT
//     added here. Adding 232 tool schemas (~105k) to a 12k conversation made
//     every round look over the 111k threshold even after a successful
//     compaction.
//
// The baseline already contains the assistant reply, as the `output` half of
// the round that produced it. So the delta must start *after* that reply.
func (e *AgentEngine) estimateCurrentTokens(messages []chat.Message) int {
	if baseline := contextTokensFromUsage(e.lastUsage); baseline > 0 &&
		e.lastSentMsgCount > 0 && e.lastSentMsgCount <= len(messages) {
		return baseline + e.tokenEstimator.EstimateMessages(messages[e.deltaStart(messages):])
	}
	return e.tokenEstimator.EstimateMessages(messages)
}

// deltaStart is the first message not already accounted for by e.lastUsage.
func (e *AgentEngine) deltaStart(messages []chat.Message) int {
	start := e.lastSentMsgCount
	// The reply to the previous request lands here. Its tokens are the usage's
	// completion half, so skip it — but only if it is really there, since a
	// failed round appends nothing.
	if start < len(messages) && messages[start].Role == "assistant" {
		start++
	}
	return start
}

// contextTokensFromUsage reduces a usage report to the size of the context it
// describes. Cache counters are not added in: WeKnora normalizes PromptTokens
// to the provider's full input count, with read/write/miss as descriptive
// subsets of it (see types.TokenUsage.SetPromptCacheUsage).
func contextTokensFromUsage(usage types.TokenUsage) int {
	if usage.TotalTokens > 0 {
		return usage.TotalTokens
	}
	return usage.PromptTokens + usage.CompletionTokens
}

// Execute executes the agent with conversation history and streaming output
// All events are emitted to EventBus and handled by subscribers (like Handler layer)
func (e *AgentEngine) Execute(
	ctx context.Context,
	sessionID, messageID, query string,
	llmContext []chat.Message,
	imageURLs ...[]string,
) (*types.AgentState, error) {
	logger.Infof(ctx, "[Agent] Starting execution: session=%s, message=%s, query_len=%d, context_msgs=%d",
		sessionID, messageID, len(query), len(llmContext))
	// Ensure tools are cleaned up after execution
	defer e.toolRegistry.Cleanup(ctx)

	common.PipelineInfo(ctx, "Agent", "execute_start", map[string]interface{}{
		"session_id":   sessionID,
		"message_id":   messageID,
		"query":        query,
		"context_msgs": len(llmContext),
	})

	// Open a top-level Langfuse span so the agent run — including every
	// round's LLM call and every tool execution — groups under a single
	// node in the Langfuse UI instead of being flat children of the HTTP
	// trace. No-op when Langfuse is disabled.
	imgCount := 0
	if len(imageURLs) > 0 {
		imgCount = len(imageURLs[0])
	}
	kbIDs := make([]string, 0, len(e.knowledgeBasesInfo))
	for _, kb := range e.knowledgeBasesInfo {
		if kb != nil {
			kbIDs = append(kbIDs, kb.ID)
		}
	}
	spanCtx, agentSpan := langfuse.GetManager().StartSpan(ctx, langfuse.SpanOptions{
		Name: "agent.execute",
		Input: map[string]interface{}{
			"query":        truncateRunes(query, langfuseQueryPreview),
			"query_len":    len(query),
			"context_msgs": len(llmContext),
			"image_count":  imgCount,
		},
		Metadata: map[string]interface{}{
			"session_id":          sessionID,
			"message_id":          messageID,
			"max_iterations":      e.config.MaxIterations,
			"parallel_tool_calls": e.config.ParallelToolCalls,
			"web_search":          e.config.WebSearchEnabled,
			"multi_turn":          e.config.MultiTurnEnabled,
			"knowledge_base_ids":  kbIDs,
			"allowed_tools":       e.config.AllowedTools,
		},
	})
	ctx = spanCtx

	// Initialize state
	state := &types.AgentState{
		RoundSteps:    []types.AgentStep{},
		KnowledgeRefs: []*types.SearchResult{},
		IsComplete:    false,
		CurrentRound:  0,
		// A turn that measures no scale of its own (no tool call, so no two
		// requests to compare) passes on the one it started from, so the
		// newest turn always carries the latest known scale and the loader
		// never has to look past its first page for one.
		TurnUsage: types.TokenUsage{ContextTokenScale: e.config.ContextTokenScale},
	}

	// Build system prompt using progressive RAG prompt
	// If skills are enabled, include skills metadata (Level 1 - Progressive Disclosure)
	systemPrompt := e.buildSystemPrompt(ctx)
	logger.Debugf(ctx, "[Agent] SystemPrompt: %d chars", len(systemPrompt))

	// Initialize messages with history
	var imgs []string
	if len(imageURLs) > 0 {
		imgs = imageURLs[0]
	}
	messages := e.buildMessagesWithLLMContext(systemPrompt, query, sessionID, llmContext, imgs)
	if e.toolRegistry != nil {
		e.toolRegistry.RememberMCPHistory(messages)
		e.toolRegistry.RefreshMCPTools(ctx)
	}

	// Get tool definitions for function calling
	tools := e.buildToolsForLLM()
	toolListStr := strings.Join(listToolNames(tools), ", ")
	logger.Infof(ctx, "[Agent] Ready: %d messages, %d tools [%s], mcp_catalog=%d chars, %d images",
		len(messages), len(tools), toolListStr, mcpCatalogDescriptionLen(tools), len(imgs))
	common.PipelineInfo(ctx, "Agent", "tools_ready", map[string]interface{}{
		"session_id": sessionID,
		"tool_count": len(tools),
		"tools":      toolListStr,
	})

	_, err := e.executeLoop(ctx, state, query, messages, tools, sessionID, messageID)
	if err != nil {
		logger.Errorf(ctx, "[Agent] Execution failed: %v", err)
		failure := types.CloneMessageExecutionTerminal(state.LifecycleFailure)
		if failure == nil {
			failure = classifyExecutionFailure(ctx, state, err)
			state.LifecycleFailure = failure
		}
		errorCode := failure.Code
		if errorCode == "" || errorCode == "unknown" {
			errorCode = ""
		}
		errorCtx := ctx
		if errors.Is(err, answerwindow.ErrPendingInput) && !isNonTimeoutAccessDenied(err) {
			errorCtx = event.WithPendingInputFailure(ctx)
		}
		if isNonTimeoutAccessDenied(err) && !event.IsPublicationFailure(err) {
			// Producer failures keep their own raw provenance; their public
			// Forbidden mapping alone cannot turn pending input into revocation.
			errorCtx = event.WithPendingInputDenial(errorCtx)
		}
		if emitErr := e.eventBus.Emit(errorCtx, event.Event{
			ID:        generateEventID("error"),
			Type:      event.EventError,
			SessionID: sessionID,
			Data: event.ErrorData{
				Error:          err.Error(),
				ErrorCode:      errorCode,
				Stage:          "agent_execution",
				SessionID:      sessionID,
				StopReason:     failure.StopReason,
				DeadlineOrigin: failure.DeadlineOrigin,
				TotalSteps:     failure.TotalSteps,
				ToolCalls:      failure.ToolCalls,
				DurationMs:     failure.DurationMs,
			},
		}); emitErr != nil {
			err = errors.Join(err, emitErr) // Never replace the original cause or lose a real denial.
		}
		finishAgentSpan(agentSpan, state, err)
		return nil, err
	}

	logger.Infof(ctx, "[Agent] Completed: %d rounds, %d steps, complete=%v",
		state.CurrentRound, len(state.RoundSteps), state.IsComplete)
	common.PipelineInfo(ctx, "Agent", "execute_complete", map[string]interface{}{
		"session_id": sessionID,
		"rounds":     state.CurrentRound,
		"steps":      len(state.RoundSteps),
		"complete":   state.IsComplete,
	})
	finishAgentSpan(agentSpan, state, nil)
	return state, nil
}

// finishAgentSpan records the final outcome of an agent execution onto the
// top-level Langfuse span. Extracted so the same payload is used for both
// success and error return paths in Execute().
func finishAgentSpan(span *langfuse.Span, state *types.AgentState, err error) {
	if span == nil {
		return
	}
	totalToolCalls := 0
	for _, step := range state.RoundSteps {
		totalToolCalls += len(step.ToolCalls)
	}
	output := map[string]interface{}{
		"rounds":           state.CurrentRound,
		"steps":            len(state.RoundSteps),
		"tool_calls":       totalToolCalls,
		"complete":         state.IsComplete,
		"final_answer_len": len(state.FinalAnswer),
		"final_answer":     truncateRunes(state.FinalAnswer, langfuseQueryPreview),
	}
	span.Finish(output, map[string]interface{}{
		"rounds":     state.CurrentRound,
		"steps":      len(state.RoundSteps),
		"tool_calls": totalToolCalls,
		"complete":   state.IsComplete,
	}, err)
}

// truncateRunes caps s to n runes and appends "…" when truncated. Identical
// in spirit to the helper in act.go, but kept locally so both files stay
// independent and the truncation budget can diverge if needed.
func truncateRunes(s string, n int) string {
	if n <= 0 || s == "" {
		return s
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// withinIterationBudget reports whether another ReAct round is allowed.
// A negative MaxIterations is unlimited: the loop still stops on a natural
// finish, user cancel, empty-response retries, or a repeated-content stall.
func (e *AgentEngine) withinIterationBudget(round int) bool {
	if e.config == nil {
		return false
	}
	if e.config.UnlimitedIterations() {
		return true
	}
	return round < e.config.MaxIterations
}

// loopGuards is the per-turn state the ReAct loop uses to notice it is not
// making progress. All three counters exist because a model can keep the loop
// spinning without ever finishing: empty answers, the same answer repeated,
// and rounds cut off at the completion-token cap.
type loopGuards struct {
	retrieval   retrievalProgress
	roundBudget retrievalRoundBudget
	// emptyRetries counts nudges sent after a stop with no content.
	emptyRetries int
	// consecutiveSameContent counts plain rounds that repeated the previous
	// plain round verbatim, an identical lack of content included.
	consecutiveSameContent int
	// sawPlainRound records whether lastResponseContent holds a real
	// observation yet, so the first plain round of a turn is never counted as
	// a repeat of the zero value.
	sawPlainRound       bool
	lastResponseContent string
	// consecutiveLength counts rounds in a row that the provider cut off at
	// the completion-token cap.
	consecutiveLength int
}

// closeAnswerStream emits the Done:true marker for an answer that is actually
// finishing. Loop-end inject skips this so the client does not drop isReplying
// while the engine continues. truncated rides along on the marker because an
// answer streamed live only finds out about the completion cap at the close.
func (e *AgentEngine) closeAnswerStream(ctx context.Context, sessionID, answerID string, truncated bool) {
	_ = e.closeAnswerStreamChecked(ctx, sessionID, answerID, truncated)
}

func (e *AgentEngine) closeAnswerStreamChecked(ctx context.Context,
	sessionID, answerID string, truncated bool,
) error {
	if e.eventBus == nil || answerID == "" {
		return nil
	}
	err := e.eventBus.Emit(ctx, event.Event{
		ID:        answerID,
		Type:      event.EventAgentFinalAnswer,
		SessionID: sessionID,
		Data: event.AgentFinalAnswerData{
			Content:   "",
			Done:      true,
			Truncated: truncated,
		},
	})
	if failure := event.PublicationFailure(ctx); failure != nil {
		return failure
	}
	return err
}

// finishStalledTurn ends a turn that a guard stopped rather than the model.
// Whatever text the last round produced stands as the answer; when the round
// produced none, a fallback says why instead of completing with an empty
// message. The answer stream is closed here because no natural-stop path will
// reach it once the loop breaks.
func (e *AgentEngine) finishStalledTurn(
	ctx context.Context,
	state *types.AgentState,
	sessionID string,
	response *types.ChatResponse,
	truncated bool,
) error {
	parentErr := func() error {
		if turn := executionFromContext(ctx); turn != nil {
			return turn.parentErr()
		}
		return ctx.Err()
	}
	if err := parentErr(); err != nil {
		return err
	}
	// Text that arrived alongside tool calls is a preamble — "let me look that
	// up" — from a round that meant to keep working. Presenting it as the final
	// answer would show an opening line and call the turn finished, so the
	// fallback speaks for it instead.
	answer := response.Content
	if len(response.ToolCalls) > 0 {
		answer = ""
	}
	answerID := ""
	if response.AnswerStreamed && answer != "" {
		answerID = response.AnswerEventID
	}
	if strings.TrimSpace(answer) == "" {
		answer = stalledAnswerFallback
		if truncated {
			answer = truncatedAnswerFallback
		}
		answerID = ""
	}
	// No answer stream reached the client for this text: the round never
	// streamed it, or it is the fallback just chosen. Emit it once so the turn
	// does not end on a Done marker for content the client never saw.
	if answerID == "" && e.eventBus != nil {
		answerID = generateEventID("answer")
		_ = e.eventBus.Emit(ctx, event.Event{
			ID:        answerID,
			Type:      event.EventAgentFinalAnswer,
			SessionID: sessionID,
			Data: event.AgentFinalAnswerData{
				Content:   answer,
				Done:      false,
				Truncated: truncated,
			},
		})
	}
	// A provisional-text subscriber may cancel the original request. Check
	// again before committing; a Done subscriber cancels after this point.
	if err := parentErr(); err != nil {
		return err
	}
	if err := e.commitAnswerReferences(ctx, state, answer, sessionID); err != nil {
		return err
	}
	state.FinalAnswer = answer
	state.IsComplete = true
	e.closeAnswerStream(event.AnswerCommitted(ctx), sessionID, answerID, truncated)
	return nil
}

func (e *AgentEngine) maxIterationsDisplay() string {
	if e.config != nil && e.config.UnlimitedIterations() {
		return "unlimited"
	}
	n := 0
	if e.config != nil {
		n = e.config.MaxIterations
	}
	return fmt.Sprintf("%d", n)
}

// turnExecution owns request authorization, forced-synthesis admission and
// physical-call usage for one executeLoop invocation. It is carried only by
// descendant contexts, never on the reusable engine or across requests.
type forcedSynthesisPhase uint8

const (
	synthesisIdle forcedSynthesisPhase = iota
	synthesisRunning
	synthesisFinished
)

type turnExecution struct {
	usage        *api.UsageBook
	parent       context.Context
	state        *types.AgentState
	retrieval    *retrievalProgress
	synthesis    forcedSynthesisPhase
	synthesisErr error
}

type turnExecutionKey struct{}

func executionFromContext(ctx context.Context) *turnExecution {
	turn, _ := ctx.Value(turnExecutionKey{}).(*turnExecution)
	return turn
}

func (t *turnExecution) parentErr() error {
	if t.parent != nil {
		return t.parent.Err()
	}
	return nil
}

var errSynthesisAlreadyAttempted = errors.New("forced synthesis was already attempted in this turn")

// admitSynthesis is the sole admission point for error recovery, retrieval
// boundaries and max_iterations. An attempt is consumed even when its stream
// fails: retrying a possibly billed synthesis is not a new budget phase.
func (t *turnExecution) admitSynthesis(
	ctx context.Context,
	now time.Time,
) (context.Context, context.CancelFunc, error) {
	if t.retrieval != nil && isNonTimeoutAccessDenied(t.retrieval.accessDenied) {
		return nil, nil, t.retrieval.accessDenied
	}
	if err := t.parentErr(); err != nil {
		return nil, nil, err
	}
	if t.synthesis != synthesisIdle {
		if t.synthesisErr != nil {
			return nil, nil, t.synthesisErr
		}
		return nil, nil, errSynthesisAlreadyAttempted
	}
	if t.retrieval != nil && t.retrieval.accessDenied != nil {
		return nil, nil, t.retrieval.accessDenied
	}
	t.synthesis = synthesisRunning
	if t.retrieval != nil && t.retrieval.active() {
		// Recover from the retrieval child, while retaining the original request's
		// cancellation and authorization. The one synthesis gets its own bounded
		// window, capped by the overall retrieval turn and original parent.
		root := context.WithValue(t.parent, turnExecutionKey{}, t)
		work, cancel, ok := t.retrieval.synthesisContext(root, now)
		if !ok {
			t.finishSynthesis(context.DeadlineExceeded)
			return nil, nil, context.DeadlineExceeded
		}
		t.retrieval.markSynthesisStarted()
		return work, cancel, nil
	}
	// Mixed/non-retrieval flows keep their existing caller/round deadline.
	if err := ctx.Err(); err != nil {
		t.finishSynthesis(err)
		return nil, nil, err
	}
	work, cancel := context.WithCancel(ctx)
	return work, cancel, nil
}

func (t *turnExecution) finishSynthesis(err error) {
	t.synthesis = synthesisFinished
	t.synthesisErr = err
	if t.retrieval != nil {
		t.retrieval.markFinished()
	}
}

// executeLoop runs one turn. All events use the given sessionID.
var errIncompleteAgentTurn = errors.New("agent turn ended without a validated answer")

func (e *AgentEngine) executeLoop(
	ctx context.Context,
	state *types.AgentState,
	query string,
	messages []chat.Message,
	tools []chat.Tool,
	sessionID string,
	messageID string,
) (retState *types.AgentState, retErr error) {
	ctx, flushOrdinaryReports := synthesistiming.DeferOrdinaryReports(ctx)
	defer flushOrdinaryReports() // Registered before completion: neither loop decisions nor subscribers wait for logs.
	startTime := time.Now()
	common.PipelineInfo(ctx, "Agent", "loop_start", map[string]interface{}{
		"max_iterations": e.config.MaxIterations,
	})

	guards := &loopGuards{retrieval: retrievalProgress{budgets: e.retrievalBudgets}}
	// Guarantee exactly-one EventAgentComplete emission on every exit path
	// (normal finish, ctx cancel observed at the loop head, or iteration error
	// bubbling up while ctx was cancelled). The emission triggers
	// agent_stream_handler.handleComplete, which is where state.RoundSteps
	// (thinking + tool_call history) gets written onto assistantMessage.AgentSteps
	// so it can be persisted by the caller's defer. Use WithoutCancel so a
	// cancelled ctx does not short-circuit the emit on the stop path.
	turn := &turnExecution{
		parent: ctx, state: state, retrieval: &guards.retrieval,
		usage: newExecutionUsage(ctx, sessionID, messageID, state.TurnUsage),
	}
	ctx = context.WithValue(ctx, turnExecutionKey{}, turn)
	completionEmitted := false
	emitCompletion := func() {
		if completionEmitted {
			return
		}
		completionEmitted = true
		turn.cutUsage() // sole authoritative cut before terminal classification/events
		if state != nil {
			if state.IsComplete {
				state.LifecycleFailure = nil
			} else if retErr != nil {
				state.LifecycleFailure = e.lifecycleFailure(ctx, state, guards, retErr, startTime)
			}
		}
		// If an early cancellation path returned before state was marked
		// complete, completion is still a failure terminal rather than success.
		if state != nil && !state.IsComplete && state.LifecycleFailure == nil {
			state.LifecycleFailure = e.lifecycleFailure(ctx, state, guards,
				errIncompleteAgentTurn, startTime)
		}
		e.emitCompletionEvent(context.WithoutCancel(ctx), state, sessionID, messageID, startTime)
	}
	defer emitCompletion()

	if deadline, ok := ctx.Deadline(); ok {
		guards.retrieval.parentDeadline = deadline
	}
	retrievalSynthesis := false
loop:
	for e.withinIterationBudget(state.CurrentRound) || e.allowSteerOverrun {
		if state.IsComplete {
			break loop
		}
		// Cancellation and a shorter parent deadline take priority over the
		// retrieval clock: never let a budget path turn a cancelled turn into
		// a successful one or start new work.
		if err := ctx.Err(); err != nil {
			logger.Warnf(ctx, "[Agent] Context cancelled at round %d: %v",
				state.CurrentRound+1, err)
			return state, err
		}
		if guards.retrieval.active() && guards.retrieval.exhausted(e.currentTime()) {
			retrievalSynthesis = true
			break loop
		}
		e.allowSteerOverrun = false

		// A slow startup, OAuth discovery or explicit refresh may have produced
		// new definitions since the previous response. Publish them only here,
		// after all previous tool calls have finished, and rebuild the wire list.
		if e.toolRegistry != nil {
			e.toolRegistry.RefreshMCPTools(ctx)
			tools = e.buildToolsForLLM()
		}
		if notice := guards.retrieval.takeNotice(); notice != "" {
			messages = append(messages, chat.Message{Role: "user", Content: notice})
		}

		// Each iteration runs inside an "agent.round.<N>" Langfuse span.
		// We execute the body in a closure so `defer span.Finish()` fires at
		// every exit path (break/continue/next) without having to sprinkle
		// manual finish calls throughout the many branches below.
		roundCtx := ctx
		cancelRound := func() {}
		if guards.retrieval.active() {
			roundCtx, cancelRound = context.WithDeadline(ctx, guards.retrieval.retrievalDeadline())
		}
		outcome, iterErr := e.runReActIteration(ctx, roundCtx, state, &messages, tools,
			sessionID, messageID, query, guards)
		budgetExpired := roundCtx.Err() == context.DeadlineExceeded && ctx.Err() == nil
		cancelRound()
		if state.IsComplete {
			break loop
		}
		if blocksAgentRecovery(iterErr) {
			return state, iterErr
		}
		if iterErr != nil && turn.synthesis != synthesisIdle {
			// An error-recovery synthesis already spent this turn's sole attempt.
			// Its failure must not be reinterpreted as permission for another one.
			if isNonTimeoutAccessDenied(iterErr) {
				return state, iterErr
			}
			if err := ctx.Err(); err != nil {
				return state, err
			}
			return state, iterErr
		}
		if iterErr != nil && (guards.retrieval.reserveDecisionDone || errors.Is(iterErr, errRetrievalRoundBudget)) {
			// A refused ordinary round or failed required-tool decision never
			// authorizes fallback over cached bodies, even if a provider ignored
			// its timer.
			return state, iterErr
		}
		if budgetExpired && guards.retrieval.active() {
			guards.retrieval.markStop(e.currentTime(), retrievalStopNone)
			retrievalSynthesis = true
			break loop
		}
		if iterErr != nil {
			return state, iterErr
		}
		if guards.retrieval.active() && guards.retrieval.exhausted(e.currentTime()) {
			retrievalSynthesis = true
			break loop
		}
		switch outcome {
		case iterOutcomeSynthesize:
			retrievalSynthesis = true
			break loop
		case iterOutcomeContinue:
			continue loop
		case iterOutcomeBreak:
			break loop
		case iterOutcomeNext:
			state.CurrentRound++
		}
	}

	if !state.IsComplete && ctx.Err() != nil {
		return state, ctx.Err()
	}

	if retrievalSynthesis && !state.IsComplete {
		reason := guards.retrieval.stopReason
		if reason == retrievalStopNone {
			reason = guards.retrieval.stopReasonAt(e.currentTime())
		}
		if err := e.synthesizeRetrievalAnswer(ctx, query, state, sessionID, messages, guards, reason); err != nil {
			return state, err
		}
	}

	// If loop finished without final answer, generate one — but skip this
	// when the context was cancelled (user pressed stop). In that case the
	// fallback LLM call would fail on the already-cancelled ctx and set
	// state.FinalAnswer to the generic "Sorry, I was unable to generate a
	// complete answer." message, which then leaks to the UI as the final
	// answer for a conversation the user deliberately stopped.
	if !state.IsComplete && ctx.Err() == nil {
		if guards.retrieval.active() {
			reason := guards.retrieval.stopReason
			if reason == retrievalStopNone {
				reason = retrievalStopMaxIterations
			}
			if err := e.synthesizeRetrievalAnswer(ctx, query, state, sessionID, messages, guards, reason); err != nil {
				return state, err
			}
		} else if err := e.handleMaxIterations(ctx, query, state, sessionID, messages); err != nil {
			return state, err
		}
	}

	return state, nil
}

var (
	errRetrievalSynthesisRequestedTools = errors.New("final answer synthesis requested tools")
	errRetrievalSynthesisEmpty          = errors.New("final answer synthesis returned no visible answer")
)

// synthesizeRetrievalAnswer performs the single bounded tool-free synthesis
// after retrieval stopped at a hard boundary. It derives its context from the
// still-valid parent (never from the cancelled retrieval context), holds only
// the existing verified transcript, and never dispatches a tool call.
func (e *AgentEngine) synthesizeRetrievalAnswer(
	ctx context.Context,
	query string,
	state *types.AgentState,
	sessionID string,
	messages []chat.Message,
	guards *loopGuards,
	reason retrievalStopReason,
) error {
	if state.IsComplete {
		return nil
	}
	if executionFromContext(ctx) == nil {
		ctx = context.WithValue(
			ctx,
			turnExecutionKey{},
			&turnExecution{
				parent:    ctx,
				state:     state,
				retrieval: &guards.retrieval,
			})
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := guards.retrieval.accessDenied; err != nil {
		// A revoked or incomplete source closure must fail closed rather than
		// let a budget fallback synthesize over cached text.
		return err
	}
	now := e.currentTime()
	guards.retrieval.markStop(now, reason)

	notice := retrievalSynthesisPrompt(reason)
	common.PipelineWarn(ctx, "Agent", "retrieval_synthesis_start", map[string]interface{}{
		"session_id": sessionID,
		"phase":      string(guards.retrieval.phase),
		"reason":     string(reason),
		"calls":      guards.retrieval.calls,
		"seen":       guards.retrieval.seenCount,
		"elapsed_ms": guards.retrieval.elapsed(now).Milliseconds(),
	})
	if err := e.streamFinalAnswerWithPrompt(ctx, query, state, sessionID, messages, notice); err != nil {
		if errors.Is(err, errRetrievalSynthesisRequestedTools) || errors.Is(err, errRetrievalSynthesisEmpty) {
			logger.Warnf(ctx, "[Agent][FinalAnswer] Bounded synthesis did not produce an answer: %v", err)
			return err
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return err
	}
	guards.retrieval.markFinished()
	common.PipelineInfo(ctx, "Agent", "retrieval_synthesis_done", map[string]interface{}{
		"session_id":    sessionID,
		"reason":        string(reason),
		"answer_len":    len(state.FinalAnswer),
		"elapsed_total": guards.retrieval.elapsed(e.currentTime()).Milliseconds(),
	})
	return nil
}

// retrievalSynthesisPrompt tells the tool-free synthesis what ended retrieval
// and keeps the instruction limited to already-obtained verified evidence.
func retrievalSynthesisPrompt(reason retrievalStopReason) string {
	stop := "Retrieval stopped at its resource boundary. "
	switch reason {
	case retrievalStopNoProgress:
		stop = "New retrieval stopped because recent calls repeated without new evidence. "
	case retrievalStopCallLimit:
		stop = "New retrieval stopped after reaching the retrieval tool-call limit. "
	case retrievalStopRetrievalDeadline:
		stop = "New retrieval stopped when the retrieval time window ended. "
	case retrievalStopOverallDeadline:
		stop = "New retrieval stopped when the turn time window ended. "
	case retrievalStopMaxIterations:
		stop = "New retrieval stopped at the agent iteration limit. "
	case retrievalStopGenerationReserve:
		stop = "The remaining turn budget is reserved for one final generation from the verified live transcript. "
	case retrievalStopAccessDenied:
		stop = "New retrieval stopped because a source authorization check denied access. "
	case retrievalStopCoverageTimeout:
		stop = "New retrieval stopped because the knowledge search time budget expired before coverage was complete. "
	}
	return "Tool execution has ended for this run. " + stop +
		"Respond to the current task, including the latest user corrections and source restrictions " +
		"in the conversation. Base claims only on the evidence actually obtained; distinguish completed " +
		"work from remaining work and state clearly what is incomplete or unverified. Cite the verified " +
		"sources. Use the user's requested language and format. Do not claim that an unperformed action " +
		"succeeded. Do not request more tools."
}

// iterOutcome directs executeLoop's control flow after one ReAct iteration.
// Using a sentinel (rather than bare return values from runReActIteration)
// keeps the loop's break/continue/next branches explicit in one place.
type iterOutcome int

const (
	// iterOutcomeNext advances state.CurrentRound and loops again.
	iterOutcomeNext iterOutcome = iota
	// iterOutcomeContinue re-runs the loop without advancing the round
	// counter. Used by the empty-content retry path.
	iterOutcomeContinue
	// iterOutcomeBreak exits the loop (final answer, stuck loop, or end).
	iterOutcomeBreak
	// iterOutcomeSynthesize preserves the remaining final generation window.
	iterOutcomeSynthesize
)

// generationReserveAllowsTools admits the ordinary knowledge-reading surface.
// An available external, planning or other workflow capability can still be a
// necessary next step even when every search returned complete body evidence.
// Its absence from previous tool calls does not prove that work is finished.
func (e *AgentEngine) generationReserveAllowsTools() bool {
	if e.toolRegistry == nil {
		return false
	}
	hasSearch := false
	// Inspect the advertised canonical definitions before model-context name
	// encoding; provider aliases must not change the workflow classification.
	for _, tool := range e.toolRegistry.GetModelFunctionDefinitions() {
		switch tool.Name {
		case agenttools.ToolSearchKnowledge:
			hasSearch = true
		case agenttools.ToolReadDocument, agenttools.ToolListDocuments, agenttools.ToolSearchConversations:
		default:
			return false
		}
	}
	return hasSearch
}

// A complete search body does not reveal whether another available tool is
// required. Spend at most one additional decision call on that question. Half
// the remaining retrieval window bounds decision plus followup execution;
// the other half and the distinct synthesis window remain available. No
// retries or error-recovery synthesis may turn a failed decision into success.
const generationDecisionPrompt = "Decide whether any further tool work is required by the current task. " +
	"If so, call the necessary tools now. Otherwise, only if the verified evidence independently " +
	"satisfies the task and no required step remains, respond exactly GENERATION_READY. " +
	"Do not answer the task or claim an unperformed action succeeded."

// A typed denial must survive both provider recovery and the outer deadline
// check, even when a retry or a failed publication also reports a timeout.
func blocksAgentRecovery(err error) bool {
	return isNonTimeoutAccessDenied(err) ||
		(event.IsPublicationFailure(err) && !event.IsUncommittedPhaseDeadline(err))
}

type retrievalDecisionFailure struct{ cause error }

func (e *retrievalDecisionFailure) Error() string { return e.cause.Error() }
func (e *retrievalDecisionFailure) Unwrap() error { return e.cause }

func (e *AgentEngine) generationReserveHasFollowupTools() bool {
	for _, tool := range e.toolRegistry.GetModelFunctionDefinitions() {
		if tool.Name != agenttools.ToolSearchKnowledge {
			return true
		}
	}
	return false
}

// runReActIteration executes one ReAct step: think → analyze → act → observe.
// Extracted from executeLoop so the whole iteration body can live inside a
// single `defer span.Finish()` scope — otherwise we'd need to sprinkle
// manual finish calls across every break/continue/return branch.
//
// The mutable loop state (messages and the no-progress guards) is shared
// across iterations so each round can see what the previous ones did.
func (e *AgentEngine) runReActIteration(
	parentCtx, roundCtx context.Context,
	state *types.AgentState,
	messagesPtr *[]chat.Message,
	tools []chat.Tool,
	sessionID, assistantMessageID, query string,
	guards *loopGuards,
) (outcome iterOutcome, retErr error) {
	roundStart := time.Now()
	round := state.CurrentRound + 1

	// Open the round-level Langfuse span. Any chat/tool calls made inside
	// this iteration will attach under it via ctx, giving the UI a clean
	// trace → agent.execute → agent.round.N → (chat + tools) structure.
	// roundCtx carries the retrieval stage deadline; parentCtx carries user
	// cancellation and any caller deadline and is what decides partial-step
	// cancellation below.
	ctx, roundSpan := langfuse.GetManager().StartSpan(roundCtx, langfuse.SpanOptions{
		Name: fmt.Sprintf("agent.round.%d", round),
		Input: map[string]interface{}{
			"round":          round,
			"message_count":  len(*messagesPtr),
			"max_iterations": e.config.MaxIterations,
		},
		Metadata: map[string]interface{}{
			"iteration":  state.CurrentRound,
			"round":      round,
			"session_id": sessionID,
		},
	})

	ctx = event.CapturePublications(event.PublicationParent(ctx, parentCtx))
	var (
		response      *types.ChatResponse
		toolCallCount int
	)
	defer func() {
		if roundSpan == nil {
			return
		}
		out := map[string]interface{}{
			"round":      round,
			"outcome":    outcome.String(),
			"tool_calls": toolCallCount,
		}
		if response != nil {
			out["has_tool_calls"] = len(response.ToolCalls) > 0
			out["finish_reason"] = response.FinishReason
			out["content_len"] = len(response.Content)
			if response.Usage.TotalTokens > 0 {
				out["prompt_tokens"] = response.Usage.PromptTokens
				out["completion_tokens"] = response.Usage.CompletionTokens
				out["total_tokens"] = response.Usage.TotalTokens
			}
		}
		out["duration_ms"] = time.Since(roundStart).Milliseconds()
		roundSpan.Finish(out, map[string]interface{}{
			"round":       round,
			"tool_calls":  toolCallCount,
			"outcome":     outcome.String(),
			"duration_ms": time.Since(roundStart).Milliseconds(),
		}, retErr)
	}()

	// Compact older history before the next assistant response when the
	// estimate is over the threshold. The trigger is estimateCurrentTokens —
	// usage+delta when a previous round reported one, otherwise the message
	// list alone. Tool schemas are not added here.
	currentTokens := e.estimateCurrentTokens(*messagesPtr)
	managed, changed := e.manageContextWindow(ctx, *messagesPtr, round, currentTokens)
	if changed {
		*messagesPtr = managed
		currentTokens = e.tokenEstimator.EstimateMessages(managed)
	}

	// Mid-run steering: drain any user messages queued while the previous
	// round was thinking/executing tools. Runs after compression (injected
	// text stays inside the protected tail) and before lastSentMsgCount is
	// updated (the injected text counts as new delta tokens for the next
	// call), so the very next LLM call sees the user's addition.
	injected := e.drainSteerMessages(ctx, state, messagesPtr, sessionID, assistantMessageID)
	decisionRound := false
	roundBudgetDecision := false
	if injected > 0 {
		guards.resetGenerationDecision()
	}
	budgetStart, budgetEpoch := e.currentTime(), guards.roundBudget.epoch
	defer func() {
		if !decisionRound && retErr == nil && outcome == iterOutcomeNext && guards.retrieval.active() &&
			guards.roundBudget.epoch == budgetEpoch {
			guards.roundBudget.observe(e.currentTime().Sub(budgetStart))
		}
	}()
	if injected == 0 && guards.retrieval.reserveFollowupDone {
		guards.retrieval.markStop(e.currentTime(), retrievalStopGenerationReserve)
		return iterOutcomeSynthesize, nil
	}
	// New user instructions must first reach a tool-capable round. Otherwise
	// preserve a distinct final generation window only for the ordinary
	// knowledge-reading workflow. Complete search bodies are evidence, not
	// proof that an available external or planning step is unnecessary.
	if injected == 0 && e.generationReserveAllowsTools() &&
		guards.retrieval.reserveGeneration(e.currentTime()) {
		if !e.generationReserveHasFollowupTools() {
			guards.retrieval.markStop(e.currentTime(), retrievalStopGenerationReserve)
			return iterOutcomeSynthesize, nil
		}
		if guards.retrieval.reserveDecisionDone {
			return iterOutcomeBreak, errIncompleteAgentTurn
		}
		guards.retrieval.reserveDecisionDone = true
		decisionRound = true
	}

	logger.Infof(ctx, "[Agent][Round-%d/%s] Starting: %d messages, %d tools, est_tokens=%d",
		round, e.maxIterationsDisplay(), len(*messagesPtr), len(tools), currentTokens)
	e.logContextPrediction(ctx, round, *messagesPtr, tools, currentTokens)
	common.PipelineInfo(ctx, "Agent", "round_start", map[string]interface{}{
		"iteration":      state.CurrentRound,
		"round":          round,
		"message_count":  len(*messagesPtr),
		"pending_tools":  len(tools),
		"max_iterations": e.config.MaxIterations,
	})

	// 1. Think: Call LLM with function calling (includes retry + graceful degradation)
	e.lastSentMsgCount = len(*messagesPtr)
	// Check after synchronous context/round diagnostics too: they may have
	// consumed time since the loop-head admission. This never grants evidence
	// credit or bypasses a required-work decision on the mixed retrieval path.
	if !decisionRound && injected == 0 {
		if isNonTimeoutAccessDenied(guards.retrieval.accessDenied) {
			return iterOutcomeBreak, guards.retrieval.accessDenied
		}
		if err := parentCtx.Err(); err != nil {
			return iterOutcomeBreak, err
		}
		decision, err := e.budgetNextRetrievalRound(state, guards, e.currentTime())
		if err != nil {
			return iterOutcomeBreak, err
		}
		if decision {
			if guards.retrieval.reserveDecisionDone {
				return iterOutcomeBreak, errIncompleteAgentTurn
			}
			guards.retrieval.reserveDecisionDone = true
			decisionRound = true
			// Earlier complete-search admission keeps the same followup contract
			// as its fixed reserve; mixed history still needs whole-read validation.
			roundBudgetDecision = !guards.retrieval.completeSearchEvidence
		}
	}
	var resp *types.ChatResponse
	var err error
	if decisionRound {
		now := e.currentTime()
		deadline := now.Add(guards.retrieval.retrievalDeadline().Sub(now) / 2)
		guards.retrieval.decisionDeadline = deadline
		decisionCtx, cancel := context.WithDeadline(ctx, deadline)
		defer cancel()
		decisionMessages := append(append([]chat.Message(nil), (*messagesPtr)...),
			chat.Message{Role: "user", Content: generationDecisionPrompt})
		resp, err = e.streamGenerationDecision(decisionCtx,
			agenttools.SanitizeMessages(decisionMessages), tools, sessionID)
		if isNonTimeoutAccessDenied(guards.retrieval.accessDenied) {
			return iterOutcomeBreak, guards.retrieval.accessDenied
		}
		if parentErr := parentCtx.Err(); parentErr != nil {
			return iterOutcomeBreak, parentErr
		}
		if err != nil {
			return iterOutcomeBreak, &retrievalDecisionFailure{cause: err}
		}
		if !e.currentTime().Before(deadline) || decisionCtx.Err() != nil {
			return iterOutcomeBreak, &retrievalDecisionFailure{cause: context.DeadlineExceeded}
		}
		if resp == nil || isLengthFinishReason(resp.FinishReason) {
			return iterOutcomeBreak, errIncompleteAgentTurn
		}
		if len(resp.ToolCalls) == 0 {
			if e.drainSteerMessages(parentCtx, state, messagesPtr, sessionID, assistantMessageID) > 0 {
				guards.resetGenerationDecision()
				return iterOutcomeContinue, nil
			}
			if !isNaturalStopFinishReason(resp.FinishReason) || strings.TrimSpace(resp.Content) != "GENERATION_READY" {
				return iterOutcomeBreak, errIncompleteAgentTurn
			}
			guards.retrieval.markStop(e.currentTime(), retrievalStopGenerationReserve)
			return iterOutcomeSynthesize, nil
		}
		for _, call := range resp.ToolCalls {
			if !isRetrievalToolName(call.Function.Name) && call.Function.Name != agenttools.ToolSearchConversations {
				return iterOutcomeBreak, errIncompleteAgentTurn
			}
		}
		// The selected tools share the bounded decision slice. They must really
		// complete before synthesis can be admitted.
		ctx = decisionCtx
	} else {
		retrievalCtx := ctx
		streamCtx, window := e.ordinaryAnswerContext(ctx, parentCtx, &guards.retrieval,
			sessionID, assistantMessageID)
		if window != nil {
			var timing *synthesistiming.Collector
			streamCtx, timing = synthesistiming.Begin(streamCtx)
			ctx = streamCtx
			defer func() {
				// Settle the existing opportunity and stop this window before
				// synchronous diagnostic I/O can advance any deadline.
				if window.NoFurtherRequests() {
					turn := executionFromContext(ctx)
					turn.finishSynthesis(retErr)
				}
				fields := timing.Close(retErr != nil, state.IsComplete)
				for key, value := range window.DiagnosticFields(time.Now()) {
					fields[key] = value
				}
				window.Close()
				synthesistiming.RecordOrdinaryReport(streamCtx, fields)
			}()
		}
		resp, err = e.callLLMWithRetry(ctx, messagesPtr, tools, state, query, state.CurrentRound, sessionID)
		if window != nil {
			if window.NoFurtherRequests() {
				if err != nil {
					return iterOutcomeBreak, err
				}
				if failure := window.Check(); failure != nil {
					return iterOutcomeBreak, failure
				}
				if resp == nil || len(resp.ToolCalls) != 0 || !isNaturalStopFinishReason(resp.FinishReason) {
					return iterOutcomeBreak, errIncompleteAgentTurn
				}
			} else {
				ctx = retrievalCtx
			}
		}
	}
	if err != nil {
		retErr = err
		return iterOutcomeNext, err
	}
	if resp == nil {
		return iterOutcomeBreak, nil
	}

	// The round's own token estimate can be wrong — history is estimated, not
	// counted — so a request that looked safe can still come back having hit
	// the window. Compacting and retrying once turns that into a recovered
	// round instead of a wasted one. Once per turn: if the retry overflows
	// too, the problem is not the history size.
	window := answerwindow.FromContext(ctx)
	continuingAnswer := window != nil && window.Locked()
	if !decisionRound && !continuingAnswer && !e.overflowRecovered && e.responseHitContextLimit(resp) {
		e.overflowRecovered = true
		logger.Warnf(ctx, "[Agent][Round-%d] Response hit the context window (finish=%s, "+
			"completion=%d of %d requested); compacting and retrying once",
			round, resp.FinishReason, resp.Usage.CompletionTokens, e.getCompletionTokenBudget())
		*messagesPtr = e.forceCompaction(ctx, *messagesPtr, round)
		e.lastSentMsgCount = len(*messagesPtr)
		resp, err = e.callLLMWithRetry(ctx, messagesPtr, tools, state, query, state.CurrentRound, sessionID)
		if err != nil {
			retErr = err
			return iterOutcomeNext, err
		}
		if resp == nil {
			return iterOutcomeBreak, nil
		}
	}
	response = resp
	e.logContextDrift(ctx, round, currentTokens, response.Usage)
	// Calibration needs only a prompt count; some providers report no total.
	e.calibrateEstimator(ctx, round, *messagesPtr, tools, response.Usage, state)
	if response.Usage.TotalTokens > 0 {
		e.lastUsage = response.Usage
		logger.Infof(ctx, "[Agent][Round-%d] Usage: prompt=%d, completion=%d, total=%d, "+
			"cache_read=%d, cache_write=%d, cache_hit_rate=%.1f%%, cache_status=%s",
			round, response.Usage.PromptTokens,
			response.Usage.CompletionTokens, response.Usage.TotalTokens,
			response.Usage.CacheReadTokens, response.Usage.CacheWriteTokens,
			response.Usage.PromptCacheHitRate(), response.Usage.CacheStatus)
	}

	// Create agent step
	step := types.AgentStep{
		UserMessagesBefore: state.PendingSteerMessages,
		Iteration:          state.CurrentRound,
		Thought:            response.Content,
		ReasoningContent:   response.ReasoningContent,
		ReasoningSignature: response.ReasoningSignature,
		ReasoningMetadata:  response.ReasoningMetadata,
		ToolCalls:          make([]types.ToolCall, 0),
		Timestamp:          time.Now(),
	}
	state.PendingSteerMessages = nil

	// If the request was cancelled while the LLM was streaming (e.g. the
	// user pressed "stop"), the stream driver still returns a usable
	// response (partial content / finish_reason="stop" / no tool calls).
	// Do NOT let analyzeResponse treat that partial thinking text as the
	// final answer — it would pollute Message.Content with mid-stream
	// thinking and show up as a duplicate card next to the intermediate-
	// steps tree. Preserve the partial thinking as an AgentStep and break
	// out of the loop without marking state.IsComplete. executeLoop's
	// deferred emitCompletionEvent will persist the step onto
	// Message.AgentSteps so it still appears in the tree on refresh.
	if err := parentCtx.Err(); err != nil {
		logger.Warnf(ctx, "[Agent][Round-%d] Parent context cancelled during LLM call; preserving partial step",
			round)
		for _, tc := range response.ToolCalls {
			step.ToolCalls = append(step.ToolCalls, types.ToolCall{
				ID: tc.ID, Name: tc.Function.Name,
				Result: &types.ToolResult{Success: false, Error: err.Error()},
			})
		}
		state.RoundSteps = append(state.RoundSteps, step)
		return iterOutcomeBreak, err
	}

	// Every round in a row that the provider cut off at the completion cap.
	// A truncated *answer* already ends the turn in analyzeResponse, so a run
	// of these means the truncation keeps landing inside tool-call arguments:
	// act.go refuses the calls, the model is told to re-issue them, writes an
	// even longer call, and hits the cap again. Give up rather than spend the
	// whole round budget on it (#3446).
	if isLengthFinishReason(response.FinishReason) {
		guards.consecutiveLength++
		if guards.consecutiveLength >= maxConsecutiveLengthRounds {
			logger.Warnf(ctx, "[Agent][Round-%d] %d consecutive rounds cut off at the completion cap "+
				"(finish=%s, completion=%d of %d); stopping",
				round, guards.consecutiveLength, response.FinishReason,
				response.Usage.CompletionTokens, e.getCompletionTokenBudget())
			common.PipelineWarn(ctx, "Agent", "consecutive_length_stop", map[string]interface{}{
				"iteration":          state.CurrentRound,
				"round":              round,
				"consecutive_length": guards.consecutiveLength,
			})
			// Record the round the way every other round is recorded. The
			// refused tool calls are also what tells the UI that this round's
			// plain text was a preamble: without them the "let me look that
			// up" line stays sitting in the answer area, exactly as if it were
			// the answer.
			step.Truncated = true
			if len(response.ToolCalls) > 0 {
				e.failTruncatedToolCalls(ctx, response, &step, state.CurrentRound, sessionID)
			}
			state.RoundSteps = append(state.RoundSteps, step)
			return iterOutcomeBreak, e.finishStalledTurn(ctx, state, sessionID, response, true)
		}
	} else {
		guards.consecutiveLength = 0
	}

	// Detect stuck loops: a round with no tool calls that repeats the previous
	// such round is not making progress. An identical *lack* of content counts
	// — a model burning its whole budget on reasoning returns empty every
	// round, which used to land in the else branch and reset the counter, so
	// the guard could never fire on the one shape that needs it most (#3446).
	if len(response.ToolCalls) == 0 {
		if guards.sawPlainRound && response.Content == guards.lastResponseContent {
			guards.consecutiveSameContent++
		} else {
			guards.consecutiveSameContent = 0
		}
		guards.sawPlainRound = true
		guards.lastResponseContent = response.Content
		if guards.consecutiveSameContent >= maxRepeatedResponseRounds {
			logger.Warnf(ctx, "[Agent][Round-%d] Detected stuck loop: same content repeated %d times (finish=%s), stopping",
				round, guards.consecutiveSameContent+1, response.FinishReason)
			state.RoundSteps = append(state.RoundSteps, step)
			return iterOutcomeBreak, e.finishStalledTurn(ctx, state, sessionID, response, false)
		}
	} else {
		guards.consecutiveSameContent = 0
		guards.sawPlainRound = false
		guards.lastResponseContent = ""
	}

	if ctx.Err() != nil {
		// Only the retrieval stage deadline expired. A legitimate completed
		// natural/length answer that arrived before the deadline keeps its
		// answer through analyzeResponse; anything else is partial and the
		// caller's bounded synthesis owns the ending.
		completedAnswer := len(response.ToolCalls) == 0 && strings.TrimSpace(response.Content) != "" &&
			(isNaturalStopFinishReason(response.FinishReason) || isLengthFinishReason(response.FinishReason))
		if !completedAnswer {
			logger.Warnf(ctx, "[Agent][Round-%d] Retrieval stage deadline during LLM call; preserving partial step",
				round)
			if step.Thought != "" || len(step.ToolCalls) > 0 || len(step.UserMessagesBefore) > 0 {
				state.RoundSteps = append(state.RoundSteps, step)
			}
			return iterOutcomeBreak, nil
		}
	}

	// 2. Analyze: Check for stop conditions (natural stop with no tool calls)
	verdict := e.analyzeResponse(ctx, response, step, state.CurrentRound, sessionID, roundStart)
	if err := event.PublicationFailure(ctx); err != nil {
		return iterOutcomeBreak, err
	}
	if verdict.isDone {
		// Guard against empty content: when the LLM stops naturally with no
		// content and no tool calls (e.g., thinking-only loop without KB),
		// retry with a nudge message instead of accepting an empty answer.
		if verdict.emptyContent {
			guards.emptyRetries++
			if guards.emptyRetries <= maxEmptyResponseRetries {
				state.PendingSteerMessages = step.UserMessagesBefore
				logger.Warnf(ctx, "[Agent][Round-%d] Empty content with stop - retrying (%d/%d)",
					round, guards.emptyRetries, maxEmptyResponseRetries)
				*messagesPtr = append(*messagesPtr, chat.Message{
					Role:    "user",
					Content: "Please provide your complete answer now as plain text.",
				})
				return iterOutcomeContinue, nil
			}
			// Retries exhausted — use fallback message rather than empty answer.
			// analyzeResponse emitted nothing for the empty rounds (they were
			// retryable), so the fallback must be emitted here as the turn's
			// sole terminal answer event (#2906).
			logger.Warnf(ctx, "[Agent][Round-%d] Empty content after %d retries - using fallback",
				round, maxEmptyResponseRetries)
			state.RoundSteps = append(state.RoundSteps, verdict.step)
			return iterOutcomeBreak, e.finishStalledTurn(ctx, state, sessionID, response, false)
		}
		// Loop-end inject: a user message queued while this finishing round
		// ran should keep the agent going instead of emitting a final answer.
		// Content-filter stops are terminal and do not take this path.
		// Past MaxIterations only the first inject gets an extra round;
		// anything after that stays in the queue for a follow-up turn.
		if response.FinishReason != "content_filter" && !continuingAnswer {
			nextRound := state.CurrentRound + 1
			canContinue := e.withinIterationBudget(nextRound) || e.steerOverruns < maxSteerOverruns
			if canContinue {
				*messagesPtr = append(*messagesPtr, chat.Message{
					Role:               "assistant",
					Content:            verdict.finalAnswer,
					ReasoningContent:   response.ReasoningContent,
					ReasoningSignature: response.ReasoningSignature,
					ReasoningMetadata:  response.ReasoningMetadata,
				})
				injected := e.drainSteerMessages(ctx, state, messagesPtr, sessionID, assistantMessageID)
				if injected > 0 {
					guards.resetGenerationDecision()
					verdict.step.IntermediateAnswer = true
					state.RoundSteps = append(state.RoundSteps, verdict.step)
					if !e.withinIterationBudget(nextRound) {
						e.steerOverruns++
						e.allowSteerOverrun = true
					}
					return iterOutcomeNext, nil
				}
			}
		}
		if err := parentCtx.Err(); err != nil {
			return iterOutcomeBreak, err
		}
		if err := e.commitAnswerReferences(ctx, state, verdict.finalAnswer, sessionID); err != nil {
			return iterOutcomeBreak, err
		}
		if err := parentCtx.Err(); err != nil {
			state.KnowledgeRefs = nil
			return iterOutcomeBreak, err
		}
		state.FinalAnswer = verdict.finalAnswer
		state.IsComplete = true
		state.RoundSteps = append(state.RoundSteps, verdict.step)
		if continuingAnswer {
			if err := e.closeAnswerStreamChecked(event.AnswerCommitted(ctx),
				sessionID, verdict.answerID, verdict.truncated); err != nil {
				state.IsComplete = false
				state.FinalAnswer = ""
				state.KnowledgeRefs = nil
				return iterOutcomeBreak, err
			}
		} else {
			e.closeAnswerStream(event.AnswerCommitted(ctx), sessionID, verdict.answerID, verdict.truncated)
		}
		return iterOutcomeBreak, nil
	}

	// This round is non-terminal (it will execute tools and loop again). Any
	// plain assistant text streamed live to the answer area this round was a
	// preamble (e.g. "let me search the knowledge base…"), not the final
	// answer. No explicit retraction signal is emitted: the agent only ends by
	// stopping naturally with plain text and no tool calls, so the upcoming
	// tool-call events are themselves the authoritative "that wasn't the final
	// answer" marker. Both the stream handler and the UI treat any answer text
	// preceding a tool call in the same stream as a preamble and relocate it
	// into the steps tree. The preamble is still preserved as this round's
	// Thought.

	// 3. Act: Execute tool calls
	// Start the retrieval clock immediately before the first retrieval batch
	// executes, not after it returns. A mixed batch (any non-retrieval tool)
	// disables this detector before execution while keeping the round's
	// existing parent/deadline context intact.
	if !guards.retrieval.disabled {
		now := e.currentTime()
		guards.retrieval.beginRound(response.ToolCalls, now, guards.retrieval.parentDeadline)
		if guards.retrieval.stopReasonAt(now) != retrievalStopNone {
			return iterOutcomeBreak, nil
		}
		if len(response.ToolCalls) > 0 && ctx.Err() != nil {
			// Preserve tool calls refused by the stage deadline as a step for
			// the transcript, without executing or emitting a fixed budget
			// answer over them. The caller's synthesis path owns the final
			// answer for this stage.
			e.failTruncatedToolCalls(ctx, response, &step, state.CurrentRound, sessionID)
			state.RoundSteps = append(state.RoundSteps, step)
			return iterOutcomeBreak, nil
		}
	}
	// Bound the actual tool execution (including the first batch, whose
	// retrieval clock started just above) by the retrieval and parent
	// deadlines. The preceding LLM call used the parent context.
	actCtx := ctx
	actCancel := func() {}
	if guards.retrieval.active() {
		actCtx, actCancel = context.WithDeadline(ctx, guards.retrieval.retrievalDeadline())
	}
	e.executeToolCalls(actCtx, response, &step, state.CurrentRound, sessionID, assistantMessageID)
	actCancel()
	toolCallCount = len(step.ToolCalls)
	if !guards.retrieval.disabled {
		guards.retrieval.observe(step.ToolCalls, e.currentTime())
	}

	// 4. Observe: Add tool results to messages and write to context
	state.RoundSteps = append(state.RoundSteps, step)
	*messagesPtr = e.appendToolResults(*messagesPtr, step)
	*messagesPtr = e.appendToolImages(ctx, *messagesPtr, step)
	if decisionRound {
		if guards.retrieval.accessDenied != nil {
			return iterOutcomeBreak, guards.retrieval.accessDenied
		}
		if err := parentCtx.Err(); err != nil {
			return iterOutcomeBreak, err
		}
		if ctx.Err() != nil || !e.currentTime().Before(guards.retrieval.decisionDeadline) {
			return iterOutcomeBreak, &retrievalDecisionFailure{cause: context.DeadlineExceeded}
		}
		if len(step.ToolCalls) == 0 {
			return iterOutcomeBreak, errIncompleteAgentTurn
		}
		for _, call := range step.ToolCalls {
			if !completeGenerationFollowup(call) ||
				(roundBudgetDecision && call.Name == agenttools.ToolReadDocument && !completeRoundBudgetRead(call)) {
				return iterOutcomeBreak, errIncompleteAgentTurn
			}
		}
		if !guards.retrieval.disabled {
			guards.retrieval.reserveFollowupDone = true
		}
	}
	common.PipelineInfo(ctx, "Agent", "round_end", map[string]interface{}{
		"iteration":   state.CurrentRound,
		"round":       round,
		"tool_calls":  toolCallCount,
		"thought_len": len(step.Thought),
	})

	return iterOutcomeNext, nil
}

// String returns a stable label for Langfuse output payloads.
func (o iterOutcome) String() string {
	switch o {
	case iterOutcomeNext:
		return "next"
	case iterOutcomeContinue:
		return "continue"
	case iterOutcomeBreak:
		return "break"
	case iterOutcomeSynthesize:
		return "synthesize"
	default:
		return "unknown"
	}
}

// ---------------------------------------------------------------------------
// Tool result image VLM description helpers
// ---------------------------------------------------------------------------

const toolImageAnalysisPrompt = "Describe the content of this image in detail. " +
	"If it contains text, extract all readable text. " +
	"If it contains charts or diagrams, describe the data and structure."

// describeImages generates text descriptions for tool result images using the
// configured imageDescriber (VLM). Each image is decoded from a data URI and
// analyzed independently. Failures are logged and skipped gracefully.
// This follows the same pattern as Handler.analyzeImageAttachments().
func (e *AgentEngine) describeImages(ctx context.Context, imageDataURIs []string) []string {
	if e.imageDescriber == nil {
		return nil
	}
	var descriptions []string
	for i, dataURI := range imageDataURIs {
		if ctx.Err() != nil {
			logger.Warnf(ctx, "[Agent] Context cancelled, skipping remaining %d tool result images", len(imageDataURIs)-i)
			break
		}
		imgBytes, err := decodeDataURIBytes(dataURI)
		if err != nil {
			logger.Warnf(ctx, "[Agent] Failed to decode tool result image %d: %v", i, err)
			continue
		}
		desc, err := e.imageDescriber(ctx, imgBytes, toolImageAnalysisPrompt)
		if err != nil {
			logger.Warnf(ctx, "[Agent] VLM analysis failed for tool result image %d: %v", i, err)
			continue
		}
		if desc = strings.TrimSpace(desc); desc != "" {
			descriptions = append(descriptions, desc)
		}
	}
	return descriptions
}

// decodeDataURIBytes extracts raw bytes from a "data:mime;base64,..." URI.
// Retries with RawStdEncoding when standard base64 decoding fails (some MCP
// servers omit trailing '=' padding).
func decodeDataURIBytes(dataURI string) ([]byte, error) {
	if !strings.HasPrefix(dataURI, "data:") {
		return nil, fmt.Errorf("not a data URI")
	}
	idx := strings.Index(dataURI, ";base64,")
	if idx < 0 {
		return nil, fmt.Errorf("unsupported data URI encoding (expected base64)")
	}
	raw := dataURI[idx+8:]
	decoded, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		// Retry without padding — some MCP servers omit trailing '='
		decoded, err = base64.RawStdEncoding.DecodeString(raw)
	}
	return decoded, err
}

// lifecycleFailure builds whitelisted terminal metadata for an unsuccessful
// executeLoop. It never copies raw provider errors or source-derived content.
func (e *AgentEngine) lifecycleFailure(
	ctx context.Context, state *types.AgentState, guards *loopGuards, err error, startTime time.Time,
) *types.MessageExecutionTerminal {
	if guards != nil && isNonTimeoutAccessDenied(guards.retrieval.accessDenied) {
		err = errors.Join(err, guards.retrieval.accessDenied)
	}
	failure := classifyExecutionFailure(ctx, state, err)
	if failure == nil {
		return nil
	}
	if guards != nil {
		var decisionErr *retrievalDecisionFailure
		decisionFailure := errors.As(err, &decisionErr)
		// A strict Web coverage timeout recorded on the tool batch is the real
		// first cause. The scoped stream seal cancels the turn context, which
		// would otherwise classify the ending as a generic parent cancellation.
		// A real authorization/non-timeout denial always wins over the timeout.
		coverageTimeout := failure.Code != "access_denied" && !isNonTimeoutAccessDenied(err) &&
			access.IsWebKnowledgeCoverageTimeout(guards.retrieval.accessDenied) &&
			!access.IsWebKnowledgeAuthorizationDenial(guards.retrieval.accessDenied) &&
			!access.IsNonTimeoutWebKnowledgeCoverageFailure(guards.retrieval.accessDenied)
		if coverageTimeout {
			failure.Code = "coverage_timeout"
			failure.StopReason = "coverage_timeout"
			failure.DeadlineOrigin = "web_search_budget"
		}
		// A coverage_timeout terminal keeps its paired stop reason and deadline
		// origin; other recorded guards values must not overwrite them.
		if !coverageTimeout && failure.Code != "synthesis_failed" &&
			failure.Code != "access_denied" && failure.Code != "cancelled" {
			if reason := string(guards.retrieval.stopReason); reason != "" {
				if failure.Code != "deadline_exceeded" ||
					guards.retrieval.stopReason != retrievalStopGenerationReserve {
					failure.StopReason = reason
				}
			}
			if failure.Code == "deadline_exceeded" && errors.Is(err, context.DeadlineExceeded) && !decisionFailure {
				if origin := guards.retrieval.deadlineOrigin(e.currentTime()); origin != "none" {
					failure.DeadlineOrigin = origin
				}
			}
		}
	}
	toolCalls, _ := stateToolCounts(state)
	failure.TotalSteps = len(state.RoundSteps)
	failure.ToolCalls = toolCalls
	failure.DurationMs = time.Since(startTime).Milliseconds()
	if usage := turnUsage(state); usage != nil {
		failure.Usage = types.NormalizeTerminalUsage(usage)
	}
	if state.UsageSettlement != nil {
		failure.Usage = types.CloneUsage(state.UsageSettlement.Usage)
		failure.UsagePartial = state.UsageSettlement.Partial
	}
	return types.NormalizeMessageExecutionTerminal(failure)
}

// classifyExecutionFailure maps an execution error to safe whitelisted enums.
func classifyExecutionFailure(
	ctx context.Context, _ *types.AgentState, err error,
) *types.MessageExecutionTerminal {
	if err == nil {
		return nil
	}
	terminal := &types.MessageExecutionTerminal{
		State: types.MessageExecutionTerminalStateFailed,
		Stage: "agent_execution",
		Code:  "execution_error",
	}
	var generationErr *generationFailure
	var decisionErr *retrievalDecisionFailure
	switch {
	case errors.Is(err, access.ErrForbidden), errors.Is(err, access.ErrUnauthorized),
		access.IsNonTimeoutWebKnowledgeCoverageFailure(err):
		// Real authorization/ACL denial or explicit non-timeout coverage
		// failure always wins over a strict Web coverage timeout, including
		// errors.Join combinations of the two.
		terminal.Code = "access_denied"
		terminal.StopReason = "access_denied"
	case errors.Is(err, access.ErrWebKnowledgeCoverageTimeout):
		// A strict Web coverage timeout must not be misclassified as a
		// generic parent deadline or an authorization denial.
		terminal.Code = "coverage_timeout"
		terminal.StopReason = "coverage_timeout"
		terminal.DeadlineOrigin = "web_search_budget"
	case access.IsWebKnowledgeCoverageTimeout(err):
		// Tool-result errors lose their typed wrapper when carried as safe
		// strings; a deadline/cause marker still identifies a coverage timeout.
		terminal.Code = "coverage_timeout"
		terminal.StopReason = "coverage_timeout"
		if errors.Is(err, context.DeadlineExceeded) {
			terminal.DeadlineOrigin = "web_search_budget"
		}
	case errors.As(err, &generationErr):
		terminal.Stage = "final_answer"
		terminal.Code = "synthesis_failed"
		terminal.StopReason = "synthesis_failed"
		if errors.Is(err, context.DeadlineExceeded) {
			terminal.DeadlineOrigin = "synthesis"
		}
	case errors.As(err, &decisionErr):
		if errors.Is(err, context.DeadlineExceeded) {
			terminal.Code = "deadline_exceeded"
			terminal.StopReason = "retrieval_deadline"
			terminal.DeadlineOrigin = "retrieval_child"
		}
	case errors.Is(err, context.DeadlineExceeded):
		terminal.Code = "deadline_exceeded"
		terminal.StopReason = "overall_deadline"
		terminal.DeadlineOrigin = "parent"
	case errors.Is(err, context.Canceled):
		terminal.Code = "cancelled"
		terminal.StopReason = "parent_cancelled"
		terminal.DeadlineOrigin = "parent"
	case errors.Is(err, access.ErrWebKnowledgeCoverageIncomplete):
		terminal.Code = "access_denied"
		terminal.StopReason = "access_denied"
	case errors.Is(err, errRetrievalSynthesisRequestedTools),
		errors.Is(err, errRetrievalSynthesisEmpty):
		terminal.Stage = "final_answer"
		terminal.Code = "synthesis_failed"
		terminal.StopReason = "synthesis_failed"
	}
	if ctx != nil && ctx.Err() != nil && terminal.Code != "access_denied" && terminal.Code != "deadline_exceeded" &&
		terminal.Code != "cancelled" && terminal.Code != "coverage_timeout" {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			terminal.Code = "deadline_exceeded"
			terminal.StopReason = "overall_deadline"
			terminal.DeadlineOrigin = "parent"
		} else if errors.Is(ctx.Err(), context.Canceled) {
			terminal.Code = "cancelled"
			terminal.StopReason = "parent_cancelled"
			terminal.DeadlineOrigin = "parent"
		}
	}
	return types.NormalizeMessageExecutionTerminal(terminal)
}

// stateToolCounts counts tool calls recorded in the turn's agent steps.
func stateToolCounts(state *types.AgentState) (toolCalls int, steps int) {
	if state == nil {
		return 0, 0
	}
	for _, step := range state.RoundSteps {
		steps++
		toolCalls += len(step.ToolCalls)
	}
	return toolCalls, steps
}

// deadlineOrigin reports which bounded phase produced the stopping deadline.
func (p *retrievalProgress) deadlineOrigin(now time.Time) string {
	if p == nil || !p.active() {
		return "none"
	}
	if p.parentExpiredAt(now) {
		return "parent"
	}
	if p.phase == retrievalPhaseSynthesize {
		if !p.overallDeadline().After(now) {
			return "retrieval_overall"
		}
		return "synthesis"
	}
	if !p.overallDeadline().After(now) {
		return "retrieval_overall"
	}
	if !p.retrievalDeadline().After(now) {
		return "retrieval_child"
	}
	return "none"
}
