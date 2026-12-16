package repository

import (
	"encoding/json"

	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

// Both generated and manual branches must prove a bounded, duplicate-safe
// physical object before classifying it. The existing pure closure parser
// validates UTF-8, unique nonempty keys, <=2048 entries and lowercase hex
// versions. Its opaque-key syntax also admits the reserved manual key; only
// the separate existing manual protocol can authorize that one-key object.
func wikiMetadataSealVersions(raw string) (map[string]string, error) {
	keys, err := wikiSelectedSealSources(raw)
	if err != nil {
		return nil, err
	}
	if keys[wikiManualProofKey] && len(keys) != 1 {
		return nil, ErrWikiMCPUnverified
	}
	var versions map[string]string
	if json.Unmarshal([]byte(raw), &versions) != nil || len(versions) != len(keys) {
		return nil, ErrWikiMCPUnverified
	}
	return versions, nil
}

// Read size first, charge the operation budget, then bind every variable-size
// seal field in the hydration predicate. A same-tx fault cannot replace a small
// observation with an oversized field between header and Take. No receipt or
// permission is issued by observing a seal or its length.
func readWikiMetadataSeal(sourceDB, budgetDB *gorm.DB, page *types.WikiPage) (*WikiMCPProvenance, map[string]string, error) {
	if sourceDB == nil || budgetDB == nil || sourceDB.Statement == nil || sourceDB.Statement.Context == nil ||
		budgetDB.Statement == nil || budgetDB.Statement.Context == nil {
		return nil, nil, types.ErrAssetNotVisible
	}
	if err := sourceDB.Statement.Context.Err(); err != nil {
		return nil, nil, err
	}
	if err := budgetDB.Statement.Context.Err(); err != nil {
		return nil, nil, err
	}
	if page == nil || page.ID == "" || len(page.ID) > 36 || page.TenantID == 0 || page.KnowledgeBaseID == "" ||
		len(page.KnowledgeBaseID) > 36 || !wikiSamePool(sourceDB.Statement.ConnPool, budgetDB.Statement.ConnPool) {
		return nil, nil, types.ErrAssetNotVisible
	}
	// Zero-byte validation performs no SQL and grants nothing. It proves the
	// budget belongs to THIS actual owner tx before even the header query.
	if err := types.ReserveWikiMetadataSourceBytes(budgetDB, 0); err != nil {
		return nil, nil, err
	}
	var headers []struct{ Versions, PageHash, DependencyHash int64 }
	if err := sourceDB.Raw(`SELECT COALESCE(length(CAST(source_versions AS BLOB)),0) AS versions,
 COALESCE(length(CAST(page_sha256 AS BLOB)),0) AS page_hash,
 COALESCE(length(CAST(dependency_sha256 AS BLOB)),0) AS dependency_hash
 FROM wiki_mcp_provenance WHERE page_id=? AND tenant_id=? AND knowledge_base_id=? LIMIT 2`,
		page.ID, page.TenantID, page.KnowledgeBaseID).Scan(&headers).Error; err != nil {
		return nil, nil, err
	}
	if len(headers) != 1 || headers[0].Versions <= 0 || headers[0].Versions > 256<<10 ||
		headers[0].PageHash != 64 || headers[0].DependencyHash != 64 {
		return nil, nil, types.ErrAssetNotVisible
	}
	h := headers[0]
	if err := types.ReserveWikiMetadataSourceBytes(budgetDB, h.Versions+h.PageHash+h.DependencyHash+512); err != nil {
		return nil, nil, err
	}
	var seal WikiMCPProvenance
	if err := sourceDB.Where(`page_id=? AND tenant_id=? AND knowledge_base_id=?
 AND COALESCE(length(CAST(source_versions AS BLOB)),0)=?
 AND COALESCE(length(CAST(page_sha256 AS BLOB)),0)=?
 AND COALESCE(length(CAST(dependency_sha256 AS BLOB)),0)=?`,
		page.ID, page.TenantID, page.KnowledgeBaseID, h.Versions, h.PageHash, h.DependencyHash).Take(&seal).Error; err != nil {
		return nil, nil, err
	}
	if seal.PageID != page.ID || seal.TenantID != page.TenantID || seal.KnowledgeBaseID != page.KnowledgeBaseID {
		return nil, nil, types.ErrAssetNotVisible
	}
	versions, err := wikiMetadataSealVersions(seal.SourceVersions)
	if err != nil {
		return nil, nil, err
	}
	return &seal, versions, nil
}

func verifyWikiMetadataSealUnchanged(sourceDB, budgetDB *gorm.DB, page *types.WikiPage, expected *WikiMCPProvenance) error {
	current, _, err := readWikiMetadataSeal(sourceDB, budgetDB, page)
	if err != nil {
		return err
	}
	if expected == nil || *current != *expected {
		return types.ErrAssetNotVisible
	}
	return sourceDB.Statement.Context.Err()
}

func readBoundedWikiMetadataOrdinarySeal(db *gorm.DB, page *types.WikiPage) (*WikiMCPProvenance, error) {
	seal, _, err := readWikiMetadataSeal(db, db, page)
	return seal, err
}
