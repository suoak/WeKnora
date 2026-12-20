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

// Test-only composition of actual source verification and nongrant prepared
// row verification. The observer cannot replace/skip the real source checker.
func VerifySelectedPreparedWikiPageForTest(query *gorm.DB, page *types.WikiPage, observe func(*types.WikiPage)) error {
	verifier, err := newWikiSelectedBrowserSourceVerifier(query, page.TenantID, page.KnowledgeBaseID)
	if err != nil {
		return err
	}
	before := func(db *gorm.DB, candidate *types.WikiPage) error {
		if observe != nil {
			observe(candidate)
		}
		return verifier.before(db, candidate)
	}
	prepared, err := types.PrepareWikiMetadataReadVerifiedPages(query, "wiki_pages", []*types.WikiPage{page}, before, verifier.ordinary, verifier.ordinary)
	if err != nil {
		return err
	}
	return types.VerifyWikiMetadataPreparedPage(prepared, page, before, verifier.ordinary, verifier.ordinary)
}
