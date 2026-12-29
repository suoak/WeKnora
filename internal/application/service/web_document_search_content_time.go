package service

import (
	"context"
	"errors"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/types"
)

func (a *webDocumentAdapters) projectContentTimes(
	ctx context.Context, selected []WebDocumentHit,
) ([]WebDocumentHit, []string) {
	reader, _ := a.rows.(repository.ContentTimeRepository)
	return projectWebDocumentContentTimes(ctx, selected, reader)
}

// Only the final selected page (or bounded single-document preview) reaches
// this optional projection. Keys originate from authorized canonical rows,
// not request IDs or candidate metadata. The existing repository contract
// batches exact tenant/KB/document bindings without granting content access.
func projectWebDocumentContentTimes(
	ctx context.Context, selected []WebDocumentHit, reader repository.ContentTimeRepository,
) ([]WebDocumentHit, []string) {
	ctx, finishClocks := beginWebSearchStage(ctx, "clocks")
	defer finishClocks()
	if len(selected) == 0 {
		return selected, nil
	}
	// Search pages contain at most50 documents; preview contains one document
	// plus at most100 chunks. Refuse any future unbounded integration.
	if len(selected) > 101 {
		return nil, []string{"result_cap"}
	}
	ctx = access.WithoutPortalSnapshotReads(ctx)
	ctx = repository.WithFreshWebPendingWikiBodyProof(ctx)
	keys := make([]types.DocumentContentClockKey, 0, len(selected))
	seen := make(map[types.DocumentContentClockKey]bool)
	valid := make([]WebDocumentHit, 0, len(selected))
	revoked := false
	timedOut := false
	check := func(hit WebDocumentHit) bool {
		if hit.validate == nil {
			revoked = true
			return false
		}
		validationCtx, finishValidation := beginWebSearchStage(ctx, "clock_validation")
		err := hit.validate(validationCtx)
		finishValidation()
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
				timedOut = true
			} else {
				revoked = true
			}
			return false
		}
		return true
	}
	for _, hit := range selected {
		hit.ContentUpdatedAt, hit.ContentUpdatedAtSource = "", ""
		key := hit.clockKey
		if key.TenantID == 0 || key.KnowledgeID == "" || key.KnowledgeBaseID == "" ||
			key.TenantID != hit.TenantID || key.KnowledgeID != hit.DocumentID || key.KnowledgeBaseID != hit.KBID {
			revoked = true
			continue
		}
		if !check(hit) {
			continue
		}
		valid = append(valid, hit)
		if !seen[key] {
			seen[key] = true
			keys = append(keys, key)
		}
	}
	var clocks map[types.DocumentContentClockKey]types.DocumentContentClock
	unavailable := reader == nil && len(keys) > 0
	if reader != nil && len(keys) > 0 {
		var err error
		clocks, err = reader.ContentTimesForDocuments(ctx, keys)
		unavailable = err != nil
		if err != nil {
			clocks = nil
			if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
				timedOut = true
			}
		}
	}
	// Optional metadata I/O ends the previous live source proof phase, even if
	// that I/O failed. Re-attest permission and version for actual output.
	ctx = repository.WithFreshWebPendingWikiBodyProof(ctx)
	out := make([]WebDocumentHit, 0, len(valid))
	for _, hit := range valid {
		// Optional metadata I/O is itself a revocation window. No stale body,
		// filename or clock can escape after a move, deletion or grant change.
		if !check(hit) {
			continue
		}
		clock := clocks[hit.clockKey]
		if clock.ContentUpdatedAt != nil && !clock.ContentUpdatedAt.IsZero() &&
			(clock.ContentUpdatedAtSource == types.ContentUpdatedAtSourceContentChange ||
				clock.ContentUpdatedAtSource == types.ContentUpdatedAtSourceDocumentAdded) {
			hit.ContentUpdatedAt = clock.ContentUpdatedAt.UTC().Format(time.RFC3339Nano)
			hit.ContentUpdatedAtSource = clock.ContentUpdatedAtSource
		}
		out = append(out, hit)
	}
	var notes []string
	if unavailable {
		notes = append(notes, "content_time_unavailable")
	}
	if revoked {
		notes = append(notes, "revoked_or_changed")
	}
	if timedOut {
		notes = append(notes, "timeout")
	}
	return out, notes
}
