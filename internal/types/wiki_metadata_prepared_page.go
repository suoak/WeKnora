package types

import "gorm.io/gorm"

// VerifyWikiMetadataPreparedPage is PRIVATE verification only. It returns no
// row, page guard, approved-set object, Boolean capability or receipt. A final
// native read must separately intersect its complete physical query membership
// with successful ordinary/recursive-parent proof and the existing metadata
// predicate BEFORE constructing any output marker or computing public totals.
// In particular, metadata's unaffected-row exemption is not source authority.
func VerifyWikiMetadataPreparedPage(db *gorm.DB, page *WikiPage,
	before, ordinary, final func(*gorm.DB, *WikiPage) error,
) error {
	if db == nil || db.Statement == nil || db.Statement.Context == nil || page == nil ||
		before == nil || ordinary == nil || final == nil {
		return ErrAssetNotVisible
	}
	ctx := db.Statement.Context
	if err := ctx.Err(); err != nil {
		return err
	}
	owner, owned := ctx.Value(wikiMetadataSnapshotKey{}).(*wikiMetadataSnapshot)
	selected, complete := ctx.Value(wikiMetadataSelectedKey{}).(*wikiMetadataSelected)
	if !owned || !complete || selected == nil || selected.owner != owner || !owner.owns(db) ||
		page.TenantID == 0 || WorkspaceWebReadTenant(ctx) != page.TenantID || WikiVerifiedReadActive(ctx) ||
		ctx.Value(wikiMetadataStagingKey{}) != nil || ctx.Value(wikiMetadataProbeKey{}) != nil {
		return ErrAssetNotVisible
	}
	var proof *wikiSQLiteMetadataProof
	var affected bool
	var goDigest, physical string
	verify := func(work *gorm.DB, callback func(*gorm.DB, *WikiPage) error, expected bool) error {
		if err := wikiMetadataBoundCandidate(work, owner, page); err != nil {
			return err
		}
		currentGo, err := WikiAssetMetadataGoDigest(page)
		if err != nil {
			return err
		}
		currentPhysical, err := wikiMetadataVerifiedPhysical(work, owner, page)
		if err != nil {
			return err
		}
		if expected && (currentGo != goDigest || currentPhysical != physical) {
			return ErrAssetNotVisible
		}
		currentAffected, err := WikiAssetMetadataAffected(work, page)
		if err != nil {
			return err
		}
		if expected && currentAffected != affected {
			return ErrAssetNotVisible
		}
		if !expected {
			affected, goDigest, physical = currentAffected, currentGo, currentPhysical
			if affected {
				proof = selected.proofs[page.ID]
				if proof == nil || proof.receipt == nil || proof.receipt.GoSHA256 != goDigest {
					return ErrAssetNotVisible
				}
			}
		}
		// This SAME tree is mandatory for UNAFFECTED roots as well. Parent
		// reads retain tenant/KB/private/source authority and bounded depth;
		// affected parents still require the real private receipt verifier.
		if err := wikiMetadataVerifyTree(work, page, proof, owner,
			wikiMetadataVerifiedOrdinary(owner, before, callback), map[string]bool{}); err != nil {
			return err
		}
		afterGo, err := WikiAssetMetadataGoDigest(page)
		if err != nil {
			return err
		}
		afterPhysical, err := wikiMetadataVerifiedPhysical(work, owner, page)
		if err != nil {
			return err
		}
		if afterGo != goDigest || afterPhysical != physical || !owner.owns(work) {
			return ErrAssetNotVisible
		}
		return work.Statement.Context.Err()
	}
	if err := wikiMetadataBoundedProof(db, owner, func(work *gorm.DB) error { return verify(work, ordinary, false) }); err != nil {
		return err
	}
	if affected {
		// Prepare already registered the same affected row's complete final
		// source/parent proof. Do not overwrite/double-register its immutable
		// finish key or construct a second metadata approval object.
		return nil
	}
	return owner.addFinish(wikiMetadataCandidateFor(page), "ordinary-unaffected:"+goDigest+":"+physical,
		func(current *gorm.DB) error {
			return wikiMetadataBoundedProof(current, owner, func(work *gorm.DB) error { return verify(work, final, true) })
		})
}
