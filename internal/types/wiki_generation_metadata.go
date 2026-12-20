package types

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"reflect"
	"sync/atomic"

	"gorm.io/gorm"
)

// NativeWikiGenerationMetadataOwner has exactly one implementation: the private
// transaction-local repository owner. Functions and promoted/custom wrappers
// cannot supply producer authority. No owner is stored in a context or returned.
type NativeWikiGenerationMetadataOwner interface {
	RevalidateWikiGenerationMetadata(budgetDB *gorm.DB, page *WikiPage, sourceVersions map[string]string) error
}

func nativeWikiGenerationMetadataOwnerValid(owner NativeWikiGenerationMetadataOwner) bool {
	if owner == nil {
		return false
	}
	t := reflect.TypeOf(owner)
	return t.Kind() == reflect.Pointer && t.Elem().PkgPath() == nativeBrowserOwnerPackage &&
		t.Elem().Name() == "nativeWikiGenerationMetadataOwner" && !reflect.ValueOf(owner).IsNil()
}

// Only this synchronous compositor constructs this mode. Ordinary/serving
// verifiers always use nil; neither a context flag nor a callback enables it.
type wikiGenerationMetadataMode struct {
	owner    NativeWikiGenerationMetadataOwner
	snapshot *wikiMetadataSnapshot
	active   atomic.Bool
	rows     map[string]wikiMetadataVerifiedCandidate
}

func (m *wikiGenerationMetadataMode) revalidate(db *gorm.DB, p *WikiPage, versions map[string]string) error {
	if m == nil || !m.active.Load() || !nativeWikiGenerationMetadataOwnerValid(m.owner) || !m.snapshot.owns(db) {
		return ErrAssetNotVisible
	}
	if err := m.owner.RevalidateWikiGenerationMetadata(db, p, versions); err != nil {
		return err
	}
	return db.Statement.Context.Err()
}

func (m *wikiGenerationMetadataMode) bind(db *gorm.DB, p *WikiPage) error {
	var unresolved int64
	if err := db.Raw("SELECT count(*) FROM knowledge_asset_wiki_holds WHERE tenant_id=? AND page_id=? AND resolved_at IS NULL", p.TenantID, p.ID).Scan(&unresolved).Error; err != nil {
		return err
	}
	if unresolved != 0 {
		return ErrAssetNotVisible
	}
	if err := wikiMetadataBoundCandidate(db, m.snapshot, p); err != nil {
		return err
	}
	digest, err := WikiAssetMetadataGoDigest(p)
	if err != nil {
		return err
	}
	physical, err := wikiMetadataVerifiedPhysical(db, m.snapshot, p)
	if err != nil {
		return err
	}
	if previous, found := m.rows[p.ID]; found {
		if previous.goDigest != digest || previous.physical != physical {
			return ErrAssetNotVisible
		}
	} else {
		m.rows[p.ID] = wikiMetadataVerifiedCandidate{goDigest: digest, physical: physical}
	}
	return nil
}

func (m *wikiGenerationMetadataMode) holds(db *gorm.DB, p *WikiPage, receipt *WikiAssetMetadataReceipt) error {
	var header struct{ Count, Bytes int64 }
	if err := db.Raw(`SELECT count(*) AS count,COALESCE(sum(
 COALESCE(length(CAST(trash_record_id AS BLOB)),0)+COALESCE(length(CAST(knowledge_id AS BLOB)),0)+64),0) AS bytes
 FROM knowledge_asset_wiki_holds WHERE tenant_id=? AND page_id=?`, p.TenantID, p.ID).Scan(&header).Error; err != nil {
		return err
	}
	if header.Count < 0 || header.Count > wikiMetadataRawLimit/64 || header.Bytes < header.Count*64 {
		return ErrAssetNotVisible
	}
	// Reserve row and worst-case JSON escaping/tuple allocations before reading.
	if err := m.snapshot.budget.consume(db.Statement.Context, 0, header.Bytes*8, 0, 0); err != nil {
		return err
	}
	var rows []struct {
		TrashRecordID, KnowledgeID string
		PageVersion                int
	}
	if err := db.Raw(`SELECT trash_record_id,knowledge_id,page_version FROM knowledge_asset_wiki_holds
 WHERE tenant_id=? AND page_id=? ORDER BY trash_record_id,knowledge_id LIMIT ?`, p.TenantID, p.ID, header.Count+1).Scan(&rows).Error; err != nil {
		return err
	}
	if int64(len(rows)) != header.Count {
		return ErrAssetNotVisible
	}
	identities := make([]any, 0, len(rows))
	for _, h := range rows {
		if h.TrashRecordID == "" || h.KnowledgeID == "" || len(h.TrashRecordID) > 36 || len(h.KnowledgeID) > 36 || h.PageVersion < 1 || h.PageVersion > p.Version {
			return ErrAssetNotVisible
		}
		identities = append(identities, []any{h.TrashRecordID, h.KnowledgeID, h.PageVersion})
	}
	encoded, err := json.Marshal(identities)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(encoded)
	if receipt.HoldSHA256 != hex.EncodeToString(sum[:]) {
		return ErrAssetNotVisible
	}
	return nil
}

// VerifyWikiGenerationMetadata checks one settled affected generated page inside
// an already owned generation transaction/snapshot. It returns only an error:
// no selected query, source/page capability or receipt can escape. Its complete
// producer owner replaces only the incompatible end-user source-read decision.
func VerifyWikiGenerationMetadata(query, originalSourceDB *gorm.DB, page *WikiPage, nativeOwner NativeWikiGenerationMetadataOwner) error {
	if query == nil || originalSourceDB == nil || query.Statement == nil || originalSourceDB.Statement == nil ||
		query.Statement.Context == nil || originalSourceDB.Statement.Context == nil || page == nil ||
		query.Statement.SkipHooks || originalSourceDB.Statement.SkipHooks || !nativeWikiGenerationMetadataOwnerValid(nativeOwner) {
		return ErrAssetNotVisible
	}
	if query.Config != nil && query.Dialector != nil && query.Name() == "postgres" {
		return verifyPGWikiGenerationMetadata(query, originalSourceDB, page, nativeOwner)
	}
	ctx := query.Statement.Context
	owner, ok := ctx.Value(wikiMetadataSnapshotKey{}).(*wikiMetadataSnapshot)
	if !ok || !owner.owns(query) || !owner.owns(originalSourceDB) || !LegacyReadGuardsEnabled(query) ||
		WikiVerifiedReadActive(ctx) || WikiVerifiedReadActive(originalSourceDB.Statement.Context) ||
		ctx.Value(wikiMetadataSelectedKey{}) != nil || ctx.Value(wikiMetadataStagingKey{}) != nil || ctx.Value(wikiMetadataProbeKey{}) != nil {
		return ErrAssetNotVisible
	}
	if _, owned := query.Statement.ConnPool.(gorm.TxCommitter); !owned {
		return ErrAssetNotVisible
	}
	mode := &wikiGenerationMetadataMode{owner: nativeOwner, snapshot: owner, rows: map[string]wikiMetadataVerifiedCandidate{}}
	mode.active.Store(true)
	defer mode.active.Store(false)
	var proof *wikiSQLiteMetadataProof
	// Before, ordinary and final proofs are synchronous and independent. Every
	// pass rehashes real producer inputs and checks all metadata and parents.
	for phase := 0; phase < 3; phase++ {
		if err := wikiMetadataBoundedProof(query, owner, func(work *gorm.DB) error {
			if err := mode.bind(work, page); err != nil {
				return err
			}
			if err := mode.revalidate(work, page, nil); err != nil {
				return err
			}
			affected, err := WikiAssetMetadataAffected(work, page)
			if err != nil {
				return err
			}
			if !affected {
				return ErrAssetNotVisible
			}
			if err := owner.reserveCandidate(work.Statement.Context, wikiMetadataCandidateFor(page)); err != nil {
				return err
			}
			proof, err = wikiSQLiteVerifyMetadataReservedMode(work, page, &owner.budget, false, false, mode)
			if err != nil {
				return err
			}
			if err := wikiMetadataVerifyTreeMode(work, page, proof, owner, nil, map[string]bool{}, mode); err != nil {
				return err
			}
			return mode.bind(work, page)
		}); err != nil {
			return err
		}
	}
	if proof == nil || proof.receipt == nil || !owner.owns(query) {
		return ErrAssetNotVisible
	}
	// Actual exact-row attestation is mandatory even though no output query is
	// returned. This private selected object exists only for this final call.
	selected := &wikiMetadataSelected{owner: owner, proofs: map[string]*wikiSQLiteMetadataProof{page.ID: proof}}
	return CheckWikiAssetMetadataAttestation(query.WithContext(context.WithValue(ctx, wikiMetadataSelectedKey{}, selected)), page)
}
