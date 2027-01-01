package session

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/Tencent/WeKnora/internal/answerwindow"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	eventbus "github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/storageurl"
	"github.com/Tencent/WeKnora/internal/synthesistiming"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/gin-gonic/gin"
)

const scopedStreamRetry = "This turn did not complete or its source evidence could not be verified; please retry."

const scopedStreamAccessDenied = "Knowledge access changed or source evidence is unavailable; please retry."

// Stored only on safe error frames whose clear failed. Replay resolves the
// marker against current state before deciding whether the turn failed.
const scopedClearUnconfirmed = "scoped_clear_unconfirmed"

// Only a normalized terminal code can attribute a scoped failure. Raw provider
// text and stop reasons must never turn an unknown failure into a permission
// denial. These fixed messages disclose no source content.
func scopedStreamErrorMessage(terminal *types.MessageExecutionTerminal) string {
	if terminal == nil {
		return scopedStreamRetry
	}
	switch terminal.Code {
	case "access_denied":
		return scopedStreamAccessDenied
	case "synthesis_failed":
		if terminal.DeadlineOrigin == "synthesis" {
			return "Final answer generation timed out; please retry."
		}
		return "Final answer generation failed; please retry."
	case "deadline_exceeded":
		if terminal.DeadlineOrigin == "retrieval_overall" {
			return "This turn reached its time limit; " +
				"please retry with a narrower question or fewer selected documents."
		}
		return "This turn timed out before completion; please retry."
	default:
		return scopedStreamRetry
	}
}

func streamSourceFree(t types.ResponseType) bool {
	return t == types.ResponseTypeAgentQuery || t == types.ResponseTypeSessionTitle || t == "stop"
}

func (h *Handler) streamAuthMessage(ctx context.Context, session, message string) (*types.Message, error) {
	if h.messageService == nil {
		return nil, access.ErrForbidden
	}
	if service, ok := h.messageService.(interfaces.MessageStreamEvidenceService); ok {
		return service.GetMessageStreamAuth(ctx, session, message)
	}
	// Older adapters retain their legacy behavior. A scoped marker discovered
	// through this fallback cannot authorize a stream without the proof API.
	row, err := h.messageService.GetMessage(ctx, session, message)
	if err == nil && access.IsScopedMessage(row) {
		return nil, access.ErrForbidden
	}
	return row, err
}

func (h *Handler) authorizeStreamMessage(ctx context.Context, message *types.Message) error {
	if !access.IsScopedMessage(message) {
		return nil
	}
	_, _, err := access.AuthorizeScopedMessageStream(ctx, message, access.WebScopedMessageDeps{
		Resolver: h.webWorkspaceAccess, KnowledgeBases: h.knowledgebaseService, Documents: h.knowledgeService,
		StreamProofNotFound: streamProofNotFound,
	})
	return err
}

// Only the stream diagnostic consumes this adapter; authorization still
// receives and returns the original errors, including mixed causes.
func streamProofNotFound(err error) bool {
	return errors.Is(err, repository.ErrKnowledgeNotFound) || errors.Is(err, repository.ErrKnowledgeBaseNotFound)
}

func (h *Handler) checkScopedStreamFrame(ctx context.Context, session, message string) error {
	row, err := h.streamAuthMessage(ctx, session, message)
	if err != nil {
		return err
	}
	if row == nil || !access.IsScopedMessage(row) {
		return access.ErrForbidden
	}
	return h.authorizeStreamMessage(ctx, row)
}

func scopedStreamHTTPError(c *gin.Context, err error) {
	status := http.StatusForbidden
	if errors.Is(err, access.ErrScopedStreamEvidencePending) {
		status = http.StatusConflict
	}
	if errors.Is(err, access.ErrUnauthorized) {
		status = http.StatusUnauthorized
	}
	c.JSON(status, gin.H{"error": "Source evidence unavailable; retry the request"})
}

func scopedStreamFailure(c *gin.Context, request string) {
	writeStreamResponse(c, &types.StreamResponse{
		ID: request, ResponseType: types.ResponseTypeError,
		Content: scopedStreamRetry, Done: true, FinishReason: types.FinishReasonIncomplete,
	})
}

func (h *Handler) emitScopedStreamEvent(ctx context.Context, c *gin.Context, event interfaces.StreamEvent,
	request string, rewrite *storageurl.StreamRewriter, scoped bool, session, message string,
) bool {
	if !scoped {
		return emitStreamEvent(ctx, c, event, request, rewrite)
	}
	if event.Type == types.ResponseTypeError {
		unconfirmed, _ := event.Data[scopedClearUnconfirmed].(bool)
		if unconfirmed && h.emitScopedCommittedOutcome(ctx, c, session, message, request) {
			return false
		}
		event.Data = safeScopedErrorData(event.Data)
		event.Content = scopedStreamErrorMessage(safeFailureTerminalValue(event.Data["failure"]))
	} else if event.Type == "stop" {
		event.Data = safeStopStreamData(event.Data)
	} else if !streamSourceFree(event.Type) {
		if err := h.checkScopedStreamFrame(ctx, session, message); err != nil {
			scopedStreamFailure(c, request)
			return false
		}
	}
	emitted := emitStreamEvent(ctx, c, event, request, nil)
	return emitted && event.Type != types.ResponseTypeError && event.Type != "stop"
}

// emitScopedCommittedOutcome handles an unconfirmed clear on a completed or
// unavailable row. Only a known pending row takes the ordinary safe error.
func (h *Handler) emitScopedCommittedOutcome(
	ctx context.Context, c *gin.Context, session, message, request string,
) bool {
	row, err := h.streamAuthMessage(ctx, session, message)
	if err != nil || !matchesScopedStream(row, session, message) || row.RequestID != request {
		scopedStreamFailure(c, request)
		return true
	}
	if !row.IsCompleted {
		return false
	}
	if !row.ExecutionContext.KnowledgeEvidenceVerified {
		scopedStreamFailure(c, request)
		return true
	}
	// Load the committed body rather than releasing buffered partial frames.
	// Reauthorize the same full row that provides the body.
	row, err = h.messageService.GetMessage(ctx, session, message)
	if err != nil || !matchesScopedStream(row, session, message) || row.RequestID != request ||
		!row.IsCompleted || h.authorizeStreamMessage(ctx, row) != nil {
		scopedStreamFailure(c, request)
		return true
	}
	emitStreamEvent(ctx, c, interfaces.StreamEvent{
		Type: types.ResponseTypeComplete, Done: true,
		Data: map[string]interface{}{"final_content": row.Content},
	}, request, nil)
	return true
}

func scopedTerminalEvents(events []interfaces.StreamEvent, scoped bool) []interfaces.StreamEvent {
	if scoped {
		for _, event := range events {
			if event.Type == "stop" || event.Type == types.ResponseTypeError {
				return []interfaces.StreamEvent{event}
			}
		}
	}
	return events
}

// scopedProofStreamManager intercepts every producer append, including tool
// results, references and completion. No source-derived buffer event precedes
// its shared full proof. Consumer gates independently recheck that proof.
type scopedProofStreamManager struct {
	interfaces.StreamManager
	handler *Handler
	stream  *sseStreamContext
	tenant  uint64
}

// Observe the actual underlying append, including failure delivery, without
// changing its context, admission or uncertain-write handling.
func (m *scopedProofStreamManager) appendMeasured(ctx context.Context, session, message string,
	frame interfaces.StreamEvent,
) error {
	span := synthesistiming.Start(ctx, synthesistiming.Append)
	err := m.StreamManager.AppendEvent(ctx, session, message, frame)
	span.End(err)
	return err
}

func (m *scopedProofStreamManager) liveProofMeasured(ctx context.Context, session, message string) error {
	span := synthesistiming.Start(ctx, synthesistiming.LiveProof)
	err := m.handler.checkScopedStreamFrame(ctx, session, message)
	span.End(err)
	return err
}

func sameStreamEvidence(a, b types.References) bool {
	return types.KnowledgeEvidenceExtends(a, b) && types.KnowledgeEvidenceExtends(b, a)
}

func (m *scopedProofStreamManager) AppendEvent(ctx context.Context, session, message string,
	event interfaces.StreamEvent,
) error {
	s := m.stream
	entered := time.Now()
	s.proofMu.Lock()
	defer s.proofMu.Unlock()
	lockWait := time.Since(entered).Milliseconds()
	failed := func(stage string, started time.Time, err error) {
		logScopedPublicationFailure(ctx, stage, started, err, lockWait)
	}
	if s.assistantMessage == nil || s.assistantMessage.ID != message || s.assistantMessage.SessionID != session {
		failed("message_identity", time.Now(), access.ErrForbidden)
		return access.ErrForbidden
	}
	store := context.WithValue(ctx, types.TenantIDContextKey, m.tenant)
	service, ok := m.handler.messageService.(interfaces.MessageStreamEvidenceService)
	if !ok {
		failed("proof_adapter", time.Now(), access.ErrForbidden)
		return access.ErrForbidden
	}
	if s.proofFinished {
		if event.Type == types.ResponseTypeSessionTitle {
			return m.appendMeasured(ctx, session, message, event)
		}
		failed("proof_finished", time.Now(), access.ErrForbidden)
		return access.ErrForbidden
	}
	if event.Type == types.ResponseTypeError || event.Type == "stop" {
		clearCtx, cancel := context.WithTimeout(context.WithoutCancel(store), 5*time.Second)
		defer cancel()
		clearStarted := time.Now()
		err := service.ClearMessageEvidence(clearCtx, session, message)
		logScopedProofClear(ctx, clearStarted, err)
		ok, stateErr := canPublishScopedFailure(clearCtx, service, session, message, err)
		unconfirmed := event.Type == types.ResponseTypeError && err != nil
		if !ok && (!unconfirmed || stateErr == nil) {
			return errors.Join(access.ErrForbidden, err, stateErr)
		}
		s.proofSealed = true
		if s.getFailureTerminal() == nil {
			if event.Type == types.ResponseTypeError {
				s.setFailureTerminal(safeStreamFailureTerminal(event, "execution_error"))
			} else {
				s.setFailureTerminal(stopFailureTerminal(event.Data))
			}
		}
		if s.cancel != nil {
			s.cancel()
		}
		appendCtx := context.WithoutCancel(store)
		if err != nil {
			// Failure delivery shares the remaining original cleanup window.
			// A failed clear must not acquire a new/unbounded retry budget.
			appendCtx = clearCtx
		} else {
			cancel()
		}
		if event.Type == types.ResponseTypeError {
			event.Content = scopedStreamErrorMessage(s.getFailureTerminal())
			event.Data = map[string]interface{}{"failure": s.getFailureTerminal()}
			if unconfirmed {
				event.Data[scopedClearUnconfirmed] = true
			}
		} else {
			event.Data = safeStopStreamData(map[string]interface{}{
				"failure":    s.getFailureTerminal(),
				"session_id": event.Data["session_id"],
				"message_id": event.Data["message_id"],
			})
		}
		appendErr := m.appendMeasured(appendCtx, session, message, event)
		return errors.Join(err, stateErr, appendErr)
	}
	if s.proofSealed {
		failed("proof_sealed", time.Now(), access.ErrForbidden)
		return access.ErrForbidden
	}
	if streamSourceFree(event.Type) {
		return m.appendMeasured(ctx, session, message, event)
	}
	if event.Type == types.ResponseTypeComplete {
		started := time.Now()
		row, err := m.handler.streamAuthMessage(store, session, message)
		if err != nil || row == nil || !row.IsCompleted {
			failed("complete_message_read", started, err)
			return access.ErrForbidden
		}
		started = time.Now()
		if err := m.liveProofMeasured(store, session, message); err != nil {
			failed("complete_live_proof", started, err)
			return err
		}
		started = time.Now()
		if err := m.appendMeasured(ctx, session, message, event); err != nil {
			failed("complete_append", started, err)
			return err
		}
		s.proofFinished = true
		return nil
	}
	started := time.Now()
	if err := eventbus.CheckPublication(ctx); err != nil {
		failed("server_checkpoint", started, err)
		// This frame has not entered the evidence gate. Reject it without
		// changing the outcome of a turn that may already have completed.
		return err
	}
	started = time.Now()
	row, err := m.handler.streamAuthMessage(store, session, message)
	if err != nil {
		failed("message_read_before", started, err)
		return err
	}
	if row == nil || row.IsCompleted {
		failed("message_state_before", started, access.ErrForbidden)
		return access.ErrForbidden
	}
	started = time.Now()
	refs, proven, evidenceErr := s.resolveKnowledgeEvidenceDetail(ctx)
	if !proven {
		s.evidenceMu.Lock()
		bound := s.evidenceProvider != nil
		s.evidenceMu.Unlock()
		if !bound {
			// Upload/VLM preprocessing can report progress before retrieval has
			// admitted explicit documents. Withhold progress without inventing
			// an empty proof or aborting that source-free preprocessing.
			return access.ErrScopedStreamEvidencePending
		}
		failed("evidence_provider", started, evidenceErr)
		return m.failProviderLocked(store, session, message, service, evidenceErr)
	}
	started = time.Now()
	clean, err := types.CanonicalKnowledgeEvidence(refs)
	if err != nil {
		failed("canonical_evidence", started, err)
		return m.failLocked(store, session, message, service, err)
	}
	if !s.proofReady || !sameStreamEvidence(s.proofEvidence, clean) {
		started = time.Now()
		if err := service.UpdatePendingMessageEvidence(store, session, message, clean); err != nil {
			failed("persist_evidence", started, err)
			return m.failLocked(store, session, message, service, err)
		}
		s.proofReady, s.proofEvidence = true, clean
	}
	// A completed row belongs to final persistence; late producers must not
	// append or clear its valid final proof, even before the completion event.
	started = time.Now()
	row, err = m.handler.streamAuthMessage(store, session, message)
	if err != nil {
		failed("message_read_after", started, err)
		return err
	}
	if row == nil || row.IsCompleted {
		failed("message_state_after", started, access.ErrForbidden)
		return access.ErrForbidden
	}
	// The row read succeeded and no source append has started. Stop a frame
	// at its own trusted phase boundary before starting another live query.
	// Other failures still go through the existing live proof and seal path.
	started = time.Now()
	if err := eventbus.CheckPublication(ctx); eventbus.IsUncommittedPhaseDeadline(err) {
		failed("pre_live_proof_checkpoint", started, err)
		return err
	}
	// Includes cross-process terminal clearing and live grant revocation even
	// when this producer's closure has not changed since the last append.
	// Queue reads precede the last live proof; after that proof only local
	// publication checks may run before the actual source write.
	windowed := answerwindow.FromContext(ctx) != nil
	for {
		if windowed {
			if err := eventbus.PreparePublication(ctx); err != nil {
				failed("control_input_before_live_proof", time.Now(), err)
				return m.failLocked(store, session, message, service, err)
			}
		}
		started = time.Now()
		if err := m.liveProofMeasured(store, session, message); err != nil {
			if at, readCause := access.StreamReadInterruptionCause(err); readCause != nil {
				err = eventbus.BindOverallPublicationReadDeadline(ctx, readCause, at)
			}
			failed("live_proof", started, err)
			return m.failLocked(store, session, message, service, err)
		}
		started = time.Now()
		err = eventbus.CommitPublication(ctx, func() error {
			return m.appendMeasured(ctx, session, message, event)
		})
		if eventbus.NeedsFreshPublicationProof(ctx, err) {
			continue // Nothing was written; refresh the queue, then redo the final live proof.
		}
		if err != nil {
			failed("source_append", started, err)
			return m.failLocked(store, session, message, service, err)
		}
		return nil
	}
}

// A guard or strict input decision can fail while this publication's query is
// blocked. Only the pure server deadline may specialize a failed read. This is
// a local observation, not a reused grant or another authorization request.
func publicationControlFailure(ctx context.Context) error {
	if window := answerwindow.FromContext(ctx); window != nil {
		err := window.CheckLocal()
		if err != nil && err != context.DeadlineExceeded {
			return err
		}
	}
	return nil
}

// failLocked seals a scoped stream whose source proof cannot be verified. The
// terminal distinguishes a strict coverage timeout (no authorization denial)
// from an authorization/revocation denial while keeping both fail-closed.
func (m *scopedProofStreamManager) failLocked(ctx context.Context, session, message string,
	service interfaces.MessageStreamEvidenceService, cause ...error,
) error {
	return m.failClassifiedLocked(ctx, session, message, service, false, cause...)
}

// Only the provider error site can opt into its terminal-only checkpoint.
// It cannot authorize an append or turn failure into recoverable synthesis.
func (m *scopedProofStreamManager) failProviderLocked(ctx context.Context, session, message string,
	service interfaces.MessageStreamEvidenceService, cause error,
) error {
	return m.failClassifiedLocked(ctx, session, message, service,
		eventbus.IsEvidenceProviderPhaseDeadline(ctx, cause), cause)
}

func (m *scopedProofStreamManager) failClassifiedLocked(ctx context.Context, session, message string,
	service interfaces.MessageStreamEvidenceService, providerDeadline bool, cause ...error,
) error {
	// State confirmation belongs to the original pending-frame capability,
	// independently of a later refusal changing the public error category.
	confirmClear := providerDeadline || answerwindow.FromContext(ctx) != nil
	for _, original := range cause {
		confirmClear = confirmClear || eventbus.IsParentPublicationDeadline(ctx, original) ||
			eventbus.IsSynthesisEvidenceDeadline(ctx, original) ||
			eventbus.IsOverallPublicationReadDeadline(ctx, original)
	}
	if controlErr := publicationControlFailure(ctx); controlErr != nil {
		cause = append(cause, controlErr)
	}
	causes := errors.Join(cause...)
	logScopedPublicationFailure(ctx, "seal_input", time.Now(), causes, -1)
	denied := false
	for _, err := range cause {
		denied = denied || errors.Is(err, access.ErrForbidden) || errors.Is(err, access.ErrUnauthorized) ||
			access.IsNonTimeoutWebKnowledgeCoverageFailure(err)
	}
	if denied || access.IsWebKnowledgeAuthorizationDenial(causes) {
		m.stream.pendingInputDenied.Store(true)
		m.stream.pendingInputFailure.Store(false)
	}
	if !m.stream.pendingInputDenied.Load() && errors.Is(causes, answerwindow.ErrPendingInput) {
		m.stream.pendingInputFailure.Store(true)
	}
	// Only a pending frame cancelled by its own verified phase timer can
	// leave the authorization parent alive for the existing bounded finalizer.
	var phaseErr error
	for _, cause := range cause {
		if cause == nil {
			continue
		}
		err := cause
		if !eventbus.IsUncommittedPhaseDeadline(err) {
			phaseErr = nil
			break
		}
		phaseErr = err
	}
	if phaseErr != nil && !denied {
		return phaseErr
	}
	var failure *types.MessageExecutionTerminal
	failureErr := access.ErrForbidden
	trustedParentDeadline := !denied && eventbus.IsParentPublicationDeadline(ctx, causes)
	trustedSynthesisDeadline := !denied && eventbus.IsSynthesisEvidenceDeadline(ctx, causes)
	trustedOverallReadDeadline := !denied && eventbus.IsOverallPublicationReadDeadline(ctx, causes)
	if trustedParentDeadline {
		failureErr = causes
		failure = &types.MessageExecutionTerminal{
			State: types.MessageExecutionTerminalStateFailed, Code: "deadline_exceeded",
			Stage: "agent_execution", StopReason: "overall_deadline", DeadlineOrigin: "parent",
		}
	}
	if trustedSynthesisDeadline {
		failureErr = causes
		failure = &types.MessageExecutionTerminal{
			State: types.MessageExecutionTerminalStateFailed, Code: "synthesis_failed",
			Stage: "final_answer", StopReason: "synthesis_failed", DeadlineOrigin: "synthesis",
		}
	}
	if trustedOverallReadDeadline {
		failureErr = causes
		failure = &types.MessageExecutionTerminal{
			State: types.MessageExecutionTerminalStateFailed, Code: "deadline_exceeded",
			Stage: "agent_execution", StopReason: "overall_deadline", DeadlineOrigin: "retrieval_overall",
		}
	}
	if failure == nil && providerDeadline && !denied {
		failureErr = causes
		failure = &types.MessageExecutionTerminal{
			State: types.MessageExecutionTerminalStateFailed, Code: "deadline_exceeded",
			Stage: "agent_execution", StopReason: "retrieval_deadline", DeadlineOrigin: "retrieval_child",
		}
	}
	for _, err := range cause {
		// Only an explicit strict Web coverage timeout (or a typed web search
		// timeout) is attributed to web_search_budget. A bare
		// context.DeadlineExceeded from a frame check or a DB read is not a
		// web search timeout and keeps the access_denied default below.
		if failure == nil && !denied && err != nil && access.IsWebKnowledgeCoverageTimeout(err) {
			failure = &types.MessageExecutionTerminal{
				State: types.MessageExecutionTerminalStateFailed, Code: "coverage_timeout",
				Stage: "agent_execution", StopReason: "coverage_timeout",
				DeadlineOrigin: "web_search_budget",
			}
			break
		}
	}
	if failure == nil {
		failure = &types.MessageExecutionTerminal{
			State: types.MessageExecutionTerminalStateFailed, Code: "access_denied",
			Stage: "agent_execution", StopReason: "access_denied",
		}
	}
	clearCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	clearStarted := time.Now()
	err := service.ClearMessageEvidence(clearCtx, session, message)
	logScopedProofClear(ctx, clearStarted, err)
	var stateErr error
	stateConfirmed := true
	if confirmClear {
		stateConfirmed, stateErr = canPublishScopedFailure(clearCtx, service, session, message, err)
	}
	blocked := confirmClear && !stateConfirmed && (err == nil || stateErr == nil)
	// The read above may block. Choose the terminal only afterwards, under
	// the controller's local commit lock shared with a concurrent guard Reject.
	commit := func(controlErr error) {
		if providerDeadline && !eventbus.IsEvidenceProviderPhaseDeadline(ctx, cause[0]) {
			failureErr = access.ErrForbidden
			failure = &types.MessageExecutionTerminal{
				State: types.MessageExecutionTerminalStateFailed, Code: "access_denied",
				Stage: "agent_execution", StopReason: "access_denied",
			}
		}
		if controlErr != nil && controlErr != context.DeadlineExceeded {
			failureErr = access.ErrForbidden
			failure = &types.MessageExecutionTerminal{
				State: types.MessageExecutionTerminalStateFailed, Code: "access_denied",
				Stage: "agent_execution", StopReason: "access_denied",
			}
			if access.IsWebKnowledgeAuthorizationDenial(controlErr) ||
				access.IsNonTimeoutWebKnowledgeCoverageFailure(controlErr) {
				m.stream.pendingInputDenied.Store(true)
				m.stream.pendingInputFailure.Store(false)
			} else if !m.stream.pendingInputDenied.Load() && errors.Is(controlErr, answerwindow.ErrPendingInput) {
				m.stream.pendingInputFailure.Store(true)
			}
		}
		if !blocked {
			m.stream.proofSealed = true
			m.stream.setFailureTerminal(failure)
		}
	}
	if window := answerwindow.FromContext(ctx); window != nil {
		window.CommitFailure(commit)
	} else {
		commit(nil)
	}
	if blocked {
		return errors.Join(failureErr, err, stateErr)
	}
	if m.stream.cancel != nil {
		m.stream.cancel()
	}
	frame := interfaces.StreamEvent{
		Type: types.ResponseTypeError, Content: scopedStreamErrorMessage(failure), Done: true, Timestamp: time.Now(),
		Data: map[string]interface{}{"failure": m.stream.getFailureTerminal()},
	}
	if confirmClear && err != nil {
		frame.Data[scopedClearUnconfirmed] = true
	}
	appendErr := m.appendMeasured(clearCtx, session, message, frame)
	if err != nil || stateErr != nil || appendErr != nil {
		return errors.Join(failureErr, err, stateErr, appendErr)
	}
	return failureErr
}

// A nil clear result can also mean that final persistence won the row lock.
// Read the metadata after that transaction, within the same cleanup budget.
// A completed row cannot subsequently be promoted from cleared to verified.
func canPublishScopedFailure(ctx context.Context, service interfaces.MessageStreamEvidenceService,
	session, message string, clearErr error,
) (bool, error) {
	row, err := service.GetMessageStreamAuth(ctx, session, message)
	if err != nil {
		return false, err
	}
	if !matchesScopedStream(row, session, message) {
		return false, access.ErrForbidden
	}
	if row.IsCompleted {
		return !row.ExecutionContext.KnowledgeEvidenceVerified, nil
	}
	// Preserve bounded failure delivery on a known pending row when clear
	// failed. A reported successful clear must have sealed the row.
	return clearErr != nil, nil
}

func matchesScopedStream(row *types.Message, session, message string) bool {
	return access.IsScopedMessage(row) && row.ID == message && row.SessionID == session && row.Role == "assistant"
}

// safeFailureTerminalValue normalizes a whitelisted terminal carried in event
// data. Raw provider text, extra keys and source content are discarded.
func safeFailureTerminalValue(raw interface{}) *types.MessageExecutionTerminal {
	switch value := raw.(type) {
	case *types.MessageExecutionTerminal:
		return types.CloneMessageExecutionTerminal(value)
	case types.MessageExecutionTerminal:
		return types.CloneMessageExecutionTerminal(&value)
	case map[string]interface{}:
		serialized, err := json.Marshal(value)
		if err != nil {
			return nil
		}
		var terminal types.MessageExecutionTerminal
		if json.Unmarshal(serialized, &terminal) != nil {
			return nil
		}
		return types.CloneMessageExecutionTerminal(&terminal)
	default:
		return nil
	}
}

// safeScopedErrorData keeps only the whitelisted failure terminal on an SSE
// error event; raw provider text and all other data are discarded.
func safeScopedErrorData(data map[string]interface{}) map[string]interface{} {
	if data == nil {
		return nil
	}
	terminal := safeFailureTerminalValue(data["failure"])
	if terminal == nil {
		return nil
	}
	return map[string]interface{}{"failure": terminal}
}

// safeStopFailureTerminal returns the normalized safe cancellation terminal for
// a user-requested stop. It never carries raw provider errors or source text.
func safeStopFailureTerminal() *types.MessageExecutionTerminal {
	return types.NormalizeMessageExecutionTerminal(&types.MessageExecutionTerminal{
		State: types.MessageExecutionTerminalStateFailed, Code: "cancelled",
		Stage: "agent_execution", StopReason: "parent_cancelled", DeadlineOrigin: "parent",
	})
}

// stopFailureTerminal derives the safe terminal for a stop event. A whitelisted
// cancellation terminal supplied on the event is retained; anything else falls
// back to the fixed cancellation metadata.
func stopFailureTerminal(data map[string]interface{}) *types.MessageExecutionTerminal {
	if data != nil {
		if terminal := safeFailureTerminalValue(data["failure"]); terminal != nil &&
			terminal.Code != "unknown" {
			return terminal
		}
	}
	return safeStopFailureTerminal()
}

// safeStopStreamData keeps only the safe cancellation terminal and fixed reason
// on a stop frame. Older producers that emitted no failure still receive the
// default cancellation terminal instead of a success-looking stop frame.
func safeStopStreamData(data map[string]interface{}) map[string]interface{} {
	terminal := stopFailureTerminal(data)
	out := map[string]interface{}{"failure": terminal, "reason": "user_requested"}
	if data != nil {
		if value, ok := data["session_id"].(string); ok && value != "" {
			out["session_id"] = value
		}
		if value, ok := data["message_id"].(string); ok && value != "" {
			out["message_id"] = value
		}
	}
	return out
}

// safeStreamFailureTerminal extracts only whitelisted diagnostics from an error
// event. Raw provider text and source content are never copied.
func safeStreamFailureTerminal(
	event interfaces.StreamEvent, fallbackCode string,
) *types.MessageExecutionTerminal {
	stage := "agent_execution"
	stopReason := ""
	deadlineOrigin := ""
	if event.Data != nil {
		if value, ok := event.Data["stage"].(string); ok && value != "" {
			stage = value
		}
		if value, ok := event.Data["stop_reason"].(string); ok {
			stopReason = value
		}
		if value, ok := event.Data["deadline_origin"].(string); ok {
			deadlineOrigin = value
		}
	}
	code := fallbackCode
	if code == "" {
		code = "execution_error"
	}
	if stage == "message_persistence" {
		code = "persistence_error"
	}
	return types.NormalizeMessageExecutionTerminal(&types.MessageExecutionTerminal{
		State: types.MessageExecutionTerminalStateFailed, Code: code, Stage: stage,
		StopReason: stopReason, DeadlineOrigin: deadlineOrigin,
	})
}
