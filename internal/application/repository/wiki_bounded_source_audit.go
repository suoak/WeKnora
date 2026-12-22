package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sort"

	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

const wikiSourceAuditPageLimit = 2000

// WikiBoundedSourceAudit is explicitly source-scoped diagnostic evidence. It
// makes no assertion about any other page, pending operation or source in a KB.
// Publication still requires the generation reader and writer's live proofs.
type WikiBoundedSourceAudit struct {
	Scope          string                  `json:"scope"`
	TenantID       uint64                  `json:"tenant_id"`
	KBID           string                  `json:"knowledge_base_id"`
	SourceID       string                  `json:"source_id"`
	SourceVersion  string                  `json:"source_version"`
	SourceEpoch    string                  `json:"source_epoch"`
	SourceVersions map[string]string       `json:"candidate_source_versions"`
	SourceEpochs   map[string]string       `json:"candidate_source_epochs"`
	ManifestDigest string                  `json:"reviewed_manifest_digest"`
	Block          WikiProcessingBlock     `json:"expected_block"`
	BlockDigest    string                  `json:"expected_block_digest"`
	BlockRowID     int64                   `json:"expected_block_operation_id"`
	Pages          []WikiRecoveryPageAudit `json:"pages"`
	Snapshot       string                  `json:"snapshot"`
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
		SourceEpochs: map[string]string{source: epoch},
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
					if id != source {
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
					out.SourceVersions[id], out.SourceEpochs[id] = version, epoch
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
