package repository

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"gorm.io/gorm"
)

// nativeBrowserPageProofOwner is the immutable server-owned revalidator object
// for one genuine browser read. It is deliberately unexported and its type is
// attested by types; no wrapper, callback or no-op can satisfy the interface.
type nativeBrowserPageProofOwner struct {
	tenant uint64
	kb     string
	proof  *wikiGenerationProof
	ids    []string
	guard  types.WikiVerifiedReadGuard
	mu     sync.RWMutex
	active atomic.Bool
}

func (o *nativeBrowserPageProofOwner) RevalidateNativeBrowserPage(
	db *gorm.DB, knowledge, target string, page *types.WikiPage,
) error {
	if o == nil || !o.active.Load() || db == nil || db.Statement == nil || db.Statement.Context == nil {
		return types.ErrAssetNotVisible
	}
	if target != o.kb || knowledge != "" || types.WorkspaceWebReadTenant(db.Statement.Context) != o.tenant {
		return types.ErrLegacySourceRestricted
	}
	o.mu.RLock()
	guard := o.guard
	o.mu.RUnlock()
	if guard == nil {
		return types.ErrAssetNotVisible
	}
	return guard(db, knowledge, target, page)
}

func (o *nativeBrowserPageProofOwner) NativeBrowserPageProofScope() []string {
	if o == nil {
		return nil
	}
	return append([]string(nil), o.ids...)
}

func (o *nativeBrowserPageProofOwner) close() { o.active.Store(false) }

// BeginVerifiedWikiBrowserRead opens a transaction with verified Wiki read guards.
// access nor certifies historical revisions, and never mutates Wiki state.
func BeginVerifiedWikiBrowserRead(
	ctx context.Context,
	repo interfaces.WikiPageRepository,
	kb string,
) (context.Context, error) {
	r, ok := repo.(*wikiPageRepository)
	if !ok || !WikiDocumentSelectionForKB(kb) {
		return ctx, ErrWikiMCPUnverified
	}
	tenant := types.WorkspaceWebReadTenant(ctx)
	if tenant == 0 {
		return ctx, types.ErrLegacySourceRestricted
	}
	original := ctx
	var pgAuthority *types.WikiReadAuthoritySnapshot
	if r.db.Name() == "postgres" && types.AssetLifecycleGuardsEnabled(r.db) && !types.LocalSourceContentRead(original) {
		authority, err := types.CaptureWikiReadAuthority(original, access.WikiReadIdentity)
		if err != nil {
			return ctx, err
		}
		pgAuthority = &authority
	}
	var proof *wikiGenerationProof
	ids := []string{}
	versions := map[string]string{}
	partial := false
	var readsMu sync.Mutex
	reads := map[string]string{}
	guard := func(db *gorm.DB, knowledge, target string, page *types.WikiPage) error {
		if target != kb || knowledge != "" || types.WorkspaceWebReadTenant(db.Statement.Context) != tenant {
			return types.ErrLegacySourceRestricted
		}
		// This can run inside an ORM COUNT/projection callback. Force an
		// empty statement before deriving nested readers; a second Session
		// alone would retain the parent's SELECT and destination.
		db = db.Session(&gorm.Session{NewDB: true}).Model(nil).Session(&gorm.Session{NewDB: true})
		if pgAuthority != nil && len(proof.SelectedSources) > 0 {
			if err := verifyPGBrowserOriginalSources(db, original, *pgAuthority, proof, proof.SelectedSources); err != nil {
				return err
			}
		}
		if err := types.CheckPrivateKBRead(db, "", kb); err != nil {
			return err
		}
		if len(proof.SelectedSources) > 0 {
			fresh, err := wikiDependenciesSelected(db, kb, nil, proof.SelectedSources, proof)
			if err != nil {
				return err
			}
			if fresh.DependencySHA256 != proof.DependencySHA256 ||
				wikiDigest(fresh.Epochs) != wikiDigest(proof.Epochs) {
				return ErrWikiMCPInputsChanged
			}
		} else {
			if _, err := wikiPageReadProof(db, kb, nil); err != nil {
				return err
			}
		}
		if page != nil {
			if versions[page.ID] == "" || versions[page.ID] != wikiPageDigest(page) {
				return ErrWikiMCPInputsChanged
			}
			var verifyErr error
			if pgAuthority != nil {
				verifyErr = verifyWikiProofWithSealReader(db, page, proof, false, nil, readPGBrowserCandidateSeal)
			} else {
				verifyErr = verifyWikiProof(db, page, proof, false, nil)
			}
			if verifyErr != nil {
				return verifyErr
			}
			if pgAuthority != nil && len(proof.SelectedSources) > 0 {
				if err := verifyPGBrowserOriginalSources(db, original, *pgAuthority, proof, proof.SelectedSources); err != nil {
					return err
				}
			}
			readsMu.Lock()
			reads[page.ID] = versions[page.ID]
			readsMu.Unlock()
			return nil
		}
		readsMu.Lock()
		defer readsMu.Unlock()
		if len(reads) > 0 {
			readIDs := make([]string, 0, len(reads))
			for id := range reads {
				readIDs = append(readIDs, id)
			}
			var current []*types.WikiPage
			// Private exact-row hash recheck. Calling the ordinary query guard
			// recursively here would re-enter readsMu; no body leaves this check.
			if err := db.Raw(`SELECT * FROM wiki_pages
WHERE tenant_id=? AND knowledge_base_id=? AND id IN ? AND deleted_at IS NULL`,
				tenant, kb, readIDs).Scan(&current).Error; err != nil {
				return err
			}
			if len(current) != len(reads) {
				return ErrWikiMCPInputsChanged
			}
			for _, p := range current {
				if reads[p.ID] != wikiPageDigest(p) {
					return ErrWikiMCPInputsChanged
				}
			}
		}
		if pgAuthority != nil && len(proof.SelectedSources) > 0 {
			return verifyPGBrowserOriginalSources(db, original, *pgAuthority, proof, proof.SelectedSources)
		}
		return nil
	}
	sealedBase := ctx
	owner := &nativeBrowserPageProofOwner{tenant: tenant, kb: kb, guard: guard}
	owner.active.Store(true)
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return types.WithWikiAssetMetadataSnapshot(tx.Statement.Context, tx, func(scoped context.Context) error {
			work := tx.WithContext(scoped)
			anchor, err := wikiPageReadProof(work, kb, nil)
			if err != nil {
				return err
			}
			if anchor.Tenant != tenant {
				return types.ErrLegacySourceRestricted
			}
			selection, captured, err := selectWikiDocumentInputs(work, kb, tenant)
			if err != nil {
				return err
			}
			proof = captured
			owner.proof = captured
			partial = len(selection.Skipped) > 0
			var pages []*types.WikiPage
			// Private candidates are not reads authorized for the caller. Keep
			// unresolved-hold, tenant and soft-delete limits; every candidate
			// must pass the genuine verifyWikiProof below before its ID enters
			// the returned verified scope. No body leaves this transaction.
			query := "SELECT p.* FROM wiki_pages p WHERE p.tenant_id=? AND p.knowledge_base_id=? " +
				"AND p.deleted_at IS NULL"
			args := []any{tenant, kb}
			if types.AssetLifecycleGuardsEnabled(work) {
				query += " AND NOT EXISTS(SELECT 1 FROM knowledge_asset_wiki_holds h " +
					"WHERE h.tenant_id=p.tenant_id AND h.page_id=p.id AND h.resolved_at IS NULL)"
			}
			args = append(args, wikiMCPMaxPages+1)
			if err := work.Raw(query+" ORDER BY p.id LIMIT ?", args...).
				Scan(&pages).Error; err != nil {
				return err
			}
			if len(pages) > wikiMCPMaxPages {
				return ErrWikiMCPUnverified
			}
			for _, page := range pages {
				if work.Name() == "postgres" && types.AssetLifecycleGuardsEnabled(work) {
					eligible, err := wikiPGBrowserCandidateMetadataEligible(work, page)
					if err != nil {
						return err
					}
					if !eligible {
						partial = true
						continue
					}
				}
				pageDigest := wikiPageDigest(page)
				// The candidate callback only inspects this exact page's
				// metadata check in an expiring phase; it mints no authority.
				if err := verifyWikiBrowserCandidate(work, original, page, proof); err != nil {
					if errors.Is(err, ErrWikiMCPUnverified) {
						partial = true
						continue
					}
					return err
				}
				// Only after the genuine verifier accepts the page does the
				// fixed sealed-proof issuer independently validate this exact
				// affected page's receipt/seal/source/epoch/navigation/hold
				// proof and extend the sealed receipt bound to this owner.
				sealed, err := types.SealVerifiedBrowserPageProof(sealedBase, work, owner, tenant, kb, page)
				if err != nil {
					return err
				}
				sealedBase = sealed
				ids = append(ids, page.ID)
				versions[page.ID] = pageDigest
			}
			return nil
		}, access.WikiReadIdentity)
	})
	if err != nil {
		owner.close()
		return ctx, err
	}
	owner.ids = append([]string(nil), ids...)
	var installed context.Context
	installed, err = types.InstallNativeBrowserPageProofGuard(sealedBase, kb, ids, owner)
	if err != nil {
		owner.close()
		return ctx, err
	}
	ctx = installed
	types.RecordLegacyCandidateRead(ctx, kb)
	if partial {
		types.RecordLegacyReadExclusion(ctx)
	}
	return ctx, nil
}
