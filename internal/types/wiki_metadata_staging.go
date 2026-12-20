package types

import (
	"context"
	"reflect"
	"strconv"
	"sync/atomic"

	"gorm.io/gorm"
)

// CheckWikiMetadataStagedSourceEpochs compares data with the exact privately
// verified receipt during its existing ordinary phase. It exports no proof.
func CheckWikiMetadataStagedSourceEpochs(db *gorm.DB, page *WikiPage, versions map[string]string, epochs map[string][4]string) error {
	if db == nil || db.Statement == nil || db.Statement.Context == nil || page == nil {
		return ErrAssetNotVisible
	}
	if err := db.Statement.Context.Err(); err != nil {
		return err
	}
	if len(versions) == 0 || len(versions) > 2048 || len(epochs) != len(versions) {
		return ErrAssetNotVisible
	}
	s, ok := db.Statement.Context.Value(wikiMetadataStagingKey{}).(*wikiMetadataStaging)
	if !ok || s == nil || s.owner == nil || s.proof == nil || s.proof.receipt == nil {
		return ErrAssetNotVisible
	}
	if owner, ok := db.Statement.Context.Value(wikiMetadataSnapshotKey{}).(*wikiMetadataSnapshot); !ok || owner != s.owner {
		return ErrAssetNotVisible
	}
	for id, version := range versions {
		epoch, present := epochs[id]
		generation, err := strconv.ParseUint(epoch[2], 10, 64)
		if id == "" || len(id) > 36 || !wikiMetadataHex(version) || !present ||
			epoch[0] != strconv.FormatUint(page.TenantID, 10) || epoch[1] != page.KnowledgeBaseID ||
			err != nil || generation == 0 || strconv.FormatUint(generation, 10) != epoch[2] || len(epoch[3]) != 32 {
			return ErrAssetNotVisible
		}
		for _, c := range epoch[3] {
			if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
				return ErrAssetNotVisible
			}
		}
	}
	if err := checkWikiMetadataStaging(db, page); err != nil {
		return err
	}
	if !reflect.DeepEqual(versions, s.proof.receipt.SourceVersions) || !reflect.DeepEqual(epochs, s.proof.receipt.SourceEpochs) {
		return ErrAssetNotVisible
	}
	return db.Statement.Context.Err()
}

type wikiMetadataStagingKey struct{}

// This phase-local observation is NOT a selected-set or SQL capability. It
// lets the ordinary full source/seal verifier recheck the exact candidate
// without recursively needing the final pre-count set it is helping prove.
// No public predicate reads this key; COUNT still denies affected rows.
type wikiMetadataStaging struct {
	owner     *wikiMetadataSnapshot
	authority WikiReadAuthoritySnapshot
	proof     *wikiSQLiteMetadataProof
	active    atomic.Bool
}

func withWikiMetadataStaging(db *gorm.DB, page *WikiPage, proof *wikiSQLiteMetadataProof,
	verify func(*gorm.DB) error,
) error {
	if db == nil || db.Statement == nil || db.Statement.Context == nil || page == nil || proof == nil ||
		proof.receipt == nil || verify == nil {
		return ErrAssetNotVisible
	}
	ctx := db.Statement.Context
	owner, ok := ctx.Value(wikiMetadataSnapshotKey{}).(*wikiMetadataSnapshot)
	if !ok || !owner.owns(db) || ctx.Value(wikiMetadataStagingKey{}) != nil {
		return ErrAssetNotVisible
	}
	staging := &wikiMetadataStaging{owner: owner, authority: owner.authority, proof: proof}
	staging.active.Store(true)
	defer staging.active.Store(false)
	scoped := context.WithValue(ctx, wikiMetadataStagingKey{}, staging)
	work := db.WithContext(scoped).Session(&gorm.Session{NewDB: true})
	if err := checkWikiMetadataStaging(work, page); err != nil {
		return err
	}
	if err := verify(work); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return checkWikiMetadataStaging(work, page)
}

func checkWikiMetadataStaging(db *gorm.DB, page *WikiPage) error {
	if db == nil || db.Statement == nil || db.Statement.Context == nil || page == nil {
		return ErrAssetNotVisible
	}
	ctx := db.Statement.Context
	if err := ctx.Err(); err != nil {
		return err
	}
	s, ok := ctx.Value(wikiMetadataStagingKey{}).(*wikiMetadataStaging)
	if !ok || s == nil || !s.active.Load() || !s.owner.owns(db) || !s.authority.Matches(ctx) {
		return ErrAssetNotVisible
	}
	r := s.proof.receipt
	goHash, err := WikiAssetMetadataGoDigest(page)
	if err != nil {
		return err
	}
	if r.Page != page.ID || r.KB != page.KnowledgeBaseID || r.Version != page.Version || goHash != r.GoSHA256 {
		return ErrAssetNotVisible
	}
	physical, err := WikiAssetMetadataPhysicalDigest(db, "page", page.ID, page.TenantID, page.KnowledgeBaseID)
	if err != nil {
		return err
	}
	if physical != r.RowSHA256 {
		return ErrAssetNotVisible
	}
	// Reuse no source boolean: recheck the exact private receipt/epoch/nav
	// proof at both edges of this bounded phase. Ordinary source CONTENT and
	// HMAC verification is the callback's mandatory independent obligation.
	current, err := wikiSQLiteVerifyMetadataWork(db, page, &s.owner.budget, false)
	if err != nil {
		return err
	}
	if current.key != s.proof.key {
		return ErrAssetNotVisible
	}
	return nil
}
