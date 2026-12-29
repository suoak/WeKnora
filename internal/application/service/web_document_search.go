package service

import (
	"context"
	"errors"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/types"
)

const (
	webDocumentTargetCap = 128
	webDocumentResultCap = 1000
)

// WebDocumentSearchRequest always states its scope. No caller-supplied tenant
// or document allow-set participates in authorization.
type WebDocumentSearchRequest struct {
	Query  string `json:"query"`
	Scope  string `json:"scope"`
	KBID   string `json:"knowledge_base_id,omitempty"`
	Offset int    `json:"offset"`
	Limit  int    `json:"limit"`
}

func (r WebDocumentSearchRequest) validate() error {
	if !utf8.ValidString(r.Query) || strings.TrimSpace(r.Query) == "" || len(r.Query) > 4096 ||
		r.Offset < 0 || r.Offset >= webDocumentResultCap || r.Limit < 1 || r.Limit > 50 {
		return access.ErrForbidden
	}
	if r.Scope == "all" && r.KBID == "" {
		return nil
	}
	if r.Scope == "current_kb" && r.KBID != "" && len(r.KBID) <= 128 {
		return nil
	}
	return access.ErrForbidden
}

// WebDocumentHit is an allowlisted parsed-text DTO. No canonical Knowledge, file path,
// storage handle, signed URL, summary or attachment is serialized here.
type WebDocumentHit struct {
	DocumentID             string               `json:"knowledge_id"`
	Title                  string               `json:"title"`
	TenantID               uint64               `json:"tenant_id"`
	Workspace              string               `json:"workspace"`
	KBID                   string               `json:"knowledge_base_id"`
	KBName                 string               `json:"knowledge_base_name"`
	Folder                 string               `json:"folder_path,omitempty"`
	ContentUpdatedAt       string               `json:"content_updated_at,omitempty"`
	ContentUpdatedAtSource string               `json:"content_updated_at_source,omitempty"`
	Snippet                string               `json:"snippet"`
	ChunkID                string               `json:"chunk_id,omitempty"`
	SourceLocators         types.SourceLocators `json:"source_locators,omitempty"`
	StartAt                *int                 `json:"start_at,omitempty"`
	EndAt                  *int                 `json:"end_at,omitempty"`
	Redacted               bool                 `json:"redacted,omitempty"`
	Match                  string               `json:"match_type"`
	score                  float64
	validate               func(context.Context) error
	clockKey               types.DocumentContentClockKey
}

// WebDocumentSearchMeta reports bounded retrieval coverage and partial diagnostics.
type WebDocumentSearchMeta struct {
	Partial   bool     `json:"partial"`
	Truncated bool     `json:"truncated"`
	HasMore   bool     `json:"has_more"`
	Searched  int      `json:"searched_kbs"`
	Failed    int      `json:"failed_kbs"`
	Reasons   []string `json:"reasons"`
	Warnings  []string `json:"warnings,omitempty"`
}

// WebDocumentSearchResult contains only authorized document presentation rows.
type WebDocumentSearchResult struct {
	Documents []WebDocumentHit      `json:"documents"`
	Meta      WebDocumentSearchMeta `json:"meta"`
}

type webDocumentTarget struct {
	id           string
	grant        *access.WebTextTarget
	alternatives []*access.WebTextTarget
	search       func(context.Context, string) ([]WebDocumentHit, []string, error)
}

// WebDocumentSearchService coordinates retrieval only. Target adapters carry
// live server proofs; no LLM, Wiki, rerank or generated-summary consumer exists.
type WebDocumentSearchService struct {
	resolve func(context.Context, WebDocumentSearchRequest) ([]webDocumentTarget, []string, error)
	preview func(context.Context, string, string) (*WebDocumentPreview, error)
	project func(context.Context, []WebDocumentHit) ([]WebDocumentHit, []string)
}

// WebDocumentPreview contains bounded original parsed text with its document metadata.
type WebDocumentPreview struct {
	Document WebDocumentHit        `json:"document"`
	Chunks   []WebDocumentHit      `json:"chunks"`
	Meta     WebDocumentSearchMeta `json:"meta"`
}

// Search retrieves and freshly revalidates the explicitly requested Web document scope.
func (s *WebDocumentSearchService) Search(
	ctx context.Context,
	r WebDocumentSearchRequest,
) (*WebDocumentSearchResult, error) {
	if err := r.validate(); err != nil {
		return nil, err
	}
	if s == nil || s.resolve == nil {
		return nil, access.ErrForbidden
	}
	ctx, finishSearch := beginWebSearchStage(ctx, "search")
	defer finishSearch()
	bounded, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	bounded = withPortalQueryEmbeddings(bounded)
	bounded = access.WithWebRankSQLStages(bounded, beginWebSearchStage)
	resolveCtx, finishResolve := beginWebSearchStage(bounded, "resolve")
	targets, reasons, err := s.resolve(resolveCtx, r)
	finishResolve()
	if err != nil {
		return nil, err
	}
	result := &WebDocumentSearchResult{Documents: []WebDocumentHit{}, Meta: WebDocumentSearchMeta{Reasons: []string{}}}
	mark := func(reason string) {
		if reason == "index_not_ready" || reason == "body_type_unavailable" {
			for _, existing := range result.Meta.Warnings {
				if existing == reason {
					return
				}
			}
			result.Meta.Warnings = append(result.Meta.Warnings, reason)
			return
		}
		result.Meta.Partial = true
		if reason == "target_cap" || reason == "result_cap" || reason == "candidate_cap" {
			result.Meta.Truncated = true
		}
		for _, existing := range result.Meta.Reasons {
			if existing == reason {
				return
			}
		}
		result.Meta.Reasons = append(result.Meta.Reasons, reason)
	}
	for _, reason := range reasons {
		mark(reason)
	}
	sort.Slice(targets, func(i, j int) bool { return targets[i].id < targets[j].id })
	seenTargets := map[string]bool{}
	unique := targets[:0]
	for _, target := range targets {
		if !seenTargets[target.id] {
			seenTargets[target.id] = true
			unique = append(unique, target)
		}
	}
	targets = unique
	if len(targets) > webDocumentTargetCap {
		mark("target_cap")
		targets = targets[:webDocumentTargetCap]
	}
	var mu sync.Mutex
	var pending sync.WaitGroup
	semaphore := make(chan struct{}, 4)
	for _, target := range targets {
		pending.Add(1)
		go func(target webDocumentTarget) {
			defer pending.Done()
			_, finishWait := beginWebSearchStage(bounded, "target_wait")
			select {
			case semaphore <- struct{}{}:
				finishWait()
				defer func() { <-semaphore }()
			case <-bounded.Done():
				finishWait()
				mu.Lock()
				result.Meta.Failed++
				mark("timeout")
				mu.Unlock()
				return
			}
			branch, cancel := context.WithTimeout(bounded, 5*time.Second)
			defer cancel()
			hits, notes, err := target.search(branch, r.Query)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				result.Meta.Failed++
				if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
					mark("timeout")
				} else {
					mark("knowledge_unavailable")
				}
				return
			}
			result.Meta.Searched++
			for _, reason := range notes {
				mark(reason)
			}
			result.Documents = append(result.Documents, hits...)
		}(target)
	}
	pending.Wait()
	finalCtx, finalCancel := context.WithTimeout(ctx, 5*time.Second)
	defer finalCancel()
	// Authorization is checked again AFTER every branch completed, using the
	// original request deadline rather than an expired retrieval budget.
	finalCtx, finishValidation := beginWebSearchStage(finalCtx, "final_validation")
	finalCtx = repository.WithFreshWebPendingWikiBodyProof(finalCtx)
	valid := result.Documents[:0]
	for _, hit := range result.Documents {
		validationErr := access.ErrForbidden
		if hit.validate != nil {
			validationErr = hit.validate(access.WithoutPortalSnapshotReads(finalCtx))
		}
		if validationErr != nil {
			if errors.Is(validationErr, context.DeadlineExceeded) || errors.Is(validationErr, context.Canceled) {
				mark("timeout")
			} else {
				mark("revoked_or_changed")
			}
			continue
		}
		valid = append(valid, hit)
	}
	finishValidation()
	result.Documents = valid
	sort.SliceStable(result.Documents, func(i, j int) bool {
		a, b := result.Documents[i], result.Documents[j]
		if a.score != b.score {
			return a.score > b.score
		}
		return a.DocumentID < b.DocumentID
	})
	seen := map[string]bool{}
	uniqueHits := result.Documents[:0]
	for _, hit := range result.Documents {
		if !seen[hit.DocumentID] {
			seen[hit.DocumentID] = true
			uniqueHits = append(uniqueHits, hit)
		}
	}
	result.Documents = uniqueHits
	if len(result.Documents) > webDocumentResultCap {
		mark("result_cap")
		result.Documents = result.Documents[:webDocumentResultCap]
	}
	result.Meta.HasMore = len(result.Documents) > r.Offset+r.Limit
	start := min(r.Offset, len(result.Documents))
	end := min(start+r.Limit, len(result.Documents))
	result.Documents = append([]WebDocumentHit{}, result.Documents[start:end]...)
	if s.project != nil {
		metadataCtx, metadataCancel := context.WithTimeout(ctx, 5*time.Second)
		defer metadataCancel()
		var notes []string
		result.Documents, notes = s.project(metadataCtx, result.Documents)
		for _, note := range notes {
			mark(note)
		}
	}
	sort.Strings(result.Meta.Reasons)
	sort.Strings(result.Meta.Warnings)
	return result, nil
}

// Preview reads bounded parsed text for an independently authorized document.
func (s *WebDocumentSearchService) Preview(ctx context.Context, id string) (*WebDocumentPreview, error) {
	return s.PreviewAt(ctx, id, "")
}

// PreviewAt additionally validates an optional original hit locator.
func (s *WebDocumentSearchService) PreviewAt(ctx context.Context, id, chunk string) (*WebDocumentPreview, error) {
	if s == nil || s.preview == nil || id == "" || len(id) > 128 {
		return nil, access.ErrForbidden
	}
	if len(chunk) > 128 {
		return nil, access.ErrForbidden
	}
	return s.preview(ctx, id, chunk)
}
