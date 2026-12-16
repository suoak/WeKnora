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
