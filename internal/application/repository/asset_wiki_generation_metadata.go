package repository

import (
	"context"
	"errors"
	"sync/atomic"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

// Constructed only at the settled-generated repair branch and the matching
// private capture verify/recheck boundaries, and independently reached PG
// persisted parents. Never returned, registered,
// installed in context, or accepted from request/model data.
type nativeWikiGenerationMetadataOwner struct {
	self        *nativeWikiGenerationMetadataOwner
	pg          *wikiPGGenerationOwnerState
	capture     *wikiSelectedCapture
	root        *types.WikiPage
	rootDigest  string
	proofDigest string
	started     atomic.Bool
	active      atomic.Bool
}

func (o *nativeWikiGenerationMetadataOwner) RevalidateWikiGenerationMetadata(budgetDB *gorm.DB, page *types.WikiPage, versions map[string]string) (result error) {
	if budgetDB != nil && budgetDB.Config != nil && budgetDB.Dialector != nil && budgetDB.Name() == "postgres" {
		return o.revalidatePGGenerationMetadata(budgetDB, page, versions)
	}
	if o == nil || !o.active.Load() || o.capture == nil || o.root == nil ||
		budgetDB == nil || budgetDB.Statement == nil || budgetDB.Statement.Context == nil || page == nil {
		return types.ErrAssetNotVisible
	}
	c := o.capture
	if c.db != nil && c.db.Statement != nil && c.db.Statement.Context != nil {
		if err := c.db.Statement.Context.Err(); err != nil {
			return err
		}
	}
	if c.db == nil || c.db.Statement == nil || !wikiSamePool(c.db.Statement.ConnPool, budgetDB.Statement.ConnPool) ||
		!c.authority.MatchesOriginal(c.db.Statement.Context) || page.TenantID != o.root.TenantID ||
		page.KnowledgeBaseID != o.root.KnowledgeBaseID || page.DeletedAt.Valid ||
		page.LastEditSource != types.WikiEditSourcePipeline || page.LastEditorID != "" {
		return types.ErrAssetNotVisible
	}
	if len(page.SourceRefs) == 0 && page.PageType != types.WikiPageTypeIndex {
		return ErrWikiMCPUnverified
	}
	if _, owned := c.db.Statement.ConnPool.(gorm.TxCommitter); !owned {
		return types.ErrAssetNotVisible
	}
	// All values originate from the real capture. Only cancellation/deadline
	// arrive from proof work; page guards/staging/selected contexts never do.
	original := c.db.Statement.Context
	if err := original.Err(); err != nil {
		return err
	}
	proofCtx := budgetDB.Statement.Context
	deadline, bounded := proofCtx.Deadline()
	if !bounded {
		return types.ErrAssetNotVisible
	}
	sourceCtx, cancel := context.WithDeadline(original, deadline)
	stop := context.AfterFunc(proofCtx, cancel)
	defer func() {
		stop()
		cancel()
		if err := proofCtx.Err(); err != nil {
			if result == nil || wikiGenerationMetadataCancellationOnly(result) {
				result = err
			} else {
				result = errors.Join(result, err)
			}
		}
	}()
	if err := proofCtx.Err(); err != nil {
		return err
	}
	source := c.db.Session(&gorm.Session{NewDB: true, Context: sourceCtx, Initialized: true}).Session(&gorm.Session{})
	// Re-capture the real authority on this bounded derivative, then run the
	// same existing currentSources implementation, including its strict
	// MatchesOriginal check. No capability or function object is copied.
	authority, err := types.CaptureWikiProducerAuthority(sourceCtx, access.WikiReadIdentity)
	if err != nil {
		return err
	}
	current := &wikiSelectedCapture{db: source, proof: c.proof, authority: authority, initialized: true}
	if err := types.ReserveWikiMetadataSourceBytes(budgetDB, wikiGenerationMetadataProofBytes(c.proof)); err != nil {
		return err
	}
	proofDigest := wikiDigest(c.proof)
	if o.proofDigest == "" && page.ID == o.root.ID {
		o.proofDigest = proofDigest
	}
	if proofDigest != o.proofDigest {
		return ErrWikiMCPInputsChanged
	}
	rootDigest, err := types.WikiAssetMetadataGoDigest(o.root)
	if o.rootDigest == "" && page.ID == o.root.ID {
		o.rootDigest = rootDigest
	}
	if err != nil || rootDigest != o.rootDigest {
		return types.ErrAssetNotVisible
	}
	if page.ID == o.root.ID {
		digest, err := types.WikiAssetMetadataGoDigest(page)
		if err != nil || digest != o.rootDigest || page.Version != o.root.Version {
			return types.ErrAssetNotVisible
		}
	} else if err := o.verifyParent(source, budgetDB, page); err != nil {
		return err
	}
	seal, actual, err := readWikiMetadataSeal(source, budgetDB, page)
	if err != nil {
		return err
	}
	if isWikiManualSeal(seal) {
		return types.ErrAssetNotVisible
	}
	ids, err := wikiSelectedSealSources(seal.SourceVersions)
	if err != nil {
		return err
	}
	if versions != nil {
		if len(versions) != len(actual) {
			return types.ErrAssetNotVisible
		}
		for id, version := range actual {
			if versions[id] != version {
				return types.ErrAssetNotVisible
			}
		}
	}
	if err := reserveWikiMetadataSourceInputsWithBudget(source, budgetDB, page.TenantID, page.KnowledgeBaseID, ids); err != nil {
		return err
	}
	fresh, err := current.currentSources(page, ids)
	if err != nil {
		return err
	}
	if len(fresh.Sources) != len(actual) {
		return ErrWikiMCPInputsChanged
	}
	for id, version := range actual {
		if fresh.Sources[id] != version {
			return ErrWikiMCPInputsChanged
		}
	}
	if err := verifyWikiSeal(page, fresh, seal, ids, true); err != nil {
		return err
	}
	if err := verifyWikiMetadataSealUnchanged(source, budgetDB, page, seal); err != nil {
		return err
	}
	epoch, err := readWikiMCPEpoch(source, c.proof.KB)
	if err != nil {
		return err
	}
	if epoch != c.start || !o.active.Load() || !c.authority.MatchesOriginal(original) || wikiDigest(c.proof) != o.proofDigest {
		return ErrWikiMCPInputsChanged
	}
	return sourceCtx.Err()
}

// Normalize only pure proof cancellation. A joined dependency/close failure
// must keep its identity even when cancellation is one of its causes.
func wikiGenerationMetadataCancellationOnly(err error) bool {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		causes := joined.Unwrap()
		if len(causes) == 0 {
			return false
		}
		for _, cause := range causes {
			if !wikiGenerationMetadataCancellationOnly(cause) {
				return false
			}
		}
		return true
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		return wikiGenerationMetadataCancellationOnly(wrapped.Unwrap())
	}
	return err == context.Canceled || err == context.DeadlineExceeded
}

// A non-root page must be an actual current ancestor of the bound root.
// Header sizes are charged before loading each persisted parent_slug.
func (o *nativeWikiGenerationMetadataOwner) verifyParent(source, budget *gorm.DB, page *types.WikiPage) error {
	seen := map[string]bool{}
	for slug := o.root.ParentSlug; slug != "" && len(seen) < 64; {
		if seen[slug] {
			return types.ErrAssetNotVisible
		}
		seen[slug] = true
		var headers []struct {
			ID      string
			Version int
			Bytes   int64
		}
		if err := types.ReserveWikiMetadataSourceBytes(budget, 2*512); err != nil {
			return err
		}
		// SQLite does not enforce VARCHAR length or INTEGER affinity. Return
		// only bounded scalar headers; keep malformed matches as sentinel rows
		// so a second malformed parent cannot disappear from duplicate checks.
		if err := source.Raw(`SELECT CASE WHEN typeof(id)='text' AND length(CAST(id AS BLOB)) BETWEEN 1 AND 36 THEN id ELSE NULL END AS id,
 CASE WHEN typeof(version)='integer' AND version BETWEEN 1 AND 2147483647 THEN version ELSE 0 END AS version,
 COALESCE(length(CAST(parent_slug AS BLOB)),0) AS bytes
 FROM wiki_pages WHERE tenant_id=? AND knowledge_base_id=? AND slug=? AND deleted_at IS NULL LIMIT 2`,
			o.root.TenantID, o.root.KnowledgeBaseID, slug).Scan(&headers).Error; err != nil {
			return err
		}
		if len(headers) != 1 || headers[0].ID == "" || len(headers[0].ID) > 36 || headers[0].Version < 1 || headers[0].Bytes < 0 {
			return types.ErrAssetNotVisible
		}
		h := headers[0]
		if err := types.ReserveWikiMetadataSourceBytes(budget, h.Bytes+512); err != nil {
			return err
		}
		if h.ID == page.ID {
			if h.Version != page.Version {
				return types.ErrAssetNotVisible
			}
			return nil
		}
		var next []struct{ Parent string }
		if err := source.Raw(`SELECT COALESCE(parent_slug,'') AS parent FROM wiki_pages
 WHERE id=? AND tenant_id=? AND knowledge_base_id=? AND version=? AND deleted_at IS NULL
 AND COALESCE(length(CAST(parent_slug AS BLOB)),0)=? LIMIT 2`, h.ID, o.root.TenantID, o.root.KnowledgeBaseID, h.Version, h.Bytes).Scan(&next).Error; err != nil {
			return err
		}
		if len(next) != 1 {
			return types.ErrAssetNotVisible
		}
		slug = next[0].Parent
	}
	return types.ErrAssetNotVisible
}

func wikiGenerationMetadataProofBytes(p *wikiGenerationProof) int64 {
	if p == nil {
		return 0
	}
	raw := int64(1024)
	for _, values := range []map[string]string{p.Sources, p.SourceAliases, p.Epochs, p.InputStamps} {
		for id, value := range values {
			raw += int64(len(id)+len(value))*6 + 64
		}
	}
	for id := range p.SelectedSources {
		raw += int64(len(id))*6 + 64
	}
	return raw
}
