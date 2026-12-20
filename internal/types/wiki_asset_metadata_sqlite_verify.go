package types

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"
)

type wikiSQLiteMetadataProof struct {
	receipt *WikiAssetMetadataReceipt
	key     string
	cells   []wikiSQLiteCell
}

// Strict single-row verification; never an authoritative total or a public
// approved-set constructor. The operation preflight must separately prove its
// COMPLETE filter/candidate set under the same owned transaction and budget.
func wikiSQLiteVerifyMetadata(db *gorm.DB, p *WikiPage, budget *wikiMetadataProofBudget) (proof *wikiSQLiteMetadataProof, verifyErr error) {
	return wikiSQLiteVerifyMetadataWork(db, p, budget, true)
}

// Reverification charges all bytes/time but not another distinct candidate.
func wikiSQLiteVerifyMetadataWork(db *gorm.DB, p *WikiPage, budget *wikiMetadataProofBudget, countCandidate bool) (proof *wikiSQLiteMetadataProof, verifyErr error) {
	return wikiSQLiteVerifyMetadataReserved(db, p, budget, countCandidate, false)
}

// rowReserved is private budget bookkeeping only: the selection loader must
// reserve the exact physical header size BEFORE hydrating a candidate body.
func wikiSQLiteVerifyMetadataReserved(db *gorm.DB, p *WikiPage, budget *wikiMetadataProofBudget, countCandidate, rowReserved bool) (proof *wikiSQLiteMetadataProof, verifyErr error) {
	return wikiSQLiteVerifyMetadataReservedMode(db, p, budget, countCandidate, rowReserved, nil)
}

func wikiSQLiteVerifyMetadataReservedMode(db *gorm.DB, p *WikiPage, budget *wikiMetadataProofBudget, countCandidate, rowReserved bool, generation *wikiGenerationMetadataMode) (proof *wikiSQLiteMetadataProof, verifyErr error) {
	if db == nil || db.Statement == nil || db.Statement.Context == nil || p == nil || budget == nil {
		return nil, ErrAssetNotVisible
	}
	started := time.Now()
	defer func() {
		if errors.Is(verifyErr, sql.ErrNoRows) || errors.Is(verifyErr, gorm.ErrRecordNotFound) {
			proof = nil
			verifyErr = ErrAssetNotVisible
		}
		// Include dependency latency and rejected proofs. A timed-out proof
		// cannot return a previously accumulated prefix as a successful set.
		if err := budget.consume(db.Statement.Context, 0, 0, 0, time.Since(started)); err != nil {
			proof = nil
			verifyErr = errors.Join(verifyErr, err)
		}
	}()
	if err := db.Statement.Context.Err(); err != nil {
		return nil, err
	}
	count := 0
	if countCandidate {
		count = 1
	}
	if err := budget.consume(db.Statement.Context, count, 0, 0, 0); err != nil {
		return nil, err
	}
	if !rowReserved {
		if err := wikiSQLiteBoundNavigation(db, WikiAssetMetadataNavigation{Kind: "page", ID: p.ID}, p, budget); err != nil {
			return nil, err
		}
	}
	goHash, err := WikiAssetMetadataGoDigest(p)
	if err != nil {
		return nil, err
	}
	var sizes []struct {
		ID    int64
		Bytes int64
	}
	if err := db.Raw(`SELECT id,length(CAST(payload AS BLOB)) AS bytes FROM task_pending_ops
 WHERE tenant_id=? AND scope=? AND scope_id=? AND task_type='wiki:metadata_attestation'
 AND op='attested' AND claimed_at IS NULL AND fail_count=0
 AND json_valid(payload) AND json_extract(payload,'$.page_id')=?
 AND json_type(payload,'$.version')='integer' AND json_extract(payload,'$.version')=?
 AND json_extract(payload,'$.go_sha256')=? LIMIT 2`, p.TenantID, WikiAssetMetadataAttestationScope,
		p.KnowledgeBaseID, p.ID, p.Version, goHash).Scan(&sizes).Error; err != nil {
		return nil, err
	}
	if len(sizes) != 1 || sizes[0].Bytes < 1 || sizes[0].Bytes > 256<<10 {
		return nil, ErrAssetNotVisible
	}
	if err := budget.consume(db.Statement.Context, 0, sizes[0].Bytes, 0, 0); err != nil {
		return nil, err
	}
	var op TaskPendingOp
	if err := db.Where("id=? AND tenant_id=? AND scope=? AND scope_id=?", sizes[0].ID, p.TenantID,
		WikiAssetMetadataAttestationScope, p.KnowledgeBaseID).Take(&op).Error; err != nil {
		return nil, err
	}
	r, err := ParseWikiAssetMetadataReceipt(op.Payload)
	if err != nil {
		return nil, err
	}
	canonical, key, err := CanonicalWikiAssetMetadataPayload(db, op.Payload)
	if err != nil {
		return nil, err
	}
	if canonical != string(op.Payload) || key != op.DedupKey || r.Tenant != strconv.FormatUint(p.TenantID, 10) ||
		r.KB != p.KnowledgeBaseID || r.Page != p.ID || r.Version != p.Version || r.GoSHA256 != goHash {
		return nil, ErrAssetNotVisible
	}
	cells, err := wikiSQLiteRawCells(db, "page", p.ID, p.TenantID, p.KnowledgeBaseID)
	if err != nil {
		return nil, err
	}
	row, err := wikiSQLiteCellsHash(cells)
	if err != nil {
		return nil, err
	}
	if row != r.RowSHA256 {
		return nil, ErrAssetNotVisible
	}
	immutableCells := make([]wikiSQLiteCell, 0, 23)
	for i, name := range wikiAssetMetadataColumns {
		if name != "in_links" && name != "out_links" && name != "updated_at" && name != "status" {
			immutableCells = append(immutableCells, cells[i])
		}
	}
	immutable, err := wikiSQLiteCellsHash(immutableCells)
	if err != nil {
		return nil, err
	}
	if immutable != r.ImmutableSHA256 {
		return nil, ErrAssetNotVisible
	}
	if err := wikiSQLiteMetadataSeal(db, p, r, budget); err != nil {
		return nil, err
	}
	if err := wikiSQLiteMetadataLineage(db, r, key, budget); err != nil {
		return nil, err
	}
	for _, ref := range p.SourceRefs {
		if r.SourceVersions[WikiSourceKnowledgeID(ref)] == "" {
			return nil, ErrAssetNotVisible
		}
	}
	if generation != nil {
		if err := generation.holds(db, p, r); err != nil {
			return nil, err
		}
		if err := generation.revalidate(db, p, r.SourceVersions); err != nil {
			return nil, err
		}
	}
	// Reconstruct original caller document authority independently of a
	// page-only browser capability; retain every other context key and ledger.
	ctx := context.WithValue(db.Statement.Context, wikiVerifiedReadKey{}, wikiVerifiedRead{})
	documents := db.WithContext(ctx).Session(&gorm.Session{NewDB: true})
	if err := CheckPrivateKBRead(documents, "", p.KnowledgeBaseID); err != nil {
		return nil, err
	}
	for id, expected := range r.SourceEpochs {
		if err := db.Statement.Context.Err(); err != nil {
			return nil, err
		}
		if err := CheckAssetDocumentRead(documents, id, p.KnowledgeBaseID); err != nil {
			return nil, err
		}
		if generation == nil {
			if err := CheckLegacySourceRead(documents, id, p.KnowledgeBaseID); err != nil {
				return nil, err
			}
		}
		var current struct {
			Tenant                      uint64
			KB, Generation, Incarnation string
		}
		if err := wikiMetadataScanRow(db, `SELECT k.tenant_id AS tenant,k.knowledge_base_id AS kb,
 CAST(e.generation AS TEXT) AS generation,e.incarnation FROM knowledges k
 JOIN document_access_epochs e ON e.knowledge_id=k.id WHERE k.id=? AND k.tenant_id=?
 AND k.knowledge_base_id=? AND k.deleted_at IS NULL`, []any{id, p.TenantID, p.KnowledgeBaseID},
			&current.Tenant, &current.KB, &current.Generation, &current.Incarnation); err != nil {
			return nil, err
		}
		actual := [4]string{strconv.FormatUint(current.Tenant, 10), current.KB, current.Generation, current.Incarnation}
		if actual != expected {
			return nil, ErrAssetNotVisible
		}
	}
	if err := wikiSQLiteMetadataNavigation(db, p, r, budget); err != nil {
		return nil, err
	}
	return &wikiSQLiteMetadataProof{receipt: r, key: key, cells: cells}, nil
}

func wikiSQLiteMetadataSeal(db *gorm.DB, p *WikiPage, r *WikiAssetMetadataReceipt, budget *wikiMetadataProofBudget) error {
	// Bound transport before hydration. Ordinary HMAC/source proof checks
	// remain separate; these exact comparisons prevent receipt reuse after a
	// same-row dependency-only reseal.
	var headers []struct{ Bytes int64 }
	if err := db.Raw(`SELECT length(CAST(source_versions AS BLOB)) AS bytes
 FROM wiki_mcp_provenance WHERE page_id=? AND tenant_id=? AND knowledge_base_id=? LIMIT 2`,
		p.ID, p.TenantID, p.KnowledgeBaseID).Scan(&headers).Error; err != nil {
		return err
	}
	if len(headers) != 1 || headers[0].Bytes <= 0 || headers[0].Bytes > 256<<10 {
		return ErrAssetNotVisible
	}
	if err := budget.consume(db.Statement.Context, 0, headers[0].Bytes, 0, 0); err != nil {
		return err
	}
	var seals []struct{ PageSHA256, DependencySHA256, SourceVersions string }
	if err := db.Raw(`SELECT page_sha256,dependency_sha256,source_versions FROM wiki_mcp_provenance
 WHERE page_id=? AND tenant_id=? AND knowledge_base_id=? LIMIT 2`, p.ID, p.TenantID,
		p.KnowledgeBaseID).Scan(&seals).Error; err != nil {
		return err
	}
	if len(seals) != 1 || seals[0].PageSHA256 != r.SealSHA256 || seals[0].DependencySHA256 != r.DependencySHA256 {
		return ErrAssetNotVisible
	}
	var sources map[string]string
	if wikiMetadataUniqueJSON([]byte(seals[0].SourceVersions)) != nil ||
		json.Unmarshal([]byte(seals[0].SourceVersions), &sources) != nil || len(sources) != len(r.SourceVersions) {
		return ErrAssetNotVisible
	}
	for id, version := range r.SourceVersions {
		if sources[id] != version {
			return ErrAssetNotVisible
		}
	}
	encoded, err := json.Marshal(sources)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(encoded)
	if hex.EncodeToString(sum[:]) != r.InputSHA256 {
		return ErrAssetNotVisible
	}
	return nil
}

func wikiMetadataLineageBinding(r *WikiAssetMetadataReceipt) string {
	encoded, _ := json.Marshal([]any{
		r.Protocol, r.Tenant, r.KB, r.Page, r.Version, r.ImmutableSHA256,
		r.SourceVersions, r.SourceEpochs, r.Navigation, r.HoldSHA256, r.InputSHA256,
	})
	return string(encoded) // private in-memory typed comparison; never logged/persisted
}

func wikiSQLiteMetadataLineage(db *gorm.DB, current *WikiAssetMetadataReceipt, key string, budget *wikiMetadataProofBudget) error {
	binding := wikiMetadataLineageBinding(current)
	root := current.OriginReceipt
	seen := map[string]bool{}
	r := current
	for depth := current.TransferDepth; depth >= 0; depth-- {
		if seen[key] || r.TransferDepth != depth || wikiMetadataLineageBinding(r) != binding {
			return ErrAssetNotVisible
		}
		seen[key] = true
		if depth == 0 {
			if r.PreviousReceipt != "" || r.OriginReceipt != "" || current.TransferDepth > 0 && key != root {
				return ErrAssetNotVisible
			}
			return nil
		}
		if r.OriginReceipt != root {
			return ErrAssetNotVisible
		}
		key = r.PreviousReceipt
		var sizes []struct {
			ID    int64
			Bytes int64
		}
		if err := db.Raw(`SELECT id,length(CAST(payload AS BLOB)) AS bytes FROM task_pending_ops
 WHERE tenant_id=? AND scope=? AND scope_id=? AND task_type='wiki:metadata_attestation'
 AND op='attested' AND claimed_at IS NULL AND fail_count=0 AND dedup_key=? LIMIT 2`, current.Tenant,
			WikiAssetMetadataAttestationScope, current.KB, key).Scan(&sizes).Error; err != nil {
			return err
		}
		if len(sizes) != 1 || sizes[0].Bytes < 1 || sizes[0].Bytes > 256<<10 {
			return ErrAssetNotVisible
		}
		if err := budget.consume(db.Statement.Context, 0, sizes[0].Bytes, 0, 0); err != nil {
			return err
		}
		var op TaskPendingOp
		if err := db.Where("id=?", sizes[0].ID).Take(&op).Error; err != nil {
			return err
		}
		canonical, actual, err := CanonicalWikiAssetMetadataPayload(db, op.Payload)
		if err != nil {
			return err
		}
		if actual != key || canonical != string(op.Payload) {
			return ErrAssetNotVisible
		}
		r, err = ParseWikiAssetMetadataReceipt(op.Payload)
		if err != nil {
			return err
		}
	}
	return ErrAssetNotVisible
}

func wikiSQLiteMetadataNavigation(db *gorm.DB, p *WikiPage, r *WikiAssetMetadataReceipt, budget *wikiMetadataProofBudget) error {
	folders := map[string]bool{}
	parents := 0
	for _, nav := range r.Navigation {
		if err := db.Statement.Context.Err(); err != nil {
			return err
		}
		if err := wikiSQLiteBoundNavigation(db, nav, p, budget); err != nil {
			return err
		}
		if nav.Kind == "page" {
			parents++
			var headers []struct{ Bytes int64 }
			if err := db.Raw(`SELECT length(CAST(source_versions AS BLOB)) AS bytes
 FROM wiki_mcp_provenance WHERE page_id=? AND tenant_id=? AND knowledge_base_id=? LIMIT 2`,
				nav.ID, p.TenantID, p.KnowledgeBaseID).Scan(&headers).Error; err != nil {
				return err
			}
			if len(headers) != 1 || headers[0].Bytes < 1 || headers[0].Bytes > 256<<10 {
				return ErrAssetNotVisible
			}
			if err := budget.consume(db.Statement.Context, 0, headers[0].Bytes, 0, 0); err != nil {
				return err
			}
			var slug string
			if err := wikiMetadataScanRow(db, "SELECT slug FROM wiki_pages WHERE id=? AND tenant_id=? AND knowledge_base_id=? "+
				"AND deleted_at IS NULL", []any{nav.ID, p.TenantID, p.KnowledgeBaseID}, &slug); err != nil {
				return err
			}
			if slug != p.ParentSlug {
				return ErrAssetNotVisible
			}
			digest, err := WikiAssetMetadataParentPhysicalDigest(db, nav.ID, p.TenantID, p.KnowledgeBaseID)
			if err != nil {
				return err
			}
			if digest != nav.SHA256 {
				return ErrAssetNotVisible
			}
			var held int64
			if err := wikiMetadataScanRow(db, "SELECT count(*) FROM knowledge_asset_wiki_holds WHERE tenant_id=? AND page_id=? "+
				"AND resolved_at IS NULL", []any{p.TenantID, nav.ID}, &held); err != nil {
				return err
			}
			if held != 0 {
				return ErrAssetNotVisible
			}
		} else {
			folders[nav.ID] = true
			digest, err := WikiAssetMetadataPhysicalDigest(db, "folder", nav.ID, p.TenantID, p.KnowledgeBaseID)
			if err != nil {
				return err
			}
			if digest != nav.SHA256 {
				return ErrAssetNotVisible
			}
		}
	}
	if p.ParentSlug == "" && parents != 0 || p.ParentSlug != "" && parents != 1 {
		return ErrAssetNotVisible
	}
	seen := map[string]bool{}
	for id := p.FolderID; id != ""; {
		if seen[id] || !folders[id] || len(seen) >= 64 {
			return ErrAssetNotVisible
		}
		seen[id] = true
		var parent string
		if err := wikiMetadataScanRow(db, "SELECT COALESCE(parent_id,'') FROM wiki_folders WHERE id=? AND tenant_id=? AND knowledge_base_id=? "+
			"AND deleted_at IS NULL", []any{id, p.TenantID, p.KnowledgeBaseID}, &parent); err != nil {
			return err
		}
		id = parent
	}
	if len(seen) != len(folders) {
		return ErrAssetNotVisible
	}
	return nil
}

func wikiSQLiteBoundNavigation(db *gorm.DB, nav WikiAssetMetadataNavigation, p *WikiPage, budget *wikiMetadataProofBudget) error {
	table, columns, err := wikiMetadataPhysicalColumns(nav.Kind)
	if err != nil {
		return err
	}
	parts := make([]string, 0, len(columns))
	for _, column := range columns {
		parts = append(parts, `COALESCE(length(CAST("`+column+`" AS BLOB)),0)`)
	}
	var raw int64
	if err := wikiMetadataScanRow(db, "SELECT "+strings.Join(parts, "+")+" FROM "+table+" WHERE id=? AND tenant_id=? "+
		"AND knowledge_base_id=? AND deleted_at IS NULL", []any{nav.ID, p.TenantID, p.KnowledgeBaseID}, &raw); err != nil {
		return err
	}
	encoded, err := wikiMetadataHexTransportBytes(raw)
	if err != nil {
		return err
	}
	return budget.consume(db.Statement.Context, 0, raw, encoded, 0)
}
