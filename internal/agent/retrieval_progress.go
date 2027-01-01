package agent

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/modelcontext"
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
	retrievalStopCoverageTimeout   retrievalStopReason = "coverage_timeout"
	retrievalStopGenerationReserve retrievalStopReason = "generation_reserve"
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
	seen           map[string]retrievalEvidenceEntry
	seenCount      int
	noEvidence     int

	recent              []retrievalObservation
	lastBatch           [sha256.Size]byte
	identical           int
	cyclic              int
	repeatNotified      bool
	convergenceNotified bool
	pendingNotice       string

	stopReason             retrievalStopReason
	accessDenied           error
	completeSearchEvidence bool
	reserveDecisionDone    bool
	reserveFollowupDone    bool
	decisionDeadline       time.Time
}

// reserveGeneration applies only to completed built-in searches with body
// evidence and a distinct final-generation phase. If a shorter caller clips
// both phases to the same deadline, a successful search cannot turn the whole
// remaining tool budget into a synthesis window. Failed, paginated, truncated
// and metadata-only batches retain their existing scheduling.
func (p *retrievalProgress) reserveGeneration(now time.Time) bool {
	budgets := p.budgets.resolved()
	reserveAt := p.overallDeadline().Add(-budgets.synthesis)
	decisionAt := p.retrievalDeadline().Add(-budgets.synthesis / 2)
	if reserveAt.Equal(p.retrievalDeadline()) && decisionAt.After(p.started) {
		// With the default 180/60/240 windows, waiting for the final 60s
		// also exhausts retrieval: no tool-capable decision can run. Reserve
		// half a synthesis window before that hard boundary for the existing
		// bounded decision and any required read. This changes admission only;
		// retrieval, synthesis and overall deadlines are never extended.
		// A longer post-retrieval window already covers synthesis in full;
		// it must not preempt ordinary rounds or error recovery. A synthesis
		// window larger than retrieval cannot justify reserving before start.
		reserveAt = decisionAt
	}
	return p.active() && p.completeSearchEvidence && p.accessDenied == nil &&
		!p.exhausted(now) &&
		p.overallDeadline().After(p.retrievalDeadline()) &&
		p.overallDeadline().After(now) &&
		!now.Before(reserveAt)
}

func completeSearchBatch(calls []types.ToolCall) bool {
	if len(calls) == 0 {
		return false
	}
	for _, call := range calls {
		if call.Name != "search_knowledge" || call.Result == nil || !call.Result.Success {
			return false
		}
		data := call.Result.Data
		for _, key := range []string{"partial_failures", "omitted_for_budget", "mode_fallbacks"} {
			if _, ok := data[key]; ok {
				return false
			}
		}
		for _, key := range []string{"truncated", "has_more", "incomplete", "rerank_degraded"} {
			if value, ok := data[key]; ok && value != false {
				return false
			}
		}
		if value, ok := data["next_offset"]; ok && value != nil {
			return false
		}
		if requested, ok := data["requested_mode"]; ok {
			requestedMode, valid := requested.(string)
			mode, modeValid := data["mode"].(string)
			if !valid || !modeValid || requestedMode != mode {
				return false
			}
		}
		if outcome, ok := data["rerank_outcome"]; ok && outcome != string(types.RerankOutcomeOK) {
			return false
		}
		entries, _ := retrievalEvidenceEntries(call)
		if len(entries) == 0 {
			return false
		}
		rows := retrievalRows(data["results"])
		if len(rows) == 0 {
			return false
		}
		for _, row := range rows {
			if strings.TrimSpace(retrievalString(row, "content")) == "" {
				return false
			}
		}
	}
	return true
}

// completeGenerationFollowup is the existing bounded decision's result
// contract. Preserving scheduling credit must not weaken that contract or
// classify a read as a search (or as a completed answer).
func completeGenerationFollowup(call types.ToolCall) bool {
	if call.Result == nil || !call.Result.Success {
		return false
	}
	if call.Name == "search_knowledge" && !completeSearchBatch([]types.ToolCall{call}) {
		return false
	}
	if call.Name == "read_document" {
		hasBody := strings.TrimSpace(retrievalString(call.Result.Data, "content")) != ""
		for _, row := range retrievalRows(call.Result.Data["chunks"]) {
			hasBody = hasBody || strings.TrimSpace(retrievalString(row, "content")) != ""
		}
		if !hasBody {
			return false
		}
	}
	for _, key := range []string{
		"incomplete", "truncated", "has_more", "partial_failures",
		"omitted_for_budget", "next_offset", "next_page",
	} {
		if value, exists := call.Result.Data[key]; exists && value != nil && value != false {
			return false
		}
	}
	return true
}

// completeRequiredReadBatch can only preserve prior complete-search credit.
// It accepts a single, whole-document read tied to an already observed KB/doc
// namespace. Unknown shapes, pages, mixed batches and unrelated reads fail
// closed. These are scheduling observations, never reusable authorization.
func (p *retrievalProgress) completeRequiredReadBatch(calls []types.ToolCall) bool {
	if !p.completeSearchEvidence || p.accessDenied != nil || len(calls) != 1 ||
		p.seenCount >= maxRetrievalSeenIdentities {
		return false
	}
	call := calls[0]
	if call.Name != "read_document" || call.Target != nil ||
		!completeGenerationFollowup(call) || call.Result.Error != "" {
		return false
	}
	data := call.Result.Data
	if retrievalString(data, "display_type") != "knowledge_chunks_list" {
		return false
	}
	for _, key := range []string{
		"partial_failures", "omitted_for_budget", "mode_fallbacks", "next_offset", "requested_mode",
		"focus_chunk_id", "single_chunk", "faq_id", "faq_question", "query", "match_count",
	} {
		if _, exists := data[key]; exists {
			return false
		}
	}
	for _, key := range []string{
		"incomplete", "truncated", "has_more", "rerank_degraded", "coverage_incomplete",
		"coverage_timeout", "access_denied", "acl_denied",
	} {
		if value, exists := data[key]; exists && value != false {
			return false
		}
	}
	if value, exists := data["rerank_outcome"]; exists && value != string(types.RerankOutcomeOK) {
		return false
	}
	for _, params := range []map[string]any{call.Args, data} {
		if value, exists := params["query"]; exists {
			query, ok := value.(string)
			if !ok || strings.TrimSpace(query) != "" {
				return false
			}
		}
		for _, key := range []string{"offset", "context"} {
			if value, exists := params[key]; exists && !retrievalCountMatches(value, 0) {
				return false
			}
		}
	}
	if value, exists := call.Args["regex"]; exists && value != false {
		return false
	}
	// Only readPage emits this explicit first-page envelope. Chunk-focus and
	// query results can have the same counts while omitting searched chunks.
	if !retrievalCountMatches(data["page"], 1) || !retrievalCountMatches(data["offset"], 0) {
		return false
	}
	documentID, requestID := retrievalString(data, "knowledge_id"), retrievalString(call.Args, "id")
	document := retrievalMapValue(data["document"])
	rows := retrievalRows(data["chunks"])
	pageSize, knownPageSize := retrievalCount(data["page_size"])
	if documentID == "" || requestID != documentID || strings.ContainsRune(documentID, '\x00') ||
		retrievalString(document, "knowledge_id") != documentID || len(rows) == 0 ||
		!knownPageSize || pageSize < len(rows) ||
		!retrievalCountMatches(data["total_chunks"], len(rows)) ||
		!retrievalCountMatches(data["fetched_chunks"], len(rows)) ||
		!retrievalCountMatches(document["chunk_count"], len(rows)) {
		return false
	}
	kbID := ""
	chunks := make(map[string]types.ChunkType, len(rows))
	for _, row := range rows {
		chunkID, kind := requiredReadChunkIdentity(row)
		rowKB, aliasKB := retrievalString(row, "knowledge_base_id"), retrievalString(row, "knowledge_base")
		if rowKB != "" && aliasKB != "" && rowKB != aliasKB {
			return false
		}
		rowKB = firstNonEmptyString(rowKB, aliasKB)
		if rowKB == "" || strings.ContainsRune(rowKB, '\x00') ||
			(kbID != "" && rowKB != kbID) || retrievalString(row, "knowledge_id") != documentID ||
			chunkID == "" || chunks[chunkID] != "" || retrievalString(row, "content") == "" {
			return false
		}
		if value, exists := row["role"]; exists && value != "" {
			return false
		}
		if _, exists := row["match_snippet"]; exists {
			return false
		}
		kbID, chunks[chunkID] = rowKB, kind
	}
	for _, metadata := range []map[string]any{data, document} {
		for _, key := range []string{"knowledge_base_id", "knowledge_base"} {
			if value, exists := metadata[key]; exists && value != kbID {
				return false
			}
		}
	}
	// This lookup occurs before observing this batch: the read cannot invent
	// its own association. Lost credit is never restored by later results.
	prefix := "chunk\x00" + kbID + "\x00" + documentID + "\x00"
	linked := false
	for key, entry := range p.seen {
		if strings.HasPrefix(key, prefix) {
			linked = true
			if entry.reserveChunkType == "" || chunks[strings.TrimPrefix(key, prefix)] != entry.reserveChunkType {
				return false
			}
		}
	}
	return linked
}

// Search and read results expose the same underlying chunk ID as faq_id for
// FAQ rows and chunk_id for text rows. Reserve credit requires the field
// belonging to the declared type and an unambiguous identity.
func requiredReadChunkIdentity(row map[string]any) (string, types.ChunkType) {
	kind := retrievalString(row, "chunk_type")
	field, other := "chunk_id", "faq_id"
	switch kind {
	case types.ChunkTypeText:
	case types.ChunkTypeFAQ:
		field, other = other, field
	default:
		return "", ""
	}
	_, hasOther := row[other]
	_, hasGenericID := row["id"]
	id := retrievalString(row, field)
	if hasOther || hasGenericID || id == "" || strings.ContainsRune(id, '\x00') {
		return "", ""
	}
	return id, kind
}

func retrievalCountMatches(value any, want int) bool {
	count, ok := retrievalCount(value)
	return ok && count == want
}

func retrievalCount(value any) (int, bool) {
	encoded, err := json.Marshal(value)
	var count int
	if err != nil || string(encoded) == "null" || json.Unmarshal(encoded, &count) != nil {
		return 0, false
	}
	return count, true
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
			p.completeSearchEvidence = false
			return
		}
	}
	if p.started.IsZero() {
		p.started = now
		p.phase = retrievalPhaseRetrieve
		p.seen = make(map[string]retrievalEvidenceEntry)
		if !parentDeadline.IsZero() || p.parentDeadline.IsZero() {
			p.parentDeadline = parentDeadline
		}
	}
}

func (p *retrievalProgress) markSynthesisStarted() {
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

// synthesisBudgetFields reports relative phase timing and the effective
// limiting boundary. The terminal's synthesis category alone cannot tell a
// synthesis cap from an overall cap. No prompt, source or answer is included.
func (p *retrievalProgress) synthesisBudgetFields(now, deadline, parent time.Time) map[string]interface{} {
	budgets := p.budgets.resolved()
	if !p.parentDeadline.IsZero() && (parent.IsZero() || p.parentDeadline.Before(parent)) {
		parent = p.parentDeadline
	}
	overall := p.started.Add(budgets.overall)
	limit := "synthesis"
	if !overall.After(deadline) {
		limit = "overall"
	}
	if !parent.IsZero() && !parent.After(deadline) {
		limit = "parent"
	}
	fields := map[string]interface{}{
		"retrieval_elapsed_ms":   p.elapsed(now).Milliseconds(),
		"retrieval_remaining_ms": p.retrievalDeadline().Sub(now).Milliseconds(),
		"synthesis_budget_ms":    budgets.synthesis.Milliseconds(),
		"overall_remaining_ms":   overall.Sub(now).Milliseconds(),
		"effective_remaining_ms": deadline.Sub(now).Milliseconds(),
		"deadline_limit":         limit,
	}
	if !parent.IsZero() {
		fields["parent_remaining_ms"] = parent.Sub(now).Milliseconds()
	}
	return fields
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
		// budget fallback over cached evidence. A coverage timeout keeps its
		// distinct stop reason so it is not reported as access_denied.
		if errors.Is(p.accessDenied, access.ErrWebKnowledgeCoverageTimeout) ||
			access.IsWebKnowledgeCoverageTimeout(p.accessDenied) {
			return retrievalStopCoverageTimeout
		}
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
		if reason == retrievalStopGenerationReserve {
			if hard := p.stopReasonAt(now); hard != retrievalStopNone {
				reason = hard
			}
		}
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
			p.completeSearchEvidence = false
			return
		}
	}

	preserveReadCredit := p.completeRequiredReadBatch(calls)
	p.calls += len(calls)
	p.completeSearchEvidence = (p.calls == len(calls) || p.completeSearchEvidence) &&
		(completeSearchBatch(calls) || preserveReadCredit)
	progress := false
	evidenceTracked := false
	for _, call := range calls {
		p.observeAccessDenied(call)
		entries, trackable := retrievalEvidenceEntries(call)
		if trackable {
			evidenceTracked = true
		}
		for _, entry := range entries {
			if p.markIdentity(entry) {
				progress = true
			}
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
		// The first batch of a new-evidence streak counts as occurrence one,
		// matching upstream's identical boundary that includes the first
		// observation. Only the repetition/cyclic streaks reset.
		p.identical = 1
		p.cyclic = 0
		p.noEvidence = 0
		p.repeatNotified = false
	} else if evidenceTracked || allRepeated {
		p.noEvidence++
	} else {
		p.noEvidence = 0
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

func (p *retrievalProgress) markIdentity(entry retrievalEvidenceEntry) bool {
	if p.seen == nil {
		p.seen = make(map[string]retrievalEvidenceEntry)
	}
	if previous, ok := p.seen[entry.key]; ok {
		// A later row cannot resolve an ambiguous or conflicting prior type.
		if previous.reserveChunkType != entry.reserveChunkType {
			entry.reserveChunkType = ""
		}
		if previous == entry {
			return false
		}
		p.seen[entry.key] = entry
		return previous.visible != entry.visible
	}
	if p.seenCount >= maxRetrievalSeenIdentities {
		return false
	}
	p.seen[entry.key] = entry
	p.seenCount++
	return true
}

func (p *retrievalProgress) observeAccessDenied(call types.ToolCall) {
	if call.Result == nil || call.Result.Success {
		return
	}
	err := classifyRetrievalAccessError(call.Result.Error)
	if err == nil {
		return
	}
	// A real authorization denial or non-timeout coverage failure is sticky:
	// a later or earlier coverage timeout must never overwrite it.
	if isNonTimeoutAccessDenied(err) {
		p.accessDenied = err
		return
	}
	if p.accessDenied == nil || !isNonTimeoutAccessDenied(p.accessDenied) {
		p.accessDenied = err
	}
}

// isNonTimeoutAccessDenied reports an authorization/ACL denial or an explicit
// non-timeout coverage failure that always takes precedence over a coverage
// timeout in the recorded retrieval failure.
func isNonTimeoutAccessDenied(err error) bool {
	if err == nil {
		return false
	}
	return access.IsWebKnowledgeAuthorizationDenial(err) ||
		access.IsNonTimeoutWebKnowledgeCoverageFailure(err) ||
		errors.Is(err, access.ErrForbidden) || errors.Is(err, access.ErrUnauthorized)
}

func classifyRetrievalAccessError(message string) error {
	msg := strings.ToLower(strings.TrimSpace(message))
	if msg == "" {
		return nil
	}
	// A tool selection outside the turn's Agent or @mention scope can be
	// corrected in an ordinary round. The failed batch already drops reserve credit.
	// Real authorization/ACL denial markers win over any timeout wording that
	// may appear alongside them (for example a joined error message).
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
	if strings.Contains(msg, strings.ToLower(access.ErrWebKnowledgeCoverageTimeout.Error())) ||
		strings.Contains(msg, "coverage timed out") {
		return access.ErrWebKnowledgeCoverageTimeout
	}
	if strings.Contains(msg, strings.ToLower(access.ErrWebKnowledgeCoverageIncomplete.Error())) ||
		strings.Contains(msg, "coverage is incomplete") {
		// The public message is shared by timeout and authorization coverage
		// failures; a deadline cause in the same text identifies a timeout.
		if strings.Contains(msg, "deadline exceeded") || strings.Contains(msg, "timed out") {
			return access.ErrWebKnowledgeCoverageTimeout
		}
		return access.ErrWebKnowledgeCoverageIncomplete
	}
	return nil
}

// retrievalEvidenceEntry is one evidence row observed by the model: its
// namespaced identity (category + KB + document/chunk IDs) and a digest of the
// exact model-visible projection produced by the shared renderer. Invisible
// fields cannot change the digest, while any rendered change (including
// deep-read match snippets and role annotations) does.
type retrievalEvidenceEntry struct {
	key              string
	visible          [sha256.Size]byte
	reserveChunkType types.ChunkType
}

// retrievalEvidenceEntries extracts namespaced evidence entries from one
// successful retrieval result and renders each row through the same
// model-context renderer the model actually sees. trackable reports that the
// result is evidence-shaped (even when it contains no rows), so an empty or
// repeated page still counts as a no-progress round.
func retrievalEvidenceEntries(call types.ToolCall) (entries []retrievalEvidenceEntry, trackable bool) {
	if call.Result == nil || !call.Result.Success || call.Result.Data == nil {
		return nil, false
	}
	data := call.Result.Data
	display := retrievalString(data, "display_type")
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
	docInfo := retrievalMapValue(data["document"])

	add := func(category, kbID, knowledgeID, chunkID string, row map[string]any, doc map[string]any) {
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
		case "document_header":
			// The visible read_document document header is a distinct identity
			// from the list_documents row entry: the two render different fields
			// and must not overwrite each other's digest when alternating.
			if knowledgeID == "" {
				return
			}
			key = "document_header\x00" + kbID + "\x00" + knowledgeID
		case "chunk":
			if chunkID == "" {
				return
			}
			key = "chunk\x00" + kbID + "\x00" + knowledgeID + "\x00" + chunkID
		default:
			return
		}
		visibleText := renderRetrievalRow(call.Name, display, data, row, doc)
		h := sha256.New()
		h.Write([]byte(key))
		h.Write([]byte{0})
		h.Write([]byte(visibleText))
		var digest [sha256.Size]byte
		copy(digest[:], h.Sum(nil))
		entry := retrievalEvidenceEntry{key: key, visible: digest}
		if category == "chunk" {
			if id, kind := requiredReadChunkIdentity(row); id == chunkID {
				entry.reserveChunkType = kind
			}
		}
		entries = append(entries, entry)
	}

	switch display {
	case "":
		// Older or direct callers may omit display_type; infer the payload
		// shape the same way the renderer's callers describe it.
		switch {
		case data["documents"] != nil || data["document"] != nil:
			display = "document_info"
		case data["chunks"] != nil:
			display = "knowledge_chunks_list"
		case data["results"] != nil:
			display = "search_results"
		case data["chunk_results"] != nil:
			display = "grep_results"
		}
	}
	switch display {
	case "document_info":
		rows := retrievalRows(data["documents"])
		if len(rows) == 0 && len(data) == 0 {
			break
		}
		trackable = true
		for _, row := range rows {
			kbID := firstNonEmptyString(retrievalString(row, "knowledge_base_id"),
				retrievalString(row, "knowledge_base"), defaultKB)
			add("document", kbID, retrievalString(row, "knowledge_id"), "", row, nil)
		}
	case "knowledge_chunks_list":
		trackable = true
		if len(docInfo) > 0 {
			// The production renderer shows the document header even when no
			// chunk is returned (empty document or zero-match query), so a
			// distinct visible document header is evidence. Its identity never
			// reads request parameters such as query/offset.
			docKnowledgeID := firstNonEmptyString(retrievalString(docInfo, "knowledge_id"),
				retrievalString(data, "knowledge_id"))
			docKBID := firstNonEmptyString(retrievalString(docInfo, "knowledge_base_id"),
				retrievalString(docInfo, "knowledge_base"), kbByKnowledge[docKnowledgeID], defaultKB)
			add("document_header", docKBID, docKnowledgeID, "", nil, docInfo)
		}
		for _, row := range retrievalRows(data["chunks"]) {
			kbID := firstNonEmptyString(retrievalString(row, "knowledge_base_id"),
				retrievalString(row, "knowledge_base"))
			chunkID := firstNonEmptyString(retrievalString(row, "chunk_id"),
				retrievalString(row, "faq_id"), retrievalString(row, "id"))
			add("chunk", kbID, retrievalString(row, "knowledge_id"), chunkID, row, docInfo)
		}
	case "search_results":
		trackable = true
		for _, row := range retrievalRows(data["results"]) {
			kbID := firstNonEmptyString(retrievalString(row, "knowledge_base_id"),
				retrievalString(row, "knowledge_base"), defaultKB)
			chunkID := firstNonEmptyString(retrievalString(row, "chunk_id"),
				retrievalString(row, "faq_id"), retrievalString(row, "id"))
			add("chunk", kbID, retrievalString(row, "knowledge_id"), chunkID, row, nil)
		}
	case "grep_results":
		trackable = true
		for _, row := range retrievalRows(data["chunk_results"]) {
			kbID := firstNonEmptyString(retrievalString(row, "knowledge_base_id"),
				retrievalString(row, "knowledge_base"), defaultKB)
			chunkID := firstNonEmptyString(retrievalString(row, "chunk_id"),
				retrievalString(row, "faq_id"), retrievalString(row, "id"))
			add("chunk", kbID, retrievalString(row, "knowledge_id"), chunkID, row, nil)
		}
	default:
		// Shapes without a recognized display contract are not evidence rows.
		return nil, false
	}
	// Any data map carrying a recognized evidence field (even with zero rows)
	// is usable for tracking an empty repeated page as no progress.
	return entries, trackable
}

// renderRetrievalRow renders a single evidence row through the production
// model-context renderer with an isolated registry, so the digest follows
// exactly the fields the model can see. Request parameters, pagination
// cursors and diagnostic telemetry never enter the projection because the
// renderer never reads them.
func renderRetrievalRow(
	toolName, display string, data, row, docInfo map[string]any,
) string {
	if display == "" {
		switch {
		case data["documents"] != nil:
			display = "document_info"
		case data["chunks"] != nil || data["document"] != nil:
			display = "knowledge_chunks_list"
		case data["results"] != nil:
			display = "search_results"
		case data["chunk_results"] != nil:
			display = "grep_results"
		}
	}
	single := map[string]any{"display_type": display}
	switch display {
	case "document_info":
		single["knowledge_base_id"] = retrievalString(data, "knowledge_base_id")
		single["documents"] = []map[string]any{row}
	case "knowledge_chunks_list":
		single["knowledge_id"] = firstNonEmptyString(
			retrievalString(row, "knowledge_id"), retrievalString(data, "knowledge_id"))
		single["knowledge_title"] = firstNonEmptyString(
			retrievalString(row, "knowledge_title"), retrievalString(data, "knowledge_title"))
		if row == nil {
			// Document-header-only projection: never pass query/offset/page
			// parameters, which the renderer would emit as request echoes.
			single["chunks"] = []map[string]any{}
			if len(docInfo) > 0 {
				single["document"] = docInfo
				single["knowledge_id"] = firstNonEmptyString(
					retrievalString(docInfo, "knowledge_id"), retrievalString(data, "knowledge_id"))
				single["knowledge_title"] = firstNonEmptyString(
					retrievalString(docInfo, "title"), retrievalString(data, "knowledge_title"))
			}
		} else {
			single["chunks"] = []map[string]any{row}
			if len(docInfo) > 0 {
				single["document"] = docInfo
			}
		}
	case "search_results":
		// The renderer labels the retrieval mode, so switching between
		// semantic/keyword-only modes would otherwise change row text without
		// any new evidence. Keep the visible content projection mode-neutral.
		single["mode"] = "semantic"
		single["results"] = []map[string]any{row}
	case "grep_results":
		single["chunk_results"] = []map[string]any{row}
	}
	registry := modelcontext.NewRegistry(true)
	return registry.ModelToolResultForTool(toolName, &types.ToolResult{Success: true, Data: single})
}

// retrievalResultDigest hashes the evidence entries returned by one call.
// Entries are sorted by namespaced key so batch row order is irrelevant, and
// the key contains the KB namespace so the same local IDs in different
// authorized KBs are distinct evidence. A repeated empty/evidence-shaped
// result yields a stable per-tool digest so it cannot masquerade as progress.
func retrievalResultDigest(name string, result *types.ToolResult) [sha256.Size]byte {
	if result == nil || !result.Success {
		return [sha256.Size]byte{}
	}
	entries, trackable := retrievalEvidenceEntries(types.ToolCall{Name: name, Result: result})
	if !trackable {
		registry := modelcontext.NewRegistry(true)
		return sha256.Sum256([]byte(registry.ModelToolResultForTool(name, result)))
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].key < entries[j].key })
	h := sha256.New()
	h.Write([]byte("evidence\x00" + name + "\x00"))
	for _, entry := range entries {
		h.Write([]byte(entry.key))
		h.Write([]byte{0})
		h.Write(entry.visible[:])
	}
	var digest [sha256.Size]byte
	copy(digest[:], h.Sum(nil))
	return digest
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
		result: retrievalResultDigest(call.Name, call.Result),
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
func (p *retrievalProgress) synthesisContext(
	parent context.Context,
	now time.Time,
) (context.Context, context.CancelFunc, bool) {
	if parent == nil || parent.Err() != nil {
		return nil, nil, false
	}
	deadline := p.synthesisDeadline(now)
	if !deadline.After(now) {
		return nil, nil, false
	}
	ctx, cancel := event.WithSynthesisPublicationDeadline(parent, deadline)
	return ctx, cancel, true
}
