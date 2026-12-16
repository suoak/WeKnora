package repository

import (
	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

// Tests only: composes the real private source verifier and types preparation
// engine. Does not expose a source grant, construct approval or issue receipts.
// No production route calls the private prototype yet.
func PrepareSelectedSQLiteWikiMetadataForTest(query *gorm.DB, tenant uint64, kb string, pages []*types.WikiPage) (*gorm.DB, error) {
	verifier, err := newWikiSelectedBrowserSourceVerifier(query, tenant, kb)
	if err != nil {
		return nil, err
	}
	return types.PrepareWikiMetadataReadVerifiedPages(query, "wiki_pages", pages, verifier.before, verifier.ordinary, verifier.ordinary)
}

func VerifyOriginalWikiMetadataSourceForTest(db *gorm.DB, page *types.WikiPage) error {
	return verifyWikiMetadataSelectionSource(db, page)
}

func VerifyPrivateSelectedWikiMetadataSourceForTest(db *gorm.DB, page *types.WikiPage) error {
	verifier, err := newWikiSelectedBrowserSourceVerifier(db, page.TenantID, page.KnowledgeBaseID)
	if err != nil {
		return err
	}
	return verifier.before(db, page)
}

func VerifyPrivateSelectedWikiMetadataOrdinaryForTest(db *gorm.DB, page *types.WikiPage) error {
	verifier, err := newWikiSelectedBrowserSourceVerifier(db, page.TenantID, page.KnowledgeBaseID)
	if err != nil {
		return err
	}
	return verifier.ordinary(db, page)
}
