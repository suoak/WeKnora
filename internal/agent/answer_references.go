package agent

import (
	"context"
	"html"
	"regexp"
	"strings"

	"github.com/Tencent/WeKnora/internal/answerwindow"
	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/types"
)

// Bounds for answer references. Only sources explicitly cited by the final
// answer and observed in this turn's successful retrieval tool results are
// eligible. Uncited retrieval hits never become answer references, and
// forged or backfilled markers are ignored.
const (
	answerReferenceLimit = 32
	maxAnswerRefScan     = 256
)

var (
	answerCitationTagRE  = regexp.MustCompile(`(?is)<(kb|web)\b([^>]*?)/?>`)
	answerCitationAttrRE = regexp.MustCompile(`([a-zA-Z_][a-zA-Z0-9_-]*)\s*=\s*"([^"]*)"`)
)

type answerReferenceIndex struct {
	chunksByKey map[string]*types.SearchResult
	webs        map[string]*types.SearchResult
}

func newAnswerReferenceIndex() *answerReferenceIndex {
	return &answerReferenceIndex{
		chunksByKey: make(map[string]*types.SearchResult),
		webs:        make(map[string]*types.SearchResult),
	}
}

// answerReferences validates the final strict Web permission state and binds
// only the citations present in the final answer to evidence observed from
// successful retrieval tool results in this turn.
func (e *AgentEngine) answerReferences(
	ctx context.Context, state *types.AgentState, answer string,
) ([]*types.SearchResult, error) {
	scope, strict, scopeErr := access.WebKnowledgeReadScopeFromContext(ctx)
	if strict {
		if scopeErr != nil {
			return nil, scopeErr
		}
		if err := scope.ValidateOutput(ctx); err != nil {
			return nil, err
		}
	}
	if !strict && ctx != nil {
		if ws, err := access.WebWorkspaceAccessFromContext(ctx); err == nil {
			if revalErr := ws.Revalidate(ctx); revalErr != nil {
				return nil, revalErr
			}
		}
	}
	refs := e.collectAnswerReferences(state, answer)
	if !strict {
		return refs, nil
	}
	// Under the strict Web scope only documented knowledge sources have a
	// verifiable evidence closure. External web citations are not part of
	// that closure and must not be persisted as references for this scope.
	kbRefs := make(types.References, 0, len(refs))
	for _, ref := range refs {
		if ref != nil && ref.ChunkType != string(types.ChunkTypeWebSearch) &&
			ref.KnowledgeID != "" && ref.KnowledgeBaseID != "" {
			kbRefs = append(kbRefs, ref)
		}
	}
	if len(kbRefs) > 0 {
		if err := scope.CheckReferences(ctx, kbRefs); err != nil {
			return nil, err
		}
	}
	return kbRefs, nil
}

func (e *AgentEngine) emitAnswerReferences(
	ctx context.Context, sessionID string, refs []*types.SearchResult,
) error {
	if e == nil || e.eventBus == nil || len(refs) == 0 {
		return nil
	}
	return e.emitSynthesisPublication(ctx, event.Event{
		ID:        generateEventID("references"),
		Type:      event.EventAgentReferences,
		SessionID: sessionID,
		Data: event.AgentReferencesData{
			References: refs,
		},
	})
}

// collectAnswerReferences observes successful retrieval results from this
// turn's steps, then returns only the ones cited by the final answer, in first
// citation order, deduplicated and capped.
func (e *AgentEngine) collectAnswerReferences(
	state *types.AgentState, answer string,
) []*types.SearchResult {
	if e == nil || state == nil || strings.TrimSpace(answer) == "" || e.modelContext == nil {
		return []*types.SearchResult{}
	}
	index := newAnswerReferenceIndex()
	for _, step := range state.RoundSteps {
		for _, call := range step.ToolCalls {
			if call.Result == nil || !call.Result.Success || call.Result.Data == nil {
				continue
			}
			switch call.Name {
			case "search_knowledge", "knowledge_search", "grep_chunks", "query_knowledge_graph":
				index.observeRows(e, call.Result.Data, "results")
				if call.Name == "grep_chunks" {
					index.observeRows(e, call.Result.Data, "chunk_results")
				}
			case "read_document", "list_knowledge_chunks", "get_document_info", "wiki_read_source_doc":
				index.observeRows(e, call.Result.Data, "chunks")
			case "list_documents":
				index.observeRows(e, call.Result.Data, "documents")
			case "web_search":
				index.observeWebSearch(call.Result.Data)
			case "web_fetch":
				index.observeWebFetch(call.Result.Data)
			}
		}
	}
	if len(index.chunksByKey) == 0 && len(index.webs) == 0 {
		return []*types.SearchResult{}
	}
	return index.cited(answer)
}

func (x *answerReferenceIndex) observeRows(
	e *AgentEngine, data map[string]any, field string,
) {
	rows := retrievalRows(data[field])
	if len(rows) == 0 {
		return
	}
	defaultKB := retrievalString(data, "knowledge_base_id")
	if defaultKB == "" {
		if ids := stringSliceAny(data["knowledge_base_ids"]); len(ids) == 1 {
			defaultKB = ids[0]
		}
	}
	defaultKnowledge := retrievalString(data, "knowledge_id")
	defaultTitle := retrievalString(data, "knowledge_title")
	if defaultTitle == "" {
		if doc := retrievalMapValue(data["document"]); len(doc) > 0 {
			defaultTitle = retrievalString(doc, "title")
			if defaultKnowledge == "" {
				defaultKnowledge = retrievalString(doc, "knowledge_id")
			}
		}
	}
	for _, row := range rows {
		if len(row) == 0 {
			continue
		}
		chunkID := firstNonEmptyString(
			retrievalString(row, "chunk_id"),
			retrievalString(row, "faq_id"),
			retrievalString(row, "id"),
		)
		if chunkID == "" {
			continue
		}
		// Some structured rows (list_documents) carry no chunk identity at all.
		// Only rows the modelcontext registry actually turned into a citable
		// handle are eligible.
		if e.modelContext.ChunkHandle(chunkID) == "" {
			continue
		}
		knowledgeID := firstNonEmptyString(retrievalString(row, "knowledge_id"), defaultKnowledge)
		kbID := firstNonEmptyString(
			retrievalString(row, "knowledge_base_id"),
			retrievalString(row, "knowledge_base"),
			defaultKB,
		)
		title := firstNonEmptyString(
			retrievalString(row, "knowledge_title"),
			retrievalString(row, "title"),
			retrievalString(row, "faq_standard_question"),
			retrievalString(row, "faq_question"),
			defaultTitle,
		)
		ref := &types.SearchResult{
			ID:                      chunkID,
			Content:                 retrievalString(row, "content"),
			KnowledgeID:             knowledgeID,
			KnowledgeBaseID:         kbID,
			KnowledgeTitle:          title,
			KnowledgeFilename:       retrievalString(row, "knowledge_filename"),
			ChunkIndex:              retrievalInt(row, "chunk_index"),
			ChunkType:               retrievalString(row, "chunk_type"),
			KnowledgeSource:         retrievalString(row, "knowledge_source"),
			Score:                   retrievalFloat(row, "score"),
			StartAt:                 retrievalInt(row, "start_at"),
			EndAt:                   retrievalInt(row, "end_at"),
			ParentChunkID:           retrievalString(row, "parent_chunk_id"),
			SourceLocators:          retrievalSourceLocators(row),
			KnowledgeCustomMetadata: retrievalString(row, "knowledge_metadata"),
		}
		if ref.ChunkIndex == 0 {
			ref.ChunkIndex = retrievalInt(row, "index")
		}
		if ref.KnowledgeFilename == "" {
			ref.KnowledgeFilename = retrievalString(row, "knowledge_filename")
		}
		if ref.KnowledgeTitle == "" && ref.KnowledgeFilename != "" {
			ref.KnowledgeTitle = ref.KnowledgeFilename
		}
		key := kbID + "\x00" + chunkID
		if _, exists := x.chunksByKey[key]; exists {
			continue
		}
		x.chunksByKey[key] = ref
	}
}

func (x *answerReferenceIndex) observeWebSearch(data map[string]any) {
	for _, row := range retrievalRows(data["results"]) {
		rawURL := retrievalString(row, "url")
		if rawURL == "" {
			continue
		}
		canonical := canonicalAnswerWebURL(rawURL)
		if canonical == "" || x.webs[canonical] != nil {
			continue
		}
		title := retrievalString(row, "title")
		snippet := firstNonEmptyString(retrievalString(row, "snippet"), retrievalString(row, "content"))
		ref := &types.SearchResult{
			ID:              rawURL,
			KnowledgeID:     rawURL,
			KnowledgeTitle:  title,
			Content:         snippet,
			ChunkType:       string(types.ChunkTypeWebSearch),
			KnowledgeSource: "web_search",
			MatchType:       types.MatchTypeWebSearch,
			Metadata: map[string]string{
				"url":     rawURL,
				"source":  retrievalString(row, "source"),
				"title":   title,
				"snippet": snippet,
			},
		}
		if published := retrievalString(row, "published_at"); published != "" {
			ref.Metadata["published_at"] = published
		}
		x.webs[canonical] = ref
	}
}

func (x *answerReferenceIndex) observeWebFetch(data map[string]any) {
	for _, row := range retrievalRows(data["results"]) {
		status := retrievalString(row, "status")
		if status != "" && status != "success" {
			continue
		}
		rawURL := retrievalString(row, "url")
		if rawURL == "" {
			continue
		}
		canonical := canonicalAnswerWebURL(rawURL)
		if canonical == "" || x.webs[canonical] != nil {
			continue
		}
		title := firstNonEmptyString(retrievalString(row, "title"), rawURL)
		content := firstNonEmptyString(retrievalString(row, "summary"), retrievalString(row, "raw_content"))
		ref := &types.SearchResult{
			ID:              rawURL,
			KnowledgeID:     rawURL,
			KnowledgeTitle:  title,
			Content:         content,
			ChunkType:       string(types.ChunkTypeWebSearch),
			KnowledgeSource: "web_search",
			MatchType:       types.MatchTypeWebSearch,
			Metadata: map[string]string{
				"url":     rawURL,
				"title":   title,
				"snippet": content,
			},
		}
		x.webs[canonical] = ref
	}
}

func (x *answerReferenceIndex) cited(answer string) []*types.SearchResult {
	matches := answerCitationTagRE.FindAllStringSubmatch(answer, maxAnswerRefScan)
	out := make([]*types.SearchResult, 0, min(len(matches), answerReferenceLimit))
	seen := make(map[string]struct{}, len(matches))
	for _, match := range matches {
		if len(match) != 3 {
			continue
		}
		tag := strings.ToLower(match[1])
		attrs := parseAnswerCitationAttrs(match[2])
		var ref *types.SearchResult
		var dedupeKey string
		switch tag {
		case "kb":
			chunkID := strings.TrimSpace(attrs["chunk_id"])
			if chunkID == "" {
				continue
			}
			kbID := strings.TrimSpace(attrs["kb_id"])
			key := kbID + "\x00" + chunkID
			ref = x.chunksByKey[key]
			if ref == nil {
				continue
			}
			if doc := strings.TrimSpace(attrs["doc"]); doc != "" &&
				ref.KnowledgeTitle != "" && doc != ref.KnowledgeTitle &&
				(ref.KnowledgeFilename == "" || doc != ref.KnowledgeFilename) {
				continue
			}
			dedupeKey = "kb:" + key
		case "web":
			rawURL := strings.TrimSpace(attrs["url"])
			if rawURL == "" {
				continue
			}
			canonical := canonicalAnswerWebURL(rawURL)
			ref = x.webs[canonical]
			if ref == nil {
				continue
			}
			dedupeKey = "web:" + canonical
		default:
			continue
		}
		if _, dup := seen[dedupeKey]; dup {
			continue
		}
		seen[dedupeKey] = struct{}{}
		out = append(out, cloneAnswerReference(ref))
		if len(out) >= answerReferenceLimit {
			break
		}
	}
	return out
}

func parseAnswerCitationAttrs(raw string) map[string]string {
	attrs := map[string]string{}
	for _, match := range answerCitationAttrRE.FindAllStringSubmatch(raw, -1) {
		if len(match) != 3 {
			continue
		}
		attrs[strings.ToLower(match[1])] = html.UnescapeString(match[2])
	}
	return attrs
}

// cloneAnswerReference protects persisted references from later mutation and
// drops transient-only fields the answer does not own.
func cloneAnswerReference(ref *types.SearchResult) *types.SearchResult {
	if ref == nil {
		return nil
	}
	copyRef := *ref
	if ref.Metadata != nil {
		copyRef.Metadata = make(map[string]string, len(ref.Metadata))
		for key, value := range ref.Metadata {
			copyRef.Metadata[key] = value
		}
	}
	if ref.SubChunkID != nil {
		copyRef.SubChunkID = append([]string(nil), ref.SubChunkID...)
	}
	if ref.SourceLocators != nil {
		copyRef.SourceLocators = make(types.SourceLocators, len(ref.SourceLocators))
		for i, locator := range ref.SourceLocators {
			copyRef.SourceLocators[i] = locator
			if locator.BBox != nil {
				copyRef.SourceLocators[i].BBox = append([]float64(nil), locator.BBox...)
			}
		}
	}
	if ref.ChunkMetadata != nil {
		copyRef.ChunkMetadata = append(types.JSON(nil), ref.ChunkMetadata...)
	}
	if ref.EvidenceHandles != nil {
		copyRef.EvidenceHandles = append([]string(nil), ref.EvidenceHandles...)
	}
	copyRef.CitationSources = nil
	return &copyRef
}

func canonicalAnswerWebURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if idx := strings.IndexByte(trimmed, '#'); idx >= 0 {
		trimmed = trimmed[:idx]
	}
	return trimmed
}

func stringSliceAny(value any) []string {
	if value == nil {
		return nil
	}
	switch typed := value.(type) {
	case []string:
		return typed
	case []interface{}:
		out := make([]string, 0, len(typed))
		for _, item := range typed {
			if value, ok := item.(string); ok {
				out = append(out, strings.TrimSpace(value))
			}
		}
		return out
	default:
		return nil
	}
}

func retrievalInt(values map[string]any, key string) int {
	if values == nil {
		return 0
	}
	switch n := values[key].(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	case float32:
		return int(n)
	default:
		return 0
	}
}

func retrievalFloat(values map[string]any, key string) float64 {
	if values == nil {
		return 0
	}
	switch n := values[key].(type) {
	case float64:
		return n
	case float32:
		return float64(n)
	case int:
		return float64(n)
	case int64:
		return float64(n)
	default:
		return 0
	}
}

func retrievalSourceLocators(values map[string]any) types.SourceLocators {
	if values == nil {
		return nil
	}
	switch locators := values["source_locators"].(type) {
	case types.SourceLocators:
		return append(types.SourceLocators(nil), locators...)
	case []types.SourceLocator:
		return types.SourceLocators(append([]types.SourceLocator(nil), locators...))
	default:
		return nil
	}
}

// commitAnswerReferences validates the final permission state, binds cited
// observed sources to the answer, stores them on the turn state and emits the
// references event before any successful terminal. A validation failure makes
// the turn fail closed without committing an answer or references.
func (e *AgentEngine) commitAnswerReferences(
	ctx context.Context, state *types.AgentState, answer, sessionID string,
) error {
	// References remain candidates until every synchronous subscriber accepts
	// the source frame. A failed callback must not leave committed turn refs.
	state.KnowledgeRefs = nil
	if err := event.PublicationFailure(ctx); err != nil {
		return err
	}
	var refs []*types.SearchResult
	for {
		var proof *answerwindow.Proof
		if window := answerwindow.FromContext(ctx); window != nil {
			var err error
			proof, err = window.BeginProof()
			if err != nil {
				return err
			}
		}
		var err error
		refs, err = e.answerReferences(ctx, state, answer)
		if err != nil {
			return err // A denied authorization is never rechecked to obtain approval.
		}
		if proof != nil {
			if err := proof.CheckLocal(); err != nil {
				if err == answerwindow.ErrFreshSnapshotRequired {
					continue // Nothing published: refresh input, then redo reference authorization.
				}
				return err
			}
		}
		break
	}
	if err := e.emitAnswerReferences(ctx, sessionID, refs); err != nil {
		if failure := event.PublicationFailure(ctx); failure != nil {
			return failure
		}
		return err
	}
	state.KnowledgeRefs = refs
	return nil
}
