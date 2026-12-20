package types

import (
	"context"
	"errors"
	"reflect"
	"sync/atomic"

	"gorm.io/gorm"
)

type pgGenerationMetadataKey struct{}
type pgGenerationMetadataPhase struct {
	owner            NativeWikiGenerationMetadataOwner
	pool, configPool gorm.ConnPool
	ctx              context.Context
	tenant           uint64
	kb, id, digest   string
	version          int
	active           atomic.Bool
}

func pgGenerationSamePool(a, b gorm.ConnPool) bool {
	t := reflect.TypeOf(a)
	return t != nil && t.Comparable() && t == reflect.TypeOf(b) && a == b
}

// Only the existing nominal native compositor enters this PG mode. No caller
// can supply a phase, success callback or returned source/page capability.
func verifyPGWikiGenerationMetadata(query, source *gorm.DB, page *WikiPage, owner NativeWikiGenerationMetadataOwner) (result error) {
	if query.Config == nil || source.Config == nil || source.Dialector == nil || source.Name() != "postgres" ||
		!AssetLifecycleGuardsEnabled(query) || !LegacyReadGuardsEnabled(query) ||
		!AssetLifecycleGuardsEnabled(source) || !LegacyReadGuardsEnabled(source) ||
		page.ID == "" || page.TenantID == 0 || page.KnowledgeBaseID == "" || page.DeletedAt.Valid ||
		page.LastEditSource != WikiEditSourcePipeline || page.LastEditorID != "" ||
		query.Statement.Context != source.Statement.Context ||
		!pgGenerationSamePool(query.Statement.ConnPool, source.Statement.ConnPool) ||
		!pgGenerationSamePool(query.Config.ConnPool, source.Config.ConnPool) {
		return ErrAssetNotVisible
	}
	if query.Error != nil {
		return query.Error
	}
	if source.Error != nil {
		return source.Error
	}
	original := query.Statement.Context
	if err := original.Err(); err != nil {
		return err
	}
	if _, ok := query.Statement.ConnPool.(gorm.TxCommitter); !ok {
		return ErrAssetNotVisible
	}
	if WikiVerifiedReadActive(original) || original.Value(pgGenerationMetadataKey{}) != nil ||
		original.Value(pgBrowserCandidateKey{}) != nil || original.Value(wikiMetadataSnapshotKey{}) != nil ||
		original.Value(wikiMetadataSelectedKey{}) != nil || original.Value(wikiMetadataStagingKey{}) != nil ||
		original.Value(wikiMetadataProbeKey{}) != nil {
		return ErrAssetNotVisible
	}
	// Fixed invocation zero is deny-only owner/capture/context validation before
	// ANY SQL. The repository's one-use owner must subsequently perform actual
	// source work; this invocation alone cannot establish a page phase.
	if err := owner.RevalidateWikiGenerationMetadata(query, page, nil); err != nil {
		return err
	}
	bounded, cancel := context.WithTimeout(original, wikiMetadataProofDuration)
	defer cancel()
	defer func() {
		if err := bounded.Err(); err != nil {
			if result == nil {
				result = err
			} else if !errors.Is(result, err) {
				result = errors.Join(result, err)
			}
		}
	}()
	work := query.WithContext(bounded)
	// Fixed invocation one independently rehashes ORIGINAL producer sources.
	if err := owner.RevalidateWikiGenerationMetadata(work, page, nil); err != nil {
		return err
	}
	digest, err := WikiAssetMetadataGoDigest(page)
	if err != nil {
		return err
	}
	phase := &pgGenerationMetadataPhase{owner: owner, pool: query.Statement.ConnPool, configPool: query.Config.ConnPool,
		tenant: page.TenantID, kb: page.KnowledgeBaseID, id: page.ID, version: page.Version, digest: digest}
	phase.ctx = context.WithValue(bounded, pgGenerationMetadataKey{}, phase)
	phase.active.Store(true)
	defer phase.active.Store(false)
	full := query.WithContext(phase.ctx)
	if err := CheckAssetWikiPageRead(full, page); err != nil {
		return err
	}
	// Fixed invocation two runs shared full verification and independently proves
	// every persisted parent; maps supplied to the interface are never authority.
	if err := owner.RevalidateWikiGenerationMetadata(full, page, nil); err != nil {
		return err
	}
	// Fixed invocation three repeats ORIGINAL source/row/seal/epoch checks after
	// the entire parent tree; no page-phase value enters those source checks.
	if err := owner.RevalidateWikiGenerationMetadata(work, page, nil); err != nil {
		return err
	}
	if err := CheckAssetWikiPageRead(full, page); err != nil {
		return err
	}
	return bounded.Err()
}

func (p *pgGenerationMetadataPhase) matches(db *gorm.DB, page *WikiPage) bool {
	if p == nil || !p.active.Load() || !nativeWikiGenerationMetadataOwnerValid(p.owner) || db == nil ||
		db.Config == nil || db.Dialector == nil || db.Name() != "postgres" || db.Statement == nil ||
		db.Statement.Context != p.ctx || p.ctx.Err() != nil || page == nil || page.DeletedAt.Valid ||
		page.TenantID != p.tenant || page.KnowledgeBaseID != p.kb || page.ID != p.id || page.Version != p.version ||
		!pgGenerationSamePool(p.pool, db.Statement.ConnPool) || !pgGenerationSamePool(p.configPool, db.Config.ConnPool) {
		return false
	}
	digest, err := WikiAssetMetadataGoDigest(page)
	return err == nil && digest == p.digest
}
