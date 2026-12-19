package types

import (
	"context"
	"encoding/json"
	"strconv"

	"gorm.io/gorm"
)

type wikiMetadataOutputKey struct{}

// WithWikiMetadataOutputRead records final-response dependencies only. It is
// set at server-owned interactive query boundaries, never by request fields.
// It grants no read permission and does not disable any generation guard.
func WithWikiMetadataOutputRead(ctx context.Context) context.Context {
	return context.WithValue(ctx, wikiMetadataOutputKey{}, true)
}

// WithWikiMetadataWriteRead suppresses only response-ledger observations for
// private pre-write reads. All row/receipt/source/private guards still execute.
// A write must revalidate its exact output and caller before committing.
func WithWikiMetadataWriteRead(ctx context.Context) context.Context {
	return context.WithValue(ctx, wikiMetadataOutputKey{}, false)
}

type wikiMetadataObservation struct {
	Tenant                  uint64
	KB, Page, Key, GoSHA256 string
	Version                 int
}

// WikiAssetMetadataAffected inspects durable identity/lineage metadata only.
// It never returns a body or treats resolved_at as current authorization.
func WikiAssetMetadataAffected(db *gorm.DB, p *WikiPage) (bool, error) {
	if !AssetLifecycleGuardsEnabled(db) || p == nil {
		return false, nil
	}
	var held []string
	if err := db.Table("knowledge_asset_wiki_holds").Where(
		"tenant_id=? AND page_id=? AND resolved_at IS NOT NULL AND page_version<?", p.TenantID, p.ID, p.Version,
	).Pluck("knowledge_id", &held).Error; err != nil {
		return false, err
	}
	if len(held) == 0 {
		return false, nil
	}
	present := map[string]bool{}
	for _, ref := range p.SourceRefs {
		present[WikiSourceKnowledgeID(ref)] = true
	}
	var seal struct{ SourceVersions string }
	hasSeal, err := wikiMetadataHasProvenance(db)
	if err != nil {
		return false, err
	}
	if !hasSeal {
		return true, nil
	}
	if err := db.Raw("SELECT source_versions FROM wiki_mcp_provenance WHERE page_id=? AND tenant_id=? "+
		"AND knowledge_base_id=?", p.ID, p.TenantID, p.KnowledgeBaseID).Scan(&seal).Error; err != nil {
		return false, err
	}
	var versions map[string]string
	if json.Unmarshal([]byte(seal.SourceVersions), &versions) != nil {
		return true, nil
	}
	for _, id := range held {
		if !present[id] || versions[id] == "" {
			return true, nil
		}
	}
	return false, nil
}

func checkWikiAssetMetadataPage(db *gorm.DB, p *WikiPage) error {
	db = db.Session(&gorm.Session{NewDB: true})
	if db.Name() == "sqlite" && db.Statement.Context.Value(wikiMetadataStagingKey{}) != nil {
		return checkWikiMetadataStaging(db, p)
	}
	affected, err := WikiAssetMetadataAffected(db, p)
	if err != nil || !affected {
		return err
	}
	if db.Name() == "sqlite" {
		// A server-issued verified page-read guard proved this exact page's
		// current provenance and source closure before allowlisting it. The
		// ordinary verified-page guard revalidates each returned page after
		// this check; only exact same-KB allowlisted page IDs may pass here.
		if scope, ok := db.Statement.Context.Value(wikiVerifiedReadKey{}).(wikiVerifiedRead); ok && scope.Guard != nil && scope.PageRestricted && scope.KB == p.KnowledgeBaseID {
			ids := scope.PageIDs
			if scope.GenerationPages != nil {
				ids = scope.GenerationPages()
			}
			for _, id := range ids {
				if id == p.ID && id != "" {
					return nil
				}
			}
		}
		selected, ok := db.Statement.Context.Value(wikiMetadataSelectedKey{}).(*wikiMetadataSelected)
		if !ok || selected == nil || !selected.owner.owns(db) {
			return ErrAssetNotVisible
		}
		proof := selected.proofs[p.ID]
		if proof == nil {
			return ErrAssetNotVisible
		}
		goHash, err := WikiAssetMetadataGoDigest(p)
		if err != nil {
			return err
		}
		if proof.receipt.GoSHA256 != goHash {
			return ErrAssetNotVisible
		}
		return nil // complete private pre-count proof + exact-cell SQL bind; owner rechecks before outer completion
	}
	ready, err := WikiAssetMetadataSQLReady(db)
	if err != nil {
		return err
	}
	if !ready {
		return ErrAssetNotVisible
	}
	digest, err := WikiAssetMetadataGoDigest(p)
	if err != nil {
		return err
	}
	var rows []TaskPendingOp
	if err := db.Where("tenant_id=? AND scope=? AND scope_id=? AND task_type=? AND op='attested' AND "+
		"payload->>'page_id'=? AND payload->>'version'=? AND payload->>'go_sha256'=?",
		p.TenantID, WikiAssetMetadataAttestationScope, p.KnowledgeBaseID, "wiki:metadata_attestation",
		p.ID, strconv.Itoa(p.Version), digest).Limit(2).Find(&rows).Error; err != nil {
		return err
	}
	if len(rows) != 1 {
		return ErrAssetNotVisible
	}
	r, err := ParseWikiAssetMetadataReceipt(rows[0].Payload)
	if err != nil {
		return err
	}
	if r.Page != p.ID || r.KB != p.KnowledgeBaseID || r.Tenant != strconv.FormatUint(p.TenantID, 10) ||
		r.Version != p.Version || r.GoSHA256 != digest {
		return ErrAssetNotVisible
	}
	for _, ref := range p.SourceRefs {
		if r.SourceVersions[WikiSourceKnowledgeID(ref)] == "" {
			return ErrAssetNotVisible
		}
	}
	observed := wikiMetadataObservation{
		Tenant: p.TenantID, KB: p.KnowledgeBaseID, Page: p.ID,
		Version: p.Version, Key: rows[0].DedupKey, GoSHA256: digest,
	}
	if err := checkWikiMetadataObservation(db, observed); err != nil {
		return err
	}
	output, _ := db.Statement.Context.Value(wikiMetadataOutputKey{}).(bool)
	if output {
		if started, _, recordErr := beginNativeNObservation(db.Statement.Context, NativeWikiNamespaceNWikiRecord, NativeWikiNamespaceNBinding{ID: p.ID, KB: p.KnowledgeBaseID, Tenant: p.TenantID}); recordErr != nil {
			return recordErr
		} else if started {
			return ErrNativeWikiNamespaceN
		}
	}
	if scope, ok := db.Statement.Context.Value(legacyReadScopeContextKey).(*legacyReadScope); ok && output {
		scope.mu.Lock()
		if scope.wikiMetadata == nil {
			scope.wikiMetadata = map[string]wikiMetadataObservation{}
		}
		key := strconv.FormatUint(p.TenantID, 10) + ":" + p.KnowledgeBaseID + ":" + p.ID
		previous, exists := scope.wikiMetadata[key]
		if exists && previous != observed {
			scope.assetConflict = true
			scope.nativeFailureLocked()
		} else {
			if !exists {
				scope.nativeMutationLocked()
			}
			scope.wikiMetadata[key] = observed
		}
		conflict := scope.assetConflict
		scope.mu.Unlock()
		if conflict {
			return ErrAssetNotVisible
		}
	}
	return nil
}

// CheckWikiAssetMetadataAttestation rechecks the additional restrictive fresh
// metadata fence. Success is not a substitute for source/private/page guards.
func CheckWikiAssetMetadataAttestation(db *gorm.DB, p *WikiPage) error {
	return checkWikiAssetMetadataPage(db, p)
}

func checkWikiMetadataObservation(db *gorm.DB, o wikiMetadataObservation) error {
	if err := db.Statement.Context.Err(); err != nil {
		return err
	}
	row, err := WikiAssetMetadataRowDigestSQL("wiki_pages")
	if err != nil {
		return err
	}
	valid, receiptArguments, err := wikiAssetMetadataValidSQL(db, "wiki_pages", row)
	if err != nil {
		return err
	}
	// Accept the exact still-current row or the exact canonical protected
	// published snapshot. Both require the original private fresh receipt and
	// CURRENT source epochs/navigation; the old MD5 locator grants no rights.
	where := `wiki_pages.id=? AND wiki_pages.tenant_id=? AND wiki_pages.knowledge_base_id=?
 AND wiki_pages.version=? AND EXISTS(SELECT 1 FROM task_pending_ops metadata_receipt WHERE ` + valid + `
 AND metadata_receipt.dedup_key=? AND metadata_receipt.payload->>'go_sha256'=?)`
	args := append([]any{o.Page, o.Tenant, o.KB, o.Version}, receiptArguments...)
	args = append(args, o.Key, o.GoSHA256)
	var current bool
	if err := db.Raw("SELECT EXISTS(SELECT 1 FROM wiki_pages WHERE "+where+")", args...).Scan(&current).Error; err != nil {
		return err
	}
	if current {
		return nil
	}
	args = append([]any{o.Tenant}, args...)
	if err := db.Raw("SELECT EXISTS(SELECT 1 FROM "+WikiCanonicalPublishedRowsSQL()+" WHERE "+where+")",
		args...).Scan(&current).Error; err != nil {
		return err
	}
	if !current {
		return ErrAssetNotVisible
	}
	return nil
}

func checkWikiMetadataObserved(db *gorm.DB) error {
	scope, ok := db.Statement.Context.Value(legacyReadScopeContextKey).(*legacyReadScope)
	if !ok {
		return nil
	}
	scope.mu.Lock()
	observed := make([]wikiMetadataObservation, 0, len(scope.wikiMetadata))
	for _, o := range scope.wikiMetadata {
		observed = append(observed, o)
	}
	scope.mu.Unlock()
	for _, o := range observed {
		if err := checkWikiMetadataObservation(db, o); err != nil {
			return err
		}
	}
	return nil
}
