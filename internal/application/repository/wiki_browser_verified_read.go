package repository

import (
	"context"
	"errors"
	"sync"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"gorm.io/gorm"
)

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
	var proof *wikiGenerationProof
	ids := []string{}
	versions := map[string]string{}
	partial := false
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		anchor, err := wikiPageReadProof(tx, kb, nil)
		if err != nil {
			return err
		}
		if anchor.Tenant != tenant {
			return types.ErrLegacySourceRestricted
		}
		selection, captured, err := selectWikiDocumentInputs(tx, kb, tenant)
		if err != nil {
			return err
		}
		proof = captured
		partial = len(selection.Skipped) > 0
		var pages []*types.WikiPage
		// Private candidates are not reads authorized for the caller. Find's
		// projection callbacks would exclude every page in a KB containing a
		// revoked source before we can independently prove healthy contributors.
		// Keep lifecycle holds explicit here; only current sealed pages enter
		// the scope below, and ordinary guarded reads still check all authority.
		query := "SELECT p.* FROM wiki_pages p WHERE p.tenant_id=? AND p.knowledge_base_id=? " +
			"AND p.deleted_at IS NULL"
		args := []any{tenant, kb}
		if types.AssetLifecycleGuardsEnabled(tx) {
			// Private unproved candidates only: keep the unresolved-hold fence;
			// every candidate must still pass verifyWikiProof before it enters
			// the verified page allowlist below.
			query += " AND NOT EXISTS(SELECT 1 FROM knowledge_asset_wiki_holds h " +
				"WHERE h.tenant_id=p.tenant_id AND h.page_id=p.id AND h.resolved_at IS NULL)"
		}
		args = append(args, wikiMCPMaxPages+1)
		if err := tx.Raw(query+" ORDER BY p.id LIMIT ?", args...).
			Scan(&pages).Error; err != nil {
			return err
		}
		if len(pages) > wikiMCPMaxPages {
			return ErrWikiMCPUnverified
		}
		for _, page := range pages {
			// The candidate proof is a private internal verification phase for
			// this exact page ID in this exact transaction. Bind a restricted
			// page-read guard for the duration of verifyWikiProof so the
			// whole-KB legacy source predicate does not mask a page whose own
			// contributors are healthy; the returned browser context installs
			// the full revalidating guard below.
			pageDigest := wikiPageDigest(page)
			active := true
			var phased context.Context
			guard := func(db *gorm.DB, knowledge, target string, row *types.WikiPage) error {
				if !active || db == nil || db.Statement == nil || db.Statement.Context != phased ||
					knowledge != "" || target != kb || row == nil || row.ID != page.ID ||
					wikiPageDigest(row) != pageDigest {
					return types.ErrLegacySourceRestricted
				}
				return nil
			}
			phased = types.WithWikiProducerRestrictedPageReadGuard(tx.Statement.Context, kb, page.ID, guard)
			err := func() error {
				defer func() { active = false }()
				return verifyWikiProof(tx.WithContext(phased), page, proof, false, nil)
			}()
			if errors.Is(err, ErrWikiMCPUnverified) {
				partial = true
				continue
			}
			if err != nil {
				return err
			}
			ids = append(ids, page.ID)
			versions[page.ID] = pageDigest
		}
		return nil
	})
	if err != nil {
		return ctx, err
	}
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
			if err := verifyWikiProof(db, page, proof, false, nil); err != nil {
				return err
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
		return nil
	}
	ctx = types.WithWikiVerifiedPageReadGuard(ctx, kb, ids, guard)
	types.RecordLegacyCandidateRead(ctx, kb)
	if partial {
		types.RecordLegacyReadExclusion(ctx)
	}
	return ctx, nil
}
