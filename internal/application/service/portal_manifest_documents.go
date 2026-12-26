package service

import (
	"context"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
)

func hasPortalManifest(targets []*access.PortalKBTarget) bool {
	for _, target := range targets {
		if target != nil && target.ManifestGrant() != nil {
			return true
		}
	}
	return false
}

// Every invocation is an independent consumer/output boundary. Neither an old
// ID allow-set nor a count can authorize manifest payloads, including mixed KBs.
func validatePortalManifestHits(ctx context.Context, targets []*access.PortalKBTarget, hits []PortalMCPHit) error {
	if !hasPortalManifest(targets) {
		return nil
	}
	ctx = access.WithPortalSnapshotReads(access.WithoutPortalSnapshotReads(ctx))
	byKB := make(map[string]*access.PortalKBTarget, len(targets))
	selected := map[string][]string{}
	seen := map[string]map[string]bool{}
	for _, target := range targets {
		if target == nil {
			return access.ErrForbidden
		}
		d := target.Descriptor()
		if byKB[d.ID] != nil {
			return access.ErrForbidden
		}
		byKB[d.ID] = target
		seen[d.ID] = map[string]bool{}
	}
	for _, hit := range hits {
		target := byKB[hit.KBID]
		if target == nil || hit.TenantID != target.Descriptor().TenantID || hit.DocumentID == "" {
			return access.ErrForbidden
		}
		if !seen[hit.KBID][hit.DocumentID] {
			seen[hit.KBID][hit.DocumentID] = true
			selected[hit.KBID] = append(selected[hit.KBID], hit.DocumentID)
		}
	}
	for _, target := range targets {
		ids := selected[target.Descriptor().ID]
		if grant := target.ManifestGrant(); grant != nil {
			if len(ids) > 0 {
				if err := grant.MatchesDocuments(ctx, ids); err != nil {
					return err
				}
			} else if err := grant.Revalidate(ctx); err != nil {
				return err
			}
		} else {
			if err := target.Revalidate(ctx); err != nil {
				return err
			}
			for _, id := range ids {
				if !portalContains(target, id) {
					return access.ErrForbidden
				}
			}
		}
	}
	return nil
}

func portalManifestKnowledge(row types.PortalManifestDocumentMetadata) *types.Knowledge {
	return &types.Knowledge{
		ID:              row.ID,
		TenantID:        row.TenantID,
		KnowledgeBaseID: row.KnowledgeBaseID,
		Title:           row.Title,
		FileName:        row.FileName,
		FileType:        row.FileType,
		Type:            row.Type,
		ParseStatus:     row.ParseStatus,
		EnableStatus:    row.EnableStatus,
		CreatedAt:       row.CreatedAt,
		UpdatedAt:       row.UpdatedAt,
		FileHash:        row.FileHash,
		CustomMetadata:  append(types.JSON{}, row.CustomMetadata...),
	}
}

// Manifest ordinary reads already have a live, explicit document proof. They
// must not enter the separate personal exact-receipt adapter. Finite targets
// retain that adapter unchanged, including in a mixed request.
func (s *PortalMCPKnowledge) validatePublishedPortalTargetHits(
	ctx context.Context,
	targets []*access.PortalKBTarget,
	hits []PortalMCPHit,
) error {
	if err := validatePortalManifestHits(ctx, targets, hits); err != nil {
		return err
	}
	manifest := map[string]bool{}
	for _, target := range targets {
		if target.ManifestGrant() != nil {
			manifest[target.Descriptor().ID] = true
		}
	}
	finite := make([]PortalMCPHit, 0, len(hits))
	for _, hit := range hits {
		if !manifest[hit.KBID] {
			finite = append(finite, hit)
		}
	}
	return s.validatePublishedPortalHits(ctx, finite)
}

func manifestContentHits(
	target *access.PortalKBTarget,
	page *types.PortalManifestContentPageResult,
) ([]PortalMCPHit, error) {
	if target == nil || page == nil || page.Document == nil {
		return nil, access.ErrForbidden
	}
	row := portalManifestKnowledge(*page.Document)
	var err error
	if row.Title, err = access.SanitizePortalText(row.Title); err != nil {
		return nil, err
	}
	hits := make([]PortalMCPHit, 0, len(page.Chunks))
	for _, source := range page.Chunks {
		if source == nil {
			return nil, access.ErrForbidden
		}
		chunk := *source
		if chunk.Content, err = access.SanitizePortalText(chunk.Content); err != nil {
			return nil, err
		}
		hit, err := portalHitChecked(target, row, &chunk)
		if err != nil {
			return nil, err
		}
		hits = append(hits, hit)
	}
	return hits, nil
}

func canonicalManifestHit(
	ctx context.Context,
	target *access.PortalKBTarget,
	ranked PortalMCPHit,
) (PortalMCPHit, error) {
	page, err := target.ManifestGrant().ReadCanonicalChunk(ctx, ranked.DocumentID, ranked.ChunkID)
	if err != nil {
		return PortalMCPHit{}, err
	}
	if len(page.Chunks) != 1 ||
		portalContentDigest(page.Chunks[0].Content, "") != portalContentDigest(ranked.Text, ranked.canonicalDigest) {
		return PortalMCPHit{}, access.ErrForbidden
	}
	hits, err := manifestContentHits(target, page)
	if err != nil {
		return PortalMCPHit{}, err
	}
	hit := hits[0]
	hit.RankScore = ranked.RankScore
	return hit, nil
}

func (s *PortalMCPKnowledge) listManifestDocumentsPage(
	ctx context.Context,
	target *access.PortalKBTarget,
	keyword string,
	page, size int,
) (*PortalMCPDocumentPage, error) {
	grant := target.ManifestGrant()
	if grant == nil {
		return nil, access.ErrForbidden
	}
	rows, err := grant.ListDocumentsPage(ctx, keyword, page, size)
	if err != nil {
		return nil, err
	}
	if int64(int(rows.Total)) != rows.Total {
		return nil, access.ErrForbidden
	}
	out := &PortalMCPDocumentPage{Total: int(rows.Total), Documents: []PortalMCPListedDocument{}}
	hits := make([]PortalMCPHit, 0, len(rows.Documents))
	for _, metadata := range rows.Documents {
		hit, err := portalHitChecked(target, portalManifestKnowledge(metadata), nil)
		if err != nil {
			return nil, err
		}
		hits = append(hits, hit)
		out.Documents = append(
			out.Documents,
			PortalMCPListedDocument{
				PortalMCPHit: hit,
				FileName:     metadata.FileName,
				FileType:     metadata.FileType,
				Type:         metadata.Type,
				ParseStatus:  metadata.ParseStatus,
				CreatedAt:    metadata.CreatedAt,
				UpdatedAt:    metadata.UpdatedAt,
			},
		)
	}
	if err := validatePortalManifestHits(ctx, []*access.PortalKBTarget{target}, hits); err != nil {
		return nil, err
	}
	return out, nil
}
