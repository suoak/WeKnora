package repository

import (
	"context"

	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

// Test-only access to the actual fixed SQLite selection callback. It does not
// construct or bypass a seal, receipt, source proof, operation owner or filter.
func PrepareSQLiteWikiMetadataForTest(query *gorm.DB) (*gorm.DB, error) {
	return prepareWikiSQLiteMetadataRead(query, "wiki_pages")
}

// SeedPreMetadataRepairForTest runs the pre-fence publication sequence using
// the ACTUAL current source proof, replacement/hold transaction and ordinary
// seal issuer. Only the NEW metadata issuer is absent, as in the shipped old
// implementation. This helper is compiled exclusively into repository tests;
// it is not a production grant, trigger bypass or synthetic seal/hash writer.
func SeedPreMetadataRepairForTest(ctx context.Context, db *gorm.DB, page *types.WikiPage) error {
	return withWikiMCPProofWrite(ctx, func() error {
		return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if err := lockAssetWikiRepair(ctx, tx); err != nil {
				return err
			}
			if err := beforeWikiMCPMutation(tx, ctx); err != nil {
				return err
			}
			replaced, err := replacePreservedWikiPage(ctx, tx, page)
			if err != nil {
				return err
			}
			if !replaced {
				return ErrWikiMCPUnverified
			}
			var saved types.WikiPage
			if err := readPreservingOutput(tx, page.ID, &saved); err != nil {
				return err
			}
			if err := sealWikiMCPMutation(tx, ctx, &saved); err != nil {
				return err
			}
			if err := sealWikiManualMutation(ctx, tx, nil, &saved); err != nil {
				return err
			}
			if err := sealWikiRecoveryPage(ctx, tx, &saved); err != nil {
				return err
			}
			*page = saved
			return nil
		})
	})
}

// CheckOrdinarySourceSealForTest independently validates the original normal
// seal against actual current verified source inputs, without treating that
// old seal as fresh-metadata authority or returning any protected body.
func CheckOrdinarySourceSealForTest(ctx context.Context, db *gorm.DB, page *types.WikiPage) error {
	p, _ := ctx.Value(wikiGenerationProofKey{}).(*wikiGenerationProof)
	if p == nil {
		return ErrWikiMCPUnverified
	}
	var seal WikiMCPProvenance
	if err := db.WithContext(ctx).Where("page_id=? AND tenant_id=? AND knowledge_base_id=?", page.ID,
		page.TenantID, page.KnowledgeBaseID).Take(&seal).Error; err != nil {
		return err
	}
	return verifyWikiSeal(page, p, &seal, nil, true)
}
