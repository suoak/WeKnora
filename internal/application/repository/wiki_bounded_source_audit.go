package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

const (
	wikiSourceAuditPageLimit = 2000
	wikiBoundedSpanLimit     = 8192
)

// WikiBoundedSourceAudit is explicitly source-scoped diagnostic evidence. It
// makes no assertion about any other page, pending operation or source in a KB.
// Publication still requires the generation reader and writer's live proofs.
type WikiBoundedSourceAudit struct {
	Scope           string                  `json:"scope"`
	TenantID        uint64                  `json:"tenant_id"`
	KBID            string                  `json:"knowledge_base_id"`
	SourceID        string                  `json:"source_id"`
	SourceVersion   string                  `json:"source_version"`
	SourceEpoch     string                  `json:"source_epoch"`
	SourceVersions  map[string]string       `json:"candidate_source_versions"`
	SourceEpochs    map[string]string       `json:"candidate_source_epochs"`
	SourceAttempts  map[string]int          `json:"candidate_source_attempts"`
	SourceSpanFence map[string]string       `json:"candidate_source_span_fences"`
	ManifestDigest  string                  `json:"reviewed_manifest_digest"`
	Block           WikiProcessingBlock     `json:"expected_block"`
	BlockDigest     string                  `json:"expected_block_digest"`
	BlockRowID      int64                   `json:"expected_block_operation_id"`
	Pages           []WikiRecoveryPageAudit `json:"pages"`
	Snapshot        string                  `json:"snapshot"`
}

// AuditWikiBoundedSourceRecovery never scans the complete page inventory or
// emits a WikiRecoveryAudit. Every inspected page's complete producer closure
// is independently proved; failed historical proofs stay explicitly invalid.
func AuditWikiBoundedSourceRecovery(
	ctx context.Context,
	db *gorm.DB,
	tenant uint64,
	kb, source string,
) (*WikiBoundedSourceAudit, error) {
	if db.Name() != "postgres" || tenant == 0 || kb == "" || source == "" {
		return nil, errors.New("bounded source audit requires exact PostgreSQL tenant/KB/source scope")
	}
	var out *WikiBoundedSourceAudit
	err := db.WithContext(types.WithLegacyKBAdminMetadata(ctx, kb)).Transaction(func(tx *gorm.DB) error {
		var err error
		out, err = auditWikiBoundedSource(tx, tenant, kb, source)
		return err
	}, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	return out, err
}

type wikiReadinessChunk struct {
	ChunkType       string
	IsEnabled       bool
	IndexStatus     string
	ContentRevision int
	Content         string
	DeletedAt       *time.Time
	ParentChunkID   string
	ImageInfo       string
}

func wikiBoundedSourceReadinessError(reason string) error {
	return fmt.Errorf("bounded source co-contributor readiness unavailable: %s", reason)
}

// wikiBoundedImageIdentity returns the sole verifiable identity of the image
// described by one image child. The producer writes exactly one ImageInfo entry
// per OCR/caption chunk, carrying sha256 of the exact stored image bytes plus
// its serving/original URLs. Missing, ambiguous or malformed identities are
// never treated as pairable evidence.
func wikiBoundedImageIdentity(imageInfo string) (string, bool) {
	raw := strings.TrimSpace(imageInfo)
	if raw == "" || raw == "null" {
		return "", false
	}
	var infos []types.ImageInfo
	if err := json.Unmarshal([]byte(raw), &infos); err != nil || len(infos) != 1 {
		return "", false
	}
	info := infos[0]
	digest := strings.ToLower(strings.TrimSpace(info.SHA256))
	if !isValidSHA256Hex(digest) {
		return "", false
	}
	url, original := strings.TrimSpace(info.URL), strings.TrimSpace(info.OriginalURL)
	if url == "" && original == "" {
		return "", false
	}
	if url == "" {
		url = original
	}
	if original == "" {
		original = url
	}
	return wikiDigest([]any{digest, url, original}), true
}

// validateWikiBoundedReadinessChunks accepts only complete current evidence for
// a finalizing co-contributor: no live non-ready/disabled/deleted/empty chunk,
// at least one enabled ready text/OCR chunk, and every caption paired with
// ready OCR evidence for the exact same verifiable image identity under the
// same parent. Shared parent text cannot pair unrelated images, and missing or
// ambiguous identity fails closed. It is pure metadata logic; no status is
// written.
func validateWikiBoundedReadinessChunks(chunks []wikiReadinessChunk) error {
	if len(chunks) == 0 || len(chunks) > wikiSourceInputRows {
		return wikiBoundedSourceReadinessError("chunk_bound")
	}
	evidence := false
	captions := map[string]bool{}
	ocrs := map[string]bool{}
	for _, c := range chunks {
		if c.DeletedAt != nil {
			return wikiBoundedSourceReadinessError("chunk_deleted")
		}
		if !c.IsEnabled || c.IndexStatus != "ready" || c.ContentRevision != 0 || strings.TrimSpace(c.Content) == "" {
			return wikiBoundedSourceReadinessError("chunk_not_current_ready")
		}
		switch c.ChunkType {
		case "text":
			evidence = true
		case "image_ocr", "image_caption":
			identity, ok := wikiBoundedImageIdentity(c.ImageInfo)
			if !ok {
				return wikiBoundedSourceReadinessError("image_identity_unverified")
			}
			parent := strings.TrimSpace(c.ParentChunkID)
			if parent == "" {
				return wikiBoundedSourceReadinessError("image_parent_unverified")
			}
			key := wikiDigest([]any{parent, identity})
			if c.ChunkType == "image_ocr" {
				evidence = true
				ocrs[key] = true
			} else {
				captions[key] = true
			}
		}
	}
	if !evidence {
		return wikiBoundedSourceReadinessError("no_text_or_ocr_evidence")
	}
	for key := range captions {
		if !ocrs[key] {
			return wikiBoundedSourceReadinessError("caption_without_ocr")
		}
	}
	return nil
}

// wikiBoundedCurrentAttempt resolves the processing attempt bound to the
// document's current source proof. A finalizing document must have positive
// span attempt evidence, and every server-written Wiki ingest pending op for
// that finalizing slot must match the highest span attempt. A reparse that
// opens a newer attempt before writing its new evidence therefore marks the
// old finalization evidence stale. Completed documents bind their highest
// attempt when positive; legacy completed rows without span evidence keep
// attempt zero and their pre-existing completed-only eligibility. It is
// read-only and never writes state.
func wikiBoundedCurrentAttempt(tx *gorm.DB, tenant uint64, kb, id string) (int, string, error) {
	var doc struct {
		ParseStatus          string
		PendingSubtasksCount int
	}
	if err := tx.Table("knowledges").Select("parse_status, pending_subtasks_count").
		Where("tenant_id=? AND knowledge_base_id=? AND id=? AND deleted_at IS NULL", tenant, kb, id).
		Take(&doc).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return 0, "", wikiBoundedSourceReadinessError("document_not_current_ready")
		}
		return 0, "", wikiBoundedSourceReadinessError("current_attempt_lookup")
	}
	var latest int
	if err := tx.Table("knowledge_processing_spans").Select("COALESCE(MAX(attempt),0)").
		Where("knowledge_id=?", id).Scan(&latest).Error; err != nil {
		return 0, "", wikiBoundedSourceReadinessError("current_attempt_lookup")
	}
	if latest < 0 || latest > 1<<30 {
		return 0, "", wikiBoundedSourceReadinessError("current_attempt_unverified")
	}
	if doc.ParseStatus == "finalizing" {
		if latest <= 0 {
			return 0, "", wikiBoundedSourceReadinessError("current_attempt_unverified")
		}
		var ops []struct {
			Payload string
		}
		if err := tx.Table("task_pending_ops").Select("COALESCE(payload::text,'') AS payload").
			Where("tenant_id=? AND scope='knowledge_base' AND scope_id=? AND task_type='wiki:ingest' "+
				"AND op='ingest' AND dedup_key=?", tenant, kb, id).
			Order("id").Find(&ops).Error; err != nil {
			return 0, "", wikiBoundedSourceReadinessError("current_attempt_lookup")
		}
		if len(ops) == 0 || len(ops) > 32 {
			return 0, "", wikiBoundedSourceReadinessError("current_attempt_unverified")
		}
		for _, row := range ops {
			var payload struct {
				KnowledgeID string `json:"knowledge_id"`
				Attempt     int    `json:"attempt"`
				Op          string `json:"op"`
			}
			if json.Unmarshal([]byte(row.Payload), &payload) != nil ||
				payload.KnowledgeID != id || payload.Op != "ingest" || payload.Attempt != latest {
				return 0, "", wikiBoundedSourceReadinessError("current_attempt_stale")
			}
		}
		return latest, doc.ParseStatus, nil
	}
	if doc.ParseStatus != "completed" {
		return 0, "", wikiBoundedSourceReadinessError("current_attempt_unverified")
	}
	if latest == 0 {
		// Legacy completed rows without span evidence keep their original
		// completed-only eligibility; no new finalizing allowance applies.
		return 0, doc.ParseStatus, nil
	}
	return latest, doc.ParseStatus, nil
}

// wikiBoundedSpanAttempt mirrors one processing span row used for the
// current-attempt provenance fence. The audit binds the attempt number its
// readiness evidence came from, its span set/status/version digest, and any
// multimodal failure inside that attempt. Zero rows are legal for a legacy
// completed document with attempt zero; any row for that document requires a
// positive attempt.
type wikiBoundedSpanRow struct {
	Attempt    int        `gorm:"column:attempt"`
	SpanID     string     `gorm:"column:span_id"`
	ParentID   string     `gorm:"column:parent_id"`
	Name       string     `gorm:"column:name"`
	Kind       string     `gorm:"column:kind"`
	Status     string     `gorm:"column:status"`
	Output     string     `gorm:"column:output"`
	StartedAt  *time.Time `gorm:"column:started_at"`
	FinishedAt *time.Time `gorm:"column:finished_at"`
	UpdatedAt  time.Time  `gorm:"column:updated_at"`
}

// wikiBoundedAttemptSpans checks the bound attempt actually owns complete
// parsing evidence in the span tree and returns whether the attempt carries
// any multimodal image/OCR span. A bound attempt whose span set is incomplete,
// unsettled or carries a failed/partial image span is rejected; historical
// attempts are excluded by exact attempt equality.
func wikiBoundedAttemptSpans(spans []wikiBoundedSpanRow, attempt int) (bool, error) {
	processing := make([]wikiBoundedSpanRow, 0, len(spans))
	for _, span := range spans {
		if wikiBoundedSpanIsWiki(span.Name) {
			continue
		}
		processing = append(processing, span)
	}
	if len(processing) == 0 {
		if attempt != 0 {
			return false, wikiBoundedSourceReadinessError("attempt_spans_missing")
		}
		return false, nil
	}
	if len(processing) > wikiBoundedSpanLimit {
		return false, wikiBoundedSourceReadinessError("attempt_span_bound")
	}
	seen := map[string]bool{}
	multimodal := false
	badMM := false
	for _, span := range processing {
		if span.Attempt != attempt {
			return false, wikiBoundedSourceReadinessError("attempt_span_isolation")
		}
		key := wikiDigest([]any{span.Attempt, span.SpanID})
		if seen[key] {
			return false, wikiBoundedSourceReadinessError("attempt_span_duplicate")
		}
		seen[key] = true
		isImage := strings.HasPrefix(span.Name, "multimodal.image[")
		isMain := span.Kind == types.SpanKindRoot || span.Kind == types.SpanKindStage || isImage
		switch {
		case span.Status == types.SpanStatusPending || span.Status == types.SpanStatusRunning:
			if isMain {
				return false, wikiBoundedSourceReadinessError("attempt_span_unsettled")
			}
		case span.Status != types.SpanStatusDone && isImage:
			return false, wikiBoundedSourceReadinessError("attempt_span_failed")
		case (span.Status == types.SpanStatusFailed || span.Status == types.SpanStatusCancelled) && isMain:
			return false, wikiBoundedSourceReadinessError("attempt_span_failed")
		}
		if isImage {
			multimodal = true
			output := strings.TrimSpace(span.Output)
			if output != "" && output != "null" {
				var parsed map[string]any
				if err := json.Unmarshal([]byte(output), &parsed); err != nil {
					return false, wikiBoundedSourceReadinessError("multimodal_output_invalid")
				}
				outcome, _ := parsed["outcome"].(string)
				ocrStatus, _ := parsed["ocr_status"].(string)
				if outcome == "partial_failure" || outcome == "failed" || ocrStatus == "failed" {
					badMM = true
				}
			}
		}
	}
	if badMM {
		return false, wikiBoundedSourceReadinessError("multimodal_partial_or_failed")
	}
	if attempt > 0 {
		var root, docreader, chunking, multimodalStage, post bool
		for _, span := range processing {
			switch {
			case span.Kind == types.SpanKindRoot && span.Name == "knowledge_processing":
				root = span.Status == types.SpanStatusDone
			case span.Kind == types.SpanKindStage && span.Name == types.StageDocReader:
				docreader = span.Status == types.SpanStatusDone
			case span.Kind == types.SpanKindStage && span.Name == types.StageChunking:
				chunking = span.Status == types.SpanStatusDone
			case span.Kind == types.SpanKindStage && span.Name == types.StageMultimodal:
				multimodalStage = span.Status == types.SpanStatusDone
			case span.Kind == types.SpanKindStage && span.Name == types.StagePostProcess:
				post = span.Status == types.SpanStatusDone
			}
		}
		if !root || !docreader || !chunking || !post {
			return false, wikiBoundedSourceReadinessError("attempt_pipeline_incomplete")
		}
		if multimodal && !multimodalStage {
			return false, wikiBoundedSourceReadinessError("attempt_multimodal_unsettled")
		}
	}
	return multimodal, nil
}

// wikiBoundedSpanIsWiki excludes worker-owned Wiki progress rows from the
// processing fence: a reviewed recovery itself opens postprocess.wiki*
// subspans on the target source attempt, and that legitimate progress must
// neither invalidate the audited processing evidence nor be mistaken for a
// parse failure.
func wikiBoundedSpanIsWiki(name string) bool {
	return name == "postprocess.wiki" || strings.HasPrefix(name, "postprocess.wiki.")
}

// wikiBoundedAttemptFingerprint digests the complete processing span set of one
// bound attempt so any later span-only change invalidates the audited evidence.
func wikiBoundedAttemptFingerprint(spans []wikiBoundedSpanRow, attempt int) (string, error) {
	if len(spans) > wikiBoundedSpanLimit {
		return "", wikiBoundedSourceReadinessError("attempt_span_bound")
	}
	ordered := append([]wikiBoundedSpanRow(nil), spans...)
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].Attempt != ordered[j].Attempt {
			return ordered[i].Attempt < ordered[j].Attempt
		}
		return ordered[i].SpanID < ordered[j].SpanID
	})
	projected := make([]any, 0, len(ordered))
	for _, span := range ordered {
		if span.Attempt != attempt {
			return "", wikiBoundedSourceReadinessError("attempt_span_isolation")
		}
		if wikiBoundedSpanIsWiki(span.Name) {
			continue
		}
		started, finished := "", ""
		if span.StartedAt != nil {
			started = span.StartedAt.UTC().Format(time.RFC3339Nano)
		}
		if span.FinishedAt != nil {
			finished = span.FinishedAt.UTC().Format(time.RFC3339Nano)
		}
		output := strings.TrimSpace(span.Output)
		if output == "" {
			output = "null"
		}
		projected = append(projected, []any{
			span.Attempt, span.SpanID, span.ParentID, span.Name, span.Kind, span.Status,
			wikiDigest(json.RawMessage(output)), started, finished, span.UpdatedAt.UTC().Format(time.RFC3339Nano),
		})
	}
	return wikiDigest(projected), nil
}

func wikiBoundedSourceSpans(tx *gorm.DB, id string) ([]wikiBoundedSpanRow, error) {
	var spans []wikiBoundedSpanRow
	if err := tx.Raw(`SELECT attempt, span_id, COALESCE(parent_span_id,'') AS parent_id, name, kind, status,
 COALESCE(output::text,'') AS output, started_at, finished_at, updated_at
 FROM knowledge_processing_spans WHERE knowledge_id=? ORDER BY attempt, span_id LIMIT ?`,
		id, wikiBoundedSpanLimit+1).Scan(&spans).Error; err != nil {
		return nil, wikiBoundedSourceReadinessError("span_lookup")
	}
	if len(spans) > wikiBoundedSpanLimit {
		return nil, wikiBoundedSourceReadinessError("attempt_span_bound")
	}
	return spans, nil
}

// wikiBoundedAttemptFence returns the document's current attempt and the
// digest of its processing spans. For a finalizing document it also requires
// the complete current-attempt parse evidence and rejects failed/partial
// multimodal work in that attempt; historical failures stay historical.
func wikiBoundedAttemptFence(tx *gorm.DB, tenant uint64, kb, id string) (int, string, error) {
	attempt, parseStatus, err := wikiBoundedCurrentAttempt(tx, tenant, kb, id)
	if err != nil {
		return 0, "", err
	}
	spans, err := wikiBoundedSourceSpans(tx, id)
	if err != nil {
		return 0, "", err
	}
	for _, span := range spans {
		if span.Attempt > attempt {
			return 0, "", wikiBoundedSourceReadinessError("current_attempt_stale")
		}
	}
	processing := make([]wikiBoundedSpanRow, 0, len(spans))
	for _, span := range spans {
		if span.Attempt == attempt && !wikiBoundedSpanIsWiki(span.Name) {
			processing = append(processing, span)
		}
	}
	// A span-only status change on an audited processing attempt must be
	// visible to admission without waiting for a knowledge/chunk epoch change.
	if parseStatus == "finalizing" {
		if _, err := wikiBoundedAttemptSpans(processing, attempt); err != nil {
			return 0, "", err
		}
	}
	fence, err := wikiBoundedAttemptFingerprint(processing, attempt)
	if err != nil {
		return 0, "", err
	}
	return attempt, fence, nil
}

// wikiBoundedSourceProvenance proves one already-signed finalizing co-contributor
// for a bounded source audit. The document remains finalizing; this function
// issues no rank, claim, write, or broad completion authority.
func wikiBoundedSourceProvenance(
	tx *gorm.DB, tenant uint64, kb, id string,
) error {
	var doc struct {
		ID                   string
		ParseStatus          string
		EnableStatus         string
		SummaryStatus        string
		PendingSubtasksCount int
		DeletedAt            *time.Time
	}
	if err := tx.Table("knowledges").
		Select("id, parse_status, enable_status, COALESCE(summary_status,'') AS summary_status, "+
			"pending_subtasks_count, deleted_at").
		Where("tenant_id=? AND knowledge_base_id=? AND id=?", tenant, kb, id).
		Take(&doc).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return wikiBoundedSourceReadinessError("document_not_current_ready")
		}
		return wikiBoundedSourceReadinessError("document lookup")
	}
	// A canonical proven co-contributor was already accepted by the generation
	// proof. These checks narrow acceptance for the finalizing state only and
	// never reclassify or write the document state. A completed contributor keeps
	// the existing completed-only rule below, not this finalizing allowance.
	if doc.ParseStatus != "finalizing" {
		if doc.DeletedAt != nil || doc.EnableStatus != "enabled" || doc.ParseStatus != "completed" {
			return wikiBoundedSourceReadinessError("document_not_current_ready")
		}
		// Completed source rows remain subject to the pre-existing status check;
		// no broader authority is granted to them.
		return nil
	}
	if doc.DeletedAt != nil || doc.EnableStatus != "enabled" ||
		doc.PendingSubtasksCount != 1 || doc.SummaryStatus != types.SummaryStatusCompleted {
		return wikiBoundedSourceReadinessError("document_not_proven_finalizing")
	}
	withdrawn, err := assetWikiSourceWithdrawn(tx, tenant, kb, id)
	if err != nil {
		return wikiBoundedSourceReadinessError("document_visibility")
	}
	if withdrawn {
		return wikiBoundedSourceReadinessError("document_withdrawn")
	}
	if err := rejectWikiBoundedSourceHolds(tx, tenant, kb, id); err != nil {
		if errors.Is(err, types.ErrAssetNotVisible) {
			return wikiBoundedSourceReadinessError("document_held")
		}
		return wikiBoundedSourceReadinessError("hold_lookup")
	}
	var chunks []wikiReadinessChunk
	if err := tx.Table("chunks").
		Select("chunk_type, is_enabled, index_status, content_revision, content, deleted_at, "+
			"parent_chunk_id, COALESCE(image_info,'') AS image_info").
		Where("tenant_id=? AND knowledge_base_id=? AND knowledge_id=? AND chunk_type IN ?",
			tenant, kb, id, []string{"", "text", "parent_text", "image_ocr", "image_caption"}).
		Find(&chunks).Error; err != nil {
		return wikiBoundedSourceReadinessError("chunk_lookup")
	}
	if err := validateWikiBoundedReadinessChunks(chunks); err != nil {
		return err
	}
	// The multimodal failure check must be bound to the current attempt, not
	// every historical attempt of this document. The attempt fence proves that
	// bound attempt owns a complete parse evidence tree and that the current
	// span set carries no failed/partial image span.
	if _, _, err := wikiBoundedAttemptFence(tx, tenant, kb, id); err != nil {
		return err
	}
	return nil
}

func auditWikiBoundedSource(tx *gorm.DB, tenant uint64, kb, source string) (*WikiBoundedSourceAudit, error) {
	if !types.AssetLifecycleGuardsEnabled(tx) {
		return nil, ErrWikiMCPUnverified
	}
	if err := checkWikiMCPEpochCoverage(tx); err != nil {
		return nil, err
	}
	if err := types.CheckPrivateKBRead(tx, "", kb); err != nil {
		return nil, err
	}
	block, err := ReadWikiProcessingBlock(tx.Statement.Context, NewWikiPageRepository(tx), kb)
	if err != nil {
		return nil, err
	}
	if block == nil ||
		(block.Reason != "verified_regeneration_required" && block.Reason != "source_verification_required") ||
		block.DependencyFingerprint == "" {
		return nil, errors.New("bounded source recovery requires an existing recovery-only fingerprinted block")
	}
	if err := rejectWikiBoundedSourceHolds(tx, tenant, kb, source); err != nil {
		return nil, err
	}
	if err := rejectUnresolvedPageRefreshCalls(tx.Table("physical_model_calls").Where(
		"tenant_id=? AND metadata->>'knowledge_base_id'=? AND "+
			"(jsonb_exists(metadata->'document_ids',?) OR metadata->>'recovery_knowledge_id'=?)",
		tenant, kb, source, source),
	); err != nil {
		return nil, err
	}
	selection, proof, err := selectWikiInputsWithin(tx, kb, tenant, true, map[string]bool{source: true})
	if err != nil {
		return nil, err
	}
	if proof.Tenant != tenant || !selection.Eligible[source] || len(proof.Sources[source]) != 64 ||
		proof.EmptySources[source] ||
		proof.NoWikiSources[source] != 0 {
		return nil, ErrWikiMCPUnverified
	}
	var blockRow types.TaskPendingOp
	if err := tx.Where("tenant_id=? AND scope=? AND scope_id=? AND task_type='wiki:state'", tenant, wikiStateScope, kb).
		Take(&blockRow).
		Error; err != nil {
		return nil, err
	}
	epoch, err := singlePageRefreshEpoch(tx, tenant, kb, source)
	if err != nil {
		return nil, err
	}
	sourceAttempt, sourceSpanFence, err := wikiBoundedAttemptFence(tx, tenant, kb, source)
	if err != nil {
		return nil, err
	}
	out := &WikiBoundedSourceAudit{
		Scope:         "source-v1",
		TenantID:      tenant,
		KBID:          kb,
		SourceID:      source,
		SourceVersion: proof.Sources[source],
		SourceEpoch:   epoch,
		Block:         *block,
		BlockDigest:   wikiDigest(block),
		BlockRowID:    blockRow.ID,
		Pages:         []WikiRecoveryPageAudit{},
		SourceVersions: map[string]string{
			source: proof.Sources[source],
		},
		SourceEpochs:    map[string]string{source: epoch},
		SourceAttempts:  map[string]int{source: sourceAttempt},
		SourceSpanFence: map[string]string{source: sourceSpanFence},
	}
	var pages []*types.WikiPage
	if err := tx.Raw(`SELECT p.* FROM wiki_pages p WHERE p.tenant_id=? AND p.knowledge_base_id=?
 AND p.deleted_at IS NULL AND (p.slug='index' OR EXISTS (SELECT 1 FROM jsonb_array_elements_text(
 CASE WHEN jsonb_typeof(p.source_refs::jsonb)='array' THEN p.source_refs::jsonb ELSE '[]'::jsonb END) ref
 WHERE split_part(ref,'|',1)=?)) ORDER BY p.id LIMIT ?`,
		tenant, kb, source, wikiSourceAuditPageLimit+1).Scan(&pages).Error; err != nil {
		return nil, err
	}
	if len(pages) > wikiSourceAuditPageLimit {
		return nil, errors.New("bounded source audit page limit exceeded")
	}
	for _, page := range pages {
		row := WikiRecoveryPageAudit{
			ID: page.ID, Slug: page.Slug, Type: page.PageType,
			Status: page.Status, SourceIDs: page.SourceKnowledgeIDs(), CurrentETag: page.BodyDependencyETag(),
		}
		var seal WikiMCPProvenance
		err := tx.Where("tenant_id=? AND knowledge_base_id=? AND page_id=?", tenant, kb, page.ID).Take(&seal).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			row.Reason = "missing_provenance"
		} else if err != nil {
			return nil, err
		} else {
			// A ref list alone never proves an old page. The producer seal must
			// bind the whole current dependency set, including co-contributors.
			var versions map[string]string
			if json.Unmarshal([]byte(seal.SourceVersions), &versions) != nil || len(versions) > 2048 {
				return nil, ErrWikiMCPUnverified
			}
			ids := make([]string, 0, len(versions))
			selected := map[string]bool{}
			for id := range versions {
				ids = append(ids, id)
				selected[id] = true
			}
			sort.Strings(ids)
			row.ProofSourceSet, row.ProofSourceSize = wikiDigest(ids), len(ids)
			current, check := wikiDependenciesSelected(tx, kb, nil, selected)
			if check == nil {
				check = verifyWikiProof(tx, page, current, false, nil)
			}
			if check != nil && !errors.Is(check, ErrWikiMCPUnverified) && !errors.Is(check, ErrWikiMCPInputsChanged) &&
				!errors.Is(check, types.ErrLegacySourceRestricted) && !errors.Is(check, types.ErrAssetNotVisible) {
				return nil, check
			}
			row.GenerationValid = check == nil && page.Status != types.WikiPageStatusArchived
			if row.GenerationValid && page.Status == types.WikiPageStatusPublished {
				for id, version := range current.Sources {
					if id != source && page.Slug != "index" {
						var completed int64
						if err := tx.Table("knowledges").
							Where("tenant_id=? AND knowledge_base_id=? AND id=? AND deleted_at IS NULL "+
								"AND parse_status='completed' AND enable_status='enabled'",
								tenant, kb, id).
							Count(&completed).
							Error; err != nil {
							return nil, err
						}
						if completed != 1 {
							return nil, ErrWikiMCPInputsChanged
						}
					}
					if id != source && page.Slug == "index" {
						// A shared index seal binds every contributor to the current
						// complete proof above. Keep the read-only boundary narrow: a
						// finalizing co-contributor is proven only from complete current
						// ready text/OCR evidence, an intact epoch, and existing authority,
						// never from status alone.
						if err := wikiBoundedSourceProvenance(tx, tenant, kb, id); err != nil {
							return nil, err
						}
					}
					if _, seen := out.SourceVersions[id]; seen {
						continue
					}
					if len(out.SourceVersions) >= 2048 {
						return nil, ErrWikiMCPUnverified
					}
					epoch, err := singlePageRefreshEpoch(tx, tenant, kb, id)
					if err != nil {
						return nil, err
					}
					attempt, spanFence, err := wikiBoundedAttemptFence(tx, tenant, kb, id)
					if err != nil {
						return nil, err
					}
					out.SourceVersions[id], out.SourceEpochs[id] = version, epoch
					out.SourceAttempts[id], out.SourceSpanFence[id] = attempt, spanFence
				}
			}
			if !row.GenerationValid {
				row.Reason = "verification_required"
			}
			// completed validity is intentionally not inferred from generation
			// eligibility; source recovery may start from finalizing documents.
		}
		out.Pages = append(out.Pages, row)
	}
	out.Snapshot = wikiDigest(out)
	return out, nil
}
