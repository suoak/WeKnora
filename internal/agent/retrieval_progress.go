package agent

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
)

const (
	// maxRetrievalToolCalls is the hard resource boundary for one retrieval
	// turn. It is counted after each completed batch, so a parallel batch
	// issued just below the boundary may cross it; every call in that batch
	// still receives its provider tool-result pairing before the bounded
	// synthesis starts.
	maxRetrievalToolCalls = 24
	// retrievalSynthesisCalls is a one-time convergence notice threshold. It
	// never disables tools by itself: a turn that keeps finding new evidence
	// may continue past it until a hard boundary is reached.
	retrievalSynthesisCalls = 12
	// retrievalTurnBudget bounds the retrieval phase from just before the
	// first retrieval tool batch executes.
	retrievalTurnBudget = 180 * time.Second
	// retrievalSynthesisBudget bounds the single tool-free final synthesis.
	retrievalSynthesisBudget = 60 * time.Second
	// retrievalOverallBudget bounds retrieval plus synthesis from the same
	// start point.
	retrievalOverallBudget = 240 * time.Second

	// Thresholds adapted from Tencent/WeKnora PR #7036 (internal/agent/tool_loop.go,
	// merge 2b5d6b0c698e1c27ca07d4c757d0dd64a8425beb) for the four built-in
	// retrieval tools. Repeated identical batches notify at 3 and stop new
	// tools at 6; batches where every result repeated an earlier observation
	// (and rounds with no new evidence) notify at 4 and stop at 8. Upstream's
	// collaboration, suspension and pending-job semantics are not included.
	repeatedRetrievalRoundNoticeAt = 3
	maxRepeatedRetrievalRounds     = 6
	cyclicRetrievalRoundNoticeAt   = 4
	maxCyclicRetrievalRounds       = 8
	maxRetrievalRecentObservations = 64
	maxRetrievalSeenIdentities     = 4096

	retrievalConvergenceNotice = "Retrieval notice: 12 retrieval tool calls have been used. " +
		"Continue only if you have a concrete new lead; otherwise answer from the verified evidence " +
		"already obtained, cite its sources, and state what remains unverified. Do not repeat identical calls."
	retrievalRepeatNotice = "Retrieval notice: recent retrieval calls repeated or returned no new evidence. " +
		"Do not repeat the same calls or arguments with the same outcome. Try a different approach or " +
		"answer from the available evidence, explaining what remains unverified."
)

// retrievalPhase tracks the bounded retrieval state machine.
type retrievalPhase string

const (
	retrievalPhaseRetrieve   retrievalPhase = "retrieve"
	retrievalPhaseSynthesize retrievalPhase = "synthesize"
	retrievalPhaseFinished   retrievalPhase = "finished"
)

// retrievalStopReason distinguishes why new retrieval tools were stopped so
// diagnostics do not collapse progress, count and deadline outcomes.
type retrievalStopReason string

const (
	retrievalStopNone              retrievalStopReason = ""
	retrievalStopNoProgress        retrievalStopReason = "no_progress"
	retrievalStopCallLimit         retrievalStopReason = "call_limit"
	retrievalStopRetrievalDeadline retrievalStopReason = "retrieval_deadline"
	retrievalStopOverallDeadline   retrievalStopReason = "overall_deadline"
	retrievalStopMaxIterations     retrievalStopReason = "max_iterations"
	retrievalStopAccessDenied      retrievalStopReason = "access_denied"
)

type retrievalBudgets struct {
	retrieve  time.Duration
	synthesis time.Duration
	overall   time.Duration
}

func (b retrievalBudgets) resolved() retrievalBudgets {
	if b.retrieve <= 0 {
		b.retrieve = retrievalTurnBudget
	}
	if b.synthesis <= 0 {
		b.synthesis = retrievalSynthesisBudget
	}
	if b.overall <= 0 {
		b.overall = retrievalOverallBudget
	}
	return b
}

type retrievalObservation struct {
	call   [sha256.Size]byte
	result [sha256.Size]byte
}

// retrievalProgress measures progress by returned evidence identities and
// visible result changes, not by a model's changing search terms or request
// cursors. Any non-retrieval tool disables this detector for the rest of the
// turn while the caller's parent context and deadline remain in force.
type retrievalProgress struct {
	disabled bool
	phase    retrievalPhase
	budgets  retrievalBudgets

	started        time.Time
	parentDeadline time.Time
	calls          int
	seen           map[string][sha256.Size]byte
	seenCount      int
	noEvidence     int

	recent              []retrievalObservation
	lastBatch           [sha256.Size]byte
	identical           int
	cyclic              int
	repeatNotified      bool
	convergenceNotified bool
	pendingNotice       string

	stopReason         retrievalStopReason
	synthesisAttempted bool
	accessDenied       error
}

func isRetrievalToolName(name string) bool {
	switch name {
	case "search_knowledge", "grep_chunks", "read_document", "list_documents":
		return true
	default:
		return false
	}
}

func (p *retrievalProgress) active() bool {
	return !p.disabled && !p.started.IsZero()
}

// beginRound runs before a batch executes. It starts the retrieval clock at
// that point (not after the tools return) and disables the detector before
// execution when any call leaves the built-in retrieval workflow, so a mixed
// or external MCP batch never gains a longer deadline than its parent.
func (p *retrievalProgress) beginRound(calls []types.LLMToolCall, now time.Time, parentDeadline time.Time) {
	if p.disabled || len(calls) == 0 {
		return
	}
	for _, call := range calls {
		if !isRetrievalToolName(call.Function.Name) {
			p.disabled = true
			return
		}
	}
	if p.started.IsZero() {
		p.started = now
		p.phase = retrievalPhaseRetrieve
		p.seen = make(map[string][sha256.Size]byte)
		if !parentDeadline.IsZero() || p.parentDeadline.IsZero() {
			p.parentDeadline = parentDeadline
		}
	}
}

func (p *retrievalProgress) markSynthesisAttempted() {
	p.synthesisAttempted = true
	p.phase = retrievalPhaseSynthesize
}

func (p *retrievalProgress) markFinished() {
	p.phase = retrievalPhaseFinished
}

func (p *retrievalProgress) takeNotice() string {
	notice := p.pendingNotice
	p.pendingNotice = ""
	return notice
}

func (p *retrievalProgress) addNotice(notice string) {
	if p.pendingNotice == "" {
		p.pendingNotice = notice
		return
	}
	p.pendingNotice += "\n" + notice
}

func (p *retrievalProgress) elapsed(now time.Time) time.Duration {
	if p.started.IsZero() {
		return 0
	}
	return now.Sub(p.started)
}

func minDeadline(base, parent time.Time) time.Time {
	if !parent.IsZero() && parent.Before(base) {
		return parent
	}
	return base
}

func (p *retrievalProgress) retrievalDeadline() time.Time {
	budgets := p.budgets.resolved()
	return minDeadline(p.started.Add(budgets.retrieve), p.parentDeadline)
}

func (p *retrievalProgress) overallDeadline() time.Time {
	budgets := p.budgets.resolved()
	return minDeadline(p.started.Add(budgets.overall), p.parentDeadline)
}

// synthesisDeadline bounds the single tool-free synthesis by its own budget
// and by whatever remains of the overall window (including a shorter parent
// deadline captured at retrieval start).
func (p *retrievalProgress) synthesisDeadline(now time.Time) time.Time {
	budgets := p.budgets.resolved()
	deadline := now.Add(budgets.synthesis)
	if overall := p.overallDeadline(); overall.Before(deadline) {
		deadline = overall
	}
	return deadline
}

func (p *retrievalProgress) parentExpiredAt(now time.Time) bool {
	return !p.parentDeadline.IsZero() && !p.parentDeadline.After(now)
}

// stopReasonAt reports the first hard boundary reached at now without
// mutating recorded state. Precedence: recorded stop, call limit, no-progress
// loop, overall/retrieval deadlines.
func (p *retrievalProgress) stopReasonAt(now time.Time) retrievalStopReason {
	if !p.active() {
		return retrievalStopNone
	}
	if p.stopReason != retrievalStopNone {
		return p.stopReason
	}
	switch {
	case p.accessDenied != nil:
		// Source authorization or coverage failed closed: stop new tool work
		// and let the caller propagate the authorization error rather than a
		// budget fallback over cached evidence.
		return retrievalStopAccessDenied
	case p.calls >= maxRetrievalToolCalls:
		return retrievalStopCallLimit
	case p.identical >= maxRepeatedRetrievalRounds || p.cyclic >= maxCyclicRetrievalRounds ||
		p.noEvidence >= maxCyclicRetrievalRounds:
		return retrievalStopNoProgress
	case p.parentExpiredAt(now):
		return retrievalStopOverallDeadline
	case !p.overallDeadline().After(now):
		return retrievalStopOverallDeadline
	case !p.retrievalDeadline().After(now):
		return retrievalStopRetrievalDeadline
	}
	return retrievalStopNone
}

// exhausted reports whether retrieval must stop new tool access at now.
func (p *retrievalProgress) exhausted(now time.Time) bool {
	return p.stopReasonAt(now) != retrievalStopNone
}

// markStop records the first hard boundary reached at now. Reason overrides
// the time/count precedence when the caller already knows why it stopped.
func (p *retrievalProgress) markStop(now time.Time, reason retrievalStopReason) retrievalStopReason {
	if p.stopReason != retrievalStopNone {
		return p.stopReason
	}
	if reason != retrievalStopNone {
		p.stopReason = reason
		return p.stopReason
	}
	if detected := p.stopReasonAt(now); detected != retrievalStopNone {
		p.stopReason = detected
	}
	return p.stopReason
}

// observe records one completed tool batch. Progress requires a new evidence
// identity (category + knowledge base + document/chunk ID) or a visible change
// for an identity already seen. Failures, denials and results without a valid
// identity grant no progress.
func (p *retrievalProgress) observe(calls []types.ToolCall, now time.Time) {
	if p.disabled {
		return
	}
	if len(calls) == 0 {
		p.resetObservations()
		return
	}
	if p.started.IsZero() {
		names := make([]types.LLMToolCall, len(calls))
		for i, call := range calls {
			names[i].Function.Name = call.Name
		}
		p.beginRound(names, now, time.Time{})
		if p.disabled {
			return
		}
	}
	for _, call := range calls {
		if !isRetrievalToolName(call.Name) {
			p.disabled = true
			return
		}
	}

	p.calls += len(calls)
	progress := false
	evidenceTracked := false
	for _, call := range calls {
		p.observeAccessDenied(call)
		if evidenceResultTrackable(call) {
			evidenceTracked = true
		}
		if p.observeEvidence(call) {
			progress = true
		}
	}

	observations := make([]retrievalObservation, len(calls))
	allRepeated := true
	for i, call := range calls {
		obs := retrievalObservationForCall(call)
		observations[i] = obs
		if !p.seenObservation(obs) {
			allRepeated = false
		}
	}
	p.recent = append(p.recent, observations...)
	if len(p.recent) > maxRetrievalRecentObservations {
		p.recent = p.recent[len(p.recent)-maxRetrievalRecentObservations:]
	}

	round := sha256.New()
	for _, obs := range observations {
		round.Write(obs.call[:])
		round.Write(obs.result[:])
	}
	var signature [sha256.Size]byte
	round.Sum(signature[:0])
	if signature == p.lastBatch {
		// A batch whose ordered (call,result) signature repeats verbatim —
		// even a batch larger than the retained history window.
		p.identical++
	} else {
		p.lastBatch = signature
		p.identical = 1
	}

	// Cyclic/reordered batches count only consecutive batches whose every
	// observation already appeared earlier, matching upstream's repeated
	// streak (initial observations do not count toward the streak).
	if allRepeated {
		p.cyclic++
	} else {
		p.cyclic = 0
	}

	// Evidence-identity progress is an additional check for retrieval tools.
	// Only rounds whose successful results carry evidence-shaped Data take
	// part, so non-evidence tools reproduce upstream's identical/cyclic
	// off-by-one boundaries.
	if progress {
		p.noEvidence = 0
	} else if evidenceTracked || allRepeated {
		p.noEvidence++
	} else {
		p.noEvidence = 0
	}

	if progress {
		p.repeatNotified = false
	}
	if !p.repeatNotified &&
		(p.identical >= repeatedRetrievalRoundNoticeAt ||
			p.cyclic >= cyclicRetrievalRoundNoticeAt ||
			p.noEvidence >= cyclicRetrievalRoundNoticeAt) {
		p.repeatNotified = true
		p.addNotice(retrievalRepeatNotice)
	}
	if !p.convergenceNotified && p.calls >= retrievalSynthesisCalls {
		p.convergenceNotified = true
		p.addNotice(retrievalConvergenceNotice)
	}
}

// evidenceResultTrackable reports whether a call returned a successful
// structured evidence payload. Retrieval tools always include one of these
// fields (even when empty), so a repeated empty page or identical result is
// still measured as a no-new-evidence round; fake tools without Data keep the
// upstream identical/cyclic-only semantics.
func evidenceResultTrackable(call types.ToolCall) bool {
	if call.Result == nil || !call.Result.Success || call.Result.Data == nil {
		return false
	}
	for _, key := range []string{"documents", "document", "chunks", "results", "chunk_results"} {
		if _, ok := call.Result.Data[key]; ok {
			return true
		}
	}
	return false
}

func (p *retrievalProgress) resetObservations() {
	p.recent = nil
	p.lastBatch = [sha256.Size]byte{}
	p.identical = 0
	p.cyclic = 0
	p.noEvidence = 0
	p.repeatNotified = false
}

func (p *retrievalProgress) seenObservation(obs retrievalObservation) bool {
	for i := len(p.recent) - 1; i >= 0; i-- {
		if p.recent[i].call == obs.call {
			return p.recent[i].result == obs.result
		}
	}
	return false
}

func (p *retrievalProgress) markIdentity(key string, visible [sha256.Size]byte) bool {
	if p.seen == nil {
		p.seen = make(map[string][sha256.Size]byte)
	}
	if previous, ok := p.seen[key]; ok {
		if previous == visible {
			return false
		}
		p.seen[key] = visible
		return true
	}
	if p.seenCount >= maxRetrievalSeenIdentities {
		return false
	}
	p.seen[key] = visible
	p.seenCount++
	return true
}

func (p *retrievalProgress) observeAccessDenied(call types.ToolCall) {
	if call.Result == nil || call.Result.Success {
		return
	}
	if err := classifyRetrievalAccessError(call.Result.Error); err != nil {
		if p.accessDenied == nil || errors.Is(err, access.ErrWebKnowledgeCoverageIncomplete) {
			p.accessDenied = err
		}
	}
}

func classifyRetrievalAccessError(message string) error {
	msg := strings.ToLower(strings.TrimSpace(message))
	if msg == "" {
		return nil
	}
	if strings.Contains(msg, strings.ToLower(access.ErrWebKnowledgeCoverageIncomplete.Error())) ||
		strings.Contains(msg, "coverage is incomplete") {
		return access.ErrWebKnowledgeCoverageIncomplete
	}
	for _, marker := range []string{
		strings.ToLower(access.ErrForbidden.Error()),
		strings.ToLower(access.ErrUnauthorized.Error()),
		"knowledge access changed",
		"knowledge access cannot be verified",
		"tool unavailable for this knowledge scope",
	} {
		if strings.Contains(msg, marker) {
			return access.ErrForbidden
		}
	}
	return nil
}

func (p *retrievalProgress) observeEvidence(call types.ToolCall) bool {
	if call.Result == nil || !call.Result.Success || call.Result.Data == nil {
		return false
	}
	data := call.Result.Data
	defaultKB := retrievalString(data, "knowledge_base_id")
	kbByKnowledge := map[string]string{}
	for _, field := range []string{"chunks", "results", "chunk_results"} {
		for _, row := range retrievalRows(data[field]) {
			knowledgeID := retrievalString(row, "knowledge_id")
			kbID := firstNonEmptyString(retrievalString(row, "knowledge_base_id"),
				retrievalString(row, "knowledge_base"))
			if knowledgeID != "" && kbID != "" {
				kbByKnowledge[knowledgeID] = kbID
			}
		}
	}

	progress := false
	record := func(category, kbID, knowledgeID, chunkID string, row map[string]any) {
		knowledgeID = strings.TrimSpace(knowledgeID)
		chunkID = strings.TrimSpace(chunkID)
		kbID = strings.TrimSpace(kbID)
		if kbID == "" {
			kbID = kbByKnowledge[knowledgeID]
		}
		if kbID == "" {
			kbID = defaultKB
		}
		var key string
		switch category {
		case "document":
			if knowledgeID == "" {
				return
			}
			key = "document\x00" + kbID + "\x00" + knowledgeID
		case "chunk":
			if chunkID == "" {
				return
			}
			key = "chunk\x00" + kbID + "\x00" + knowledgeID + "\x00" + chunkID
		}
		if p.markIdentity(key, visibleRowDigest(row)) {
			progress = true
		}
	}

	if documentInfo := retrievalMapValue(data["document"]); len(documentInfo) > 0 {
		record("document",
			firstNonEmptyString(retrievalString(documentInfo, "knowledge_base_id"), defaultKB),
			retrievalString(documentInfo, "knowledge_id"), "", documentInfo)
	}
	for _, row := range retrievalRows(data["documents"]) {
		kbID := firstNonEmptyString(retrievalString(row, "knowledge_base_id"),
			retrievalString(row, "knowledge_base"), defaultKB)
		record("document", kbID, retrievalString(row, "knowledge_id"), "", row)
	}
	for _, field := range []string{"chunks", "results", "chunk_results"} {
		for _, row := range retrievalRows(data[field]) {
			kbID := firstNonEmptyString(retrievalString(row, "knowledge_base_id"),
				retrievalString(row, "knowledge_base"), defaultKB)
			chunkID := firstNonEmptyString(retrievalString(row, "chunk_id"),
				retrievalString(row, "faq_id"), retrievalString(row, "id"))
			record("chunk", kbID, retrievalString(row, "knowledge_id"), chunkID, row)
		}
	}
	return progress
}

func retrievalObservationForCall(call types.ToolCall) retrievalObservation {
	args := "{}"
	if len(call.Args) > 0 {
		if encoded, err := json.Marshal(call.Args); err == nil {
			args = string(encoded)
		}
	}
	if call.Result == nil || !call.Result.Success {
		// Failure diagnostics are noise: the same failed call keeps the same
		// identity regardless of changing request IDs or error text.
		return retrievalObservation{
			call: sha256.Sum256([]byte("failure\x00" + call.Name + "\x00" + args)),
		}
	}
	return retrievalObservation{
		call:   sha256.Sum256([]byte("success\x00" + call.Name + "\x00" + args)),
		result: visibleResultDigest(call.Result),
	}
}

// visibleResultDigest hashes only what the model can observe as evidence from
// a successful retrieval result. Request parameters, query-derived fields,
// pagination cursors and diagnostic telemetry are removed so changing a query
// or offset alone cannot look like progress. OutputFiles distinguishes nil
// (not inspected) from empty (inspected, none found); image blobs are hashed
// individually so base64 never lands in detector state.
func visibleResultDigest(result *types.ToolResult) [sha256.Size]byte {
	if result == nil || !result.Success {
		return [sha256.Size]byte{}
	}
	payload := map[string]any{"output_files": nil}
	if result.Data != nil {
		payload["data"] = filterRetrievalValue(result.Data, isRetrievalDataNoiseKey)
	} else {
		payload["output"] = result.Output
	}
	if result.OutputFiles != nil {
		payload["output_files"] = result.OutputFiles
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		encoded = []byte(fmt.Sprintf("%v", payload))
	}
	h := sha256.New()
	h.Write(encoded)
	for _, image := range result.Images {
		sum := sha256.Sum256([]byte(image))
		h.Write(sum[:])
	}
	var digest [sha256.Size]byte
	copy(digest[:], h.Sum(nil))
	return digest
}

func visibleRowDigest(row map[string]any) [sha256.Size]byte {
	filtered := filterRetrievalValue(row, isRetrievalRowNoiseKey)
	encoded, err := json.Marshal(filtered)
	if err != nil {
		encoded = []byte(fmt.Sprintf("%v", filtered))
	}
	return sha256.Sum256(encoded)
}

var retrievalNoiseKeys = map[string]bool{
	"trace_id": true, "traceid": true, "span_id": true, "spanid": true,
	"request_id": true, "requestid": true, "request-id": true,
	"call_id": true, "callid": true, "latency": true, "latency_ms": true,
	"duration": true, "duration_ms": true, "elapsed": true, "elapsed_ms": true,
	"took_ms": true, "timing": true, "timing_ms": true, "run_id": true,
	"server_time": true, "diagnostic": true, "diagnostics": true,
}

var retrievalDataNoiseKeys = map[string]bool{
	// Request parameters, pagination/cursor bookkeeping and query-derived
	// presentation fields do not represent new evidence.
	"query": true, "queries": true, "mode": true, "requested_mode": true,
	"knowledge_base_ids": true, "knowledge_base_id": true,
	"page": true, "page_size": true, "next_page": true,
	"offset": true, "next_offset": true,
	"requested_offset": true, "suggested_offset": true,
	"total_docs": true, "total_chunks": true, "fetched_chunks": true,
	"count": true, "match_count": true, "truncated": true, "single_chunk": true,
	"focus_chunk_id": true, "display_type": true,
	"source_query": true, "query_type": true, "match_type": true,
	"match_snippet": true, "matched_content": true, "score": true,
	"result_index": true, "rank": true, "role": true,
}

var retrievalRowNoiseKeys = map[string]bool{
	"score": true, "result_index": true, "rank": true,
	"source_query": true, "query_type": true, "match_type": true,
	"match_snippet": true, "matched_content": true, "role": true,
	"seq": true, "query": true, "page": true, "offset": true,
	"next_offset": true, "next_page": true, "page_size": true,
	"requested_offset": true, "suggested_offset": true,
}

func isRetrievalDataNoiseKey(key string) bool {
	lower := strings.ToLower(key)
	return retrievalNoiseKeys[lower] || retrievalDataNoiseKeys[lower]
}

func isRetrievalRowNoiseKey(key string) bool {
	lower := strings.ToLower(key)
	return retrievalNoiseKeys[lower] || retrievalRowNoiseKeys[lower]
}

func filterRetrievalValue(value any, drop func(string) bool) any {
	switch typed := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(typed))
		for key, item := range typed {
			if drop(key) {
				continue
			}
			out[key] = filterRetrievalValue(item, drop)
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for i, item := range typed {
			out[i] = filterRetrievalValue(item, drop)
		}
		return out
	case []map[string]any:
		out := make([]any, len(typed))
		for i, item := range typed {
			out[i] = filterRetrievalValue(item, drop)
		}
		return out
	default:
		encoded, err := json.Marshal(value)
		if err != nil {
			return value
		}
		var generic any
		if json.Unmarshal(encoded, &generic) != nil {
			return value
		}
		switch generic.(type) {
		case map[string]any, []any:
			return filterRetrievalValue(generic, drop)
		default:
			return generic
		}
	}
}

func retrievalMapValue(value any) map[string]any {
	switch typed := value.(type) {
	case map[string]any:
		return typed
	default:
		encoded, err := json.Marshal(value)
		if err != nil {
			return nil
		}
		var out map[string]any
		if json.Unmarshal(encoded, &out) != nil {
			return nil
		}
		return out
	}
}

func retrievalRows(value any) []map[string]any {
	if value == nil {
		return nil
	}
	if rows, ok := value.([]map[string]any); ok {
		return rows
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil
	}
	var rows []map[string]any
	if json.Unmarshal(encoded, &rows) != nil {
		return nil
	}
	return rows
}

func retrievalString(values map[string]any, key string) string {
	if values == nil {
		return ""
	}
	value, _ := values[key].(string)
	return strings.TrimSpace(value)
}

func firstNonEmptyString(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

// synthesisContext derives a bounded synthesis context from the still-valid
// parent context. It never derives from a cancelled retrieval context and
// never detaches from parent cancellation or authorization state.
func (p *retrievalProgress) synthesisContext(parent context.Context, now time.Time) (context.Context, context.CancelFunc, bool) {
	if parent == nil || parent.Err() != nil {
		return nil, nil, false
	}
	deadline := p.synthesisDeadline(now)
	if !deadline.After(now) {
		return nil, nil, false
	}
	ctx, cancel := context.WithDeadline(parent, deadline)
	return ctx, cancel, true
}
