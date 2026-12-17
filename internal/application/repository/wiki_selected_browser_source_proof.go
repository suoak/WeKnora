package repository

import (
	"context"
	"errors"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

// PRIVATE prototype only. No public browser entry, producer capability, source
// read grant, receipt issuer or local-published switch is installed here.
// The exact pre-browser context belongs to the existing operation owner.
type wikiSelectedBrowserSourceVerifier struct {
	owner      *wikiSQLiteSnapshot
	tenant     uint64
	kb         string
	manualOnly bool
}

func newWikiSelectedBrowserSourceVerifier(db *gorm.DB, tenant uint64, kb string) (*wikiSelectedBrowserSourceVerifier, error) {
	if db == nil || db.Statement == nil || db.Statement.Context == nil || tenant == 0 || kb == "" || len(kb) > 36 {
		return nil, types.ErrAssetNotVisible
	}
	ctx := db.Statement.Context
	owner, ok := ctx.Value(wikiSQLiteSnapshotKey{}).(*wikiSQLiteSnapshot)
	if !ok || !owner.executes(ctx, db) || owner.originalContext == nil ||
		types.WikiVerifiedReadActive(ctx) || types.WikiVerifiedReadActive(owner.originalContext) {
		return nil, types.ErrAssetNotVisible
	}
	original := owner.originalContext
	if !owner.authority.Matches(original) ||
		types.CallerFromContext(original).TenantID != tenant || types.LocalSourceContentRead(original) ||
		types.LegacyWikiCleanupKB(original) != "" {
		return nil, types.ErrAssetNotVisible
	}
	if execution, present := types.TenantIDFromContext(original); present && execution != tenant {
		return nil, types.ErrAssetNotVisible
	}
	if _, internal := types.SyncExecutionFromContext(original); internal {
		return nil, types.ErrAssetNotVisible
	}
	if _, evaluation := types.EvaluationCorpusAccess(original); evaluation != "" || types.EvaluationCorpusCreationAllowed(original) {
		return nil, types.ErrAssetNotVisible
	}
	key, keyed := types.TenantAPIKeyScopeFromContext(original)
	manualOnly := false
	if owner.tenant != tenant || types.WorkspaceWebReadTenant(original) != tenant || keyed {
		// A live portal boundary admits only the existing manual publication
		// protocol. The flag limits this verifier; it does not grant source reads.
		if owner.tenant != 0 || types.WorkspaceWebReadTenant(original) != 0 || !keyed ||
			key.ScopeType != types.APIKeyScopeUserMCP || access.CheckPortalWikiReadBinding(original, tenant, kb) != nil {
			return nil, types.ErrAssetNotVisible
		}
		manualOnly = true
	}
	return &wikiSelectedBrowserSourceVerifier{owner: owner, tenant: tenant, kb: kb, manualOnly: manualOnly}, nil
}

// Run actual source readers on the ORIGINAL context, bounded by the current
// proof deadline/cancellation. Owner identity is rederived at both edges; an
// expired header/page phase is never captured by a completion callback.
func (v *wikiSelectedBrowserSourceVerifier) originalDB(work *gorm.DB) (*gorm.DB, func(), error) {
	if v == nil || v.owner == nil || work == nil || work.Statement == nil || work.Statement.Context == nil ||
		!v.owner.executes(work.Statement.Context, work) || !v.owner.authority.Matches(v.owner.originalContext) {
		return nil, nil, types.ErrAssetNotVisible
	}
	current := work.Statement.Context
	if err := current.Err(); err != nil {
		return nil, nil, err
	}
	if v.manualOnly {
		if err := access.CheckPortalWikiReadBinding(v.owner.originalContext, v.tenant, v.kb); err != nil {
			return nil, nil, err
		}
	}
	ctx, cancel := context.WithCancel(v.owner.originalContext)
	stop := context.AfterFunc(current, cancel)
	if deadline, present := current.Deadline(); present {
		limited, deadlineCancel := context.WithDeadline(ctx, deadline)
		return work.Session(&gorm.Session{NewDB: true, Context: limited, Initialized: true}).Session(&gorm.Session{}),
			func() { stop(); deadlineCancel(); cancel() }, nil
	}
	return work.Session(&gorm.Session{NewDB: true, Context: ctx, Initialized: true}).Session(&gorm.Session{}),
		func() { stop(); cancel() }, nil
}

// Complete producer closure, never SourceRefs-only. Every actual source is
// independently admitted by the original lifecycle/private/source authority
// before the channel publication/content hasher runs. No previous-proof cache.
func (v *wikiSelectedBrowserSourceVerifier) proof(work *gorm.DB, page *types.WikiPage) (*wikiGenerationProof, error) {
	db, release, err := v.originalDB(work)
	if err != nil {
		return nil, err
	}
	defer release()
	if page == nil || page.DeletedAt.Valid || page.TenantID != v.tenant || page.KnowledgeBaseID != v.kb {
		return nil, types.ErrAssetNotVisible
	}
	if err := types.CheckPrivateKBRead(db, "", v.kb); err != nil {
		return nil, err
	}
	seal, versions, err := readWikiMetadataSeal(db, work, page)
	if err != nil {
		return nil, err
	}
	if versions[wikiManualProofKey] != "" {
		affected, err := types.WikiAssetMetadataAffected(work, page)
		if err != nil {
			return nil, err
		}
		if affected {
			return nil, types.ErrAssetNotVisible
		}
		// Preserve the separate existing human publication protocol. Its
		// denial is not converted into generated-source permission.
		proof, err := wikiManualReadProof(db, page)
		if err == nil {
			err = verifyWikiManualSeal(page, seal)
		}
		if err == nil {
			err = verifyWikiMetadataSealUnchanged(db, work, page, seal)
		}
		if err == nil && (!v.owner.executes(work.Statement.Context, work) || !v.owner.authority.Matches(v.owner.originalContext)) {
			err = types.ErrAssetNotVisible
		}
		return proof, err
	}
	if v.manualOnly {
		return nil, types.ErrAssetNotVisible
	}
	ids := make(map[string]bool, len(versions))
	for id := range versions {
		ids[id] = true
	}
	for _, id := range wikiSelectionIDs(ids) {
		var rows []struct{ Tenant uint64 }
		if err := db.Raw("SELECT tenant_id AS tenant FROM knowledges WHERE id=? AND knowledge_base_id=? AND deleted_at IS NULL LIMIT 2", id, v.kb).Scan(&rows).Error; err != nil {
			return nil, err
		}
		if len(rows) != 1 || rows[0].Tenant != v.tenant {
			return nil, types.ErrAssetNotVisible
		}
		// Includes lifecycle, explicit revocation, original private per-doc,
		// exact/task policy and workspace managed-source checks. No page guard
		// is active on db; no task or original browser scope is stripped.
		if err := types.CheckLegacySourceRead(db, id, v.kb); err != nil {
			return nil, err
		}
	}
	if err := reserveWikiMetadataSourceInputsWithBudget(db, work, v.tenant, v.kb, ids); err != nil {
		return nil, err
	}
	fresh, err := wikiDependenciesSelected(db, v.kb, nil, ids)
	if err != nil {
		return nil, err
	}
	if fresh.Tenant != v.tenant || fresh.KB != v.kb || len(fresh.Sources) != len(ids) {
		return nil, types.ErrAssetNotVisible
	}
	for _, values := range []map[string]string{fresh.Sources, fresh.SourceAliases, fresh.Epochs, fresh.InputStamps} {
		for id := range values {
			if !ids[id] {
				return nil, types.ErrAssetNotVisible
			}
		}
	}
	for id := range ids {
		if fresh.Sources[id] == "" || fresh.Epochs[id] == "" || fresh.InputStamps[id] == "" {
			return nil, types.ErrAssetNotVisible
		}
	}
	if err := verifyWikiSeal(page, fresh, seal, ids, true); err != nil {
		return nil, err
	}
	affected, err := types.WikiAssetMetadataAffected(work, page)
	if err != nil {
		return nil, err
	}
	if affected && seal.SourceVersions != "" {
		// A fresh output receipt admits exact current versions, never a
		// legacy alias fallback. The strict parser already proved all keys.
		if seal.DependencySHA256 != wikiDigest(fresh.Sources) {
			return nil, types.ErrAssetNotVisible
		}
	}
	if !v.owner.executes(work.Statement.Context, work) || !v.owner.authority.Matches(v.owner.originalContext) {
		return nil, types.ErrAssetNotVisible
	}
	if err := db.Statement.Context.Err(); err != nil {
		return nil, err
	}
	if err := verifyWikiMetadataSealUnchanged(db, work, page, seal); err != nil {
		return nil, err
	}
	return fresh, nil
}

func selectedBrowserSourceError(err error) error {
	if errors.Is(err, gorm.ErrRecordNotFound) || WikiLinkReadDenied(err) {
		return types.ErrAssetNotVisible
	}
	return err
}

func (v *wikiSelectedBrowserSourceVerifier) before(db *gorm.DB, page *types.WikiPage) error {
	_, err := v.proof(db, page)
	return selectedBrowserSourceError(err)
}

func (v *wikiSelectedBrowserSourceVerifier) ordinary(db *gorm.DB, page *types.WikiPage) error {
	proof, err := v.proof(db, page)
	if err == nil {
		// COMPLETE existing verifier, including unresolved holds and current
		// private metadata staging/receipt. Source proof alone cannot release.
		err = verifyWikiProofWithSealReader(db, page, proof, false, nil, readBoundedWikiMetadataOrdinarySeal)
	}
	if err == nil {
		original, release, currentErr := v.originalDB(db)
		if currentErr != nil {
			return currentErr
		}
		defer release()
		seal, _, currentErr := readWikiMetadataSeal(original, db, page)
		if currentErr == nil {
			currentErr = verifyWikiSeal(page, proof, seal, nil, true)
		}
		err = currentErr
	}
	return selectedBrowserSourceError(err)
}
