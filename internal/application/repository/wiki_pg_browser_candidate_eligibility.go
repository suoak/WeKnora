package repository

import (
	"errors"

	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

// Eligibility is only a restrictive metadata prefilter. A true result grants
// nothing: the fixed candidate verifier, receipt issuer and final guards still
// run. Only false-without-error may exclude this candidate and mark partial.
func wikiPGBrowserCandidateMetadataEligible(db *gorm.DB, page *types.WikiPage) (eligible bool, result error) {
	if db == nil || db.Config == nil || db.Dialector == nil || db.Statement == nil || db.Statement.Context == nil ||
		db.Name() != "postgres" || !types.AssetLifecycleGuardsEnabled(db) || page == nil ||
		page.ID == "" || page.TenantID == 0 || page.KnowledgeBaseID == "" || page.Version < 1 || page.DeletedAt.Valid {
		return false, types.ErrAssetNotVisible
	}
	ctx := db.Statement.Context
	defer func() {
		if err := ctx.Err(); err != nil {
			eligible = false
			if result == nil || wikiGenerationMetadataCancellationOnly(result) {
				result = err
			} else if !errors.Is(result, err) {
				result = errors.Join(result, err)
			}
		}
	}()
	if db.Error != nil {
		return false, db.Error
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if _, owned := db.Statement.ConnPool.(gorm.TxCommitter); !owned {
		return false, types.ErrAssetNotVisible
	}
	// Reuse the complete ordinary deferred predicate. Its capability/schema
	// reads occur in this execution context; builder/query failures remain errors.
	predicate, err := types.WikiAssetMetadataReadPredicate(db, "p")
	if err != nil {
		return false, err
	}
	var rows []struct {
		Version  int
		Eligible bool
	}
	err = db.Session(&gorm.Session{NewDB: true}).Raw(`SELECT p.version, COALESCE((?),false) AS eligible
 FROM wiki_pages p WHERE p.tenant_id=? AND p.knowledge_base_id=? AND p.id=?
 AND p.deleted_at IS NULL LIMIT 2`, predicate, page.TenantID, page.KnowledgeBaseID, page.ID).Scan(&rows).Error
	if err != nil {
		return false, err
	}
	if len(rows) != 1 || rows[0].Version != page.Version {
		return false, ErrWikiMCPInputsChanged
	}
	return rows[0].Eligible, nil
}
