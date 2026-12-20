package repository

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

// Same fixed raw/work ceilings as the metadata proof protocol. No caller can
// enlarge them. All parent work inherits the first candidate deadline.
const pgBrowserCandidateRawLimit int64 = 16 << 20
const pgBrowserSourceProofDuration = 2 * time.Second

type pgBrowserCandidateState struct{ used, running, invoked, active atomic.Bool }
type pgBrowserCandidateBudget struct{ remaining int64 }

// pgBrowserContextError classifies explicit original/work cancellation before
// authority predicates or SQL can convert it into a generic denial.
func pgBrowserContextError(original, work context.Context) error {
	if original != nil {
		if err := original.Err(); err != nil {
			return err
		}
	}
	if work != nil {
		if err := work.Err(); err != nil {
			return err
		}
	}
	return nil
}

// pgBrowserAuthorityResult revalidates exact current authority after explicit
// original/work context cancellation has been classified. Cancellation arriving
// during a predicate is rechecked before returning the generic mismatch refusal.
func pgBrowserAuthorityResult(original, work context.Context, authority types.WikiReadAuthoritySnapshot, mismatch error) error {
	if err := pgBrowserContextError(original, work); err != nil {
		return err
	}
	if !authority.Matches(original) || !authority.Matches(work) {
		if err := pgBrowserContextError(original, work); err != nil {
			return err
		}
		return mismatch
	}
	if err := pgBrowserContextError(original, work); err != nil {
		return err
	}
	return nil
}

type nativePGBrowserCandidateOwner struct {
	self             *nativePGBrowserCandidateOwner
	state            *pgBrowserCandidateState
	tx               *gorm.DB
	original         context.Context
	authority        types.WikiReadAuthoritySnapshot
	proof            *wikiGenerationProof
	pool, configPool gorm.ConnPool
	tenant           uint64
	kb, id, digest   string
	version          int
	budget           *pgBrowserCandidateBudget
	path             map[string]bool
}

func verifyWikiBrowserCandidate(db *gorm.DB, original context.Context, page *types.WikiPage, proof *wikiGenerationProof) error {
	if db == nil || db.Config == nil || db.Dialector == nil || db.Statement == nil || db.Statement.Context == nil ||
		original == nil || page == nil || proof == nil {
		return types.ErrAssetNotVisible
	}
	if err := pgBrowserContextError(original, db.Statement.Context); err != nil {
		return err
	}
	if db.Name() != "postgres" || !types.AssetLifecycleGuardsEnabled(db) || types.LocalSourceContentRead(original) {
		return types.WithBrowserCandidatePageProof(db, page, func(candidate *gorm.DB) error { return verifyWikiProof(candidate, page, proof, false, nil) })
	}
	return verifyPGBrowserCandidateWithin(db, original, page, proof, &pgBrowserCandidateBudget{remaining: pgBrowserCandidateRawLimit}, map[string]bool{})
}

func verifyPGBrowserCandidateWithin(db *gorm.DB, original context.Context, page *types.WikiPage, proof *wikiGenerationProof, budget *pgBrowserCandidateBudget, path map[string]bool) error {
	owner, err := newNativePGBrowserCandidateOwner(db, original, page, proof, budget, path)
	if err != nil {
		return err
	}
	return owner.run(db, page)
}

// Constructed only at the fixed browser candidate boundary (including actual
// persisted parents), never by HTTP/model/context data. No owner escapes.
func newNativePGBrowserCandidateOwner(db *gorm.DB, original context.Context, page *types.WikiPage, proof *wikiGenerationProof, budget *pgBrowserCandidateBudget, path map[string]bool) (*nativePGBrowserCandidateOwner, error) {
	if db == nil || db.Config == nil || db.Dialector == nil || db.Statement == nil || db.Statement.Context == nil || original == nil ||
		db.Name() != "postgres" || page == nil || proof == nil || budget == nil || path == nil ||
		page.ID == "" || len(page.ID) > 36 || page.KnowledgeBaseID == "" || len(page.KnowledgeBaseID) > 36 ||
		page.DeletedAt.Valid || page.TenantID != proof.Tenant || page.KnowledgeBaseID != proof.KB {
		return nil, types.ErrAssetNotVisible
	}
	workCtx := db.Statement.Context
	if err := pgBrowserContextError(original, workCtx); err != nil {
		return nil, err
	}
	if types.WorkspaceWebReadTenant(original) != page.TenantID || types.LocalSourceContentRead(original) ||
		types.WikiVerifiedReadActive(original) {
		return nil, types.ErrAssetNotVisible
	}
	if err := types.CheckWikiOrdinaryReadContext(original); err != nil {
		return nil, err
	}
	if _, owned := db.Statement.ConnPool.(gorm.TxCommitter); !owned {
		return nil, types.ErrAssetNotVisible
	}
	authority, err := types.CaptureWikiReadAuthority(original, access.WikiReadIdentity)
	if err != nil {
		return nil, err
	}
	if err := pgBrowserAuthorityResult(original, workCtx, authority, types.ErrAssetNotVisible); err != nil {
		return nil, err
	}
	digest, err := types.WikiAssetMetadataGoDigest(page)
	if err != nil {
		return nil, err
	}
	o := &nativePGBrowserCandidateOwner{state: &pgBrowserCandidateState{}, tx: db, original: original, authority: authority,
		proof: proof, pool: db.Statement.ConnPool, configPool: db.Config.ConnPool, tenant: page.TenantID, kb: page.KnowledgeBaseID,
		id: page.ID, version: page.Version, digest: digest, budget: budget, path: path}
	o.self = o
	o.state.active.Store(true)
	return o, nil
}

func (o *nativePGBrowserCandidateOwner) expire() {
	if o == nil {
		return
	}
	if o.state != nil {
		o.state.active.Store(false)
		o.state.running.Store(false)
	}
	o.original = nil
	o.tx = nil
	o.proof = nil
	o.budget = nil
	o.path = nil
}
func (o *nativePGBrowserCandidateOwner) run(db *gorm.DB, page *types.WikiPage) error {
	if o == nil || o.state == nil || !o.state.used.CompareAndSwap(false, true) {
		return types.ErrAssetNotVisible
	}
	defer o.expire()
	if o.self != o || !o.state.active.Load() {
		return types.ErrAssetNotVisible
	}
	o.state.running.Store(true)
	return types.VerifyNativePGBrowserCandidate(db, page, o)
}

// Only the nominal types compositor calls this fixed method while run owns
// the one-use construction lifetime. It performs actual source work, not a
// dictionary-only assertion. Its phase DB/context never enter source checks.
func (o *nativePGBrowserCandidateOwner) VerifyNativePGBrowserCandidate(db *gorm.DB, page *types.WikiPage) (result error) {
	if o == nil || o.self != o || o.state == nil || !o.state.active.Load() || !o.state.running.Load() ||
		!o.state.invoked.CompareAndSwap(false, true) || db == nil || db.Config == nil || db.Dialector == nil || db.Statement == nil ||
		db.Statement.Context == nil || page == nil || o.original == nil || o.tx == nil || o.proof == nil {
		return types.ErrAssetNotVisible
	}
	if db.Error != nil {
		return db.Error
	}
	workCtx := db.Statement.Context
	defer func() {
		if err := pgBrowserContextError(o.original, workCtx); err != nil {
			if result == nil || wikiGenerationMetadataCancellationOnly(result) {
				result = err
			} else {
				result = errors.Join(result, err)
			}
		}
	}()
	if err := pgBrowserContextError(o.original, workCtx); err != nil {
		return err
	}
	if db.Name() != "postgres" || !wikiSamePool(o.pool, db.Statement.ConnPool) || !wikiSamePool(o.configPool, db.Config.ConnPool) ||
		page.ID != o.id || page.TenantID != o.tenant || page.KnowledgeBaseID != o.kb || page.Version != o.version ||
		page.DeletedAt.Valid {
		return types.ErrAssetNotVisible
	}
	if err := pgBrowserAuthorityResult(o.original, workCtx, o.authority, types.ErrAssetNotVisible); err != nil {
		return err
	}
	digest, err := types.WikiAssetMetadataGoDigest(page)
	if err != nil {
		return err
	}
	if digest != o.digest {
		return types.ErrAssetNotVisible
	}
	if len(o.path) >= 64 || o.path[o.id] {
		return ErrWikiMCPUnverified
	}
	o.path[o.id] = true
	defer delete(o.path, o.id)
	// Only deadline/cancellation come from the phase; ORIGINAL authority values
	// and the same observation ledger remain on the source view.
	deadline, ok := workCtx.Deadline()
	if !ok {
		return types.ErrAssetNotVisible
	}
	sourceCtx, cancel := context.WithDeadline(o.original, deadline)
	stop := context.AfterFunc(workCtx, cancel)
	defer func() { stop(); cancel() }()
	source := o.tx.Session(&gorm.Session{NewDB: true, Context: sourceCtx, Initialized: true}).Session(&gorm.Session{})
	current, err := loadPGBrowserCandidatePage(source, o.tenant, o.kb, "id", o.id, o.version, o.budget)
	if err != nil {
		return err
	}
	actual, err := types.WikiAssetMetadataGoDigest(current)
	if err != nil {
		return err
	}
	if actual != o.digest {
		return ErrWikiMCPInputsChanged
	}
	seal, err := readPGBrowserCandidateSeal(source, page)
	if err != nil {
		return err
	}
	// Manual authority is never substituted by this generated-source phase.
	manual := isWikiManualSeal(seal)
	var selected map[string]bool
	if !isWikiManualSeal(seal) {
		selected, err = wikiSelectedSealSources(seal.SourceVersions)
		if err != nil {
			return err
		}
		if len(selected) == 0 || len(selected) > 2048 {
			return ErrWikiMCPUnverified
		}
		for _, ref := range page.SourceRefs {
			id := types.WikiSourceKnowledgeID(ref)
			if id == "" || !selected[id] {
				return ErrWikiMCPUnverified
			}
		}
		if err := verifyPGBrowserOriginalSources(db, o.original, o.authority, o.proof, selected); err != nil {
			return err
		}
		if err := verifyWikiSeal(page, o.proof, seal, selected, true); err != nil {
			return err
		}
	}
	// Shared full verifier retains holds, full PG metadata receipt/physical/
	// lineage/epoch/navigation, source seal and manual rules. Only its redundant
	// whole-KB contributor projection can see the exact private phase.
	verifyDB := db
	if manual {
		verifyDB = source
	}
	if err := verifyWikiProofWithSealReader(verifyDB, page, o.proof, false, nil, readPGBrowserCandidateSeal); err != nil {
		return err
	}
	if page.ParentSlug != "" {
		parent, err := loadPGBrowserCandidatePage(source, o.tenant, o.kb, "slug", page.ParentSlug, 0, o.budget)
		if err != nil {
			return err
		}
		if err := verifyPGBrowserCandidateWithin(source, o.original, parent, o.proof, o.budget, o.path); err != nil {
			return err
		}
	}
	if selected != nil {
		if err := verifyPGBrowserOriginalSources(db, o.original, o.authority, o.proof, selected); err != nil {
			return err
		}
	}
	after, err := readPGBrowserCandidateSeal(source, page)
	if err != nil {
		return err
	}
	if *after != *seal {
		return ErrWikiMCPInputsChanged
	}
	current, err = loadPGBrowserCandidatePage(source, o.tenant, o.kb, "id", o.id, o.version, o.budget)
	if err != nil {
		return err
	}
	actual, err = types.WikiAssetMetadataGoDigest(current)
	if err != nil {
		return err
	}
	if err := pgBrowserContextError(o.original, workCtx); err != nil {
		return err
	}
	if actual != o.digest {
		return ErrWikiMCPInputsChanged
	}
	if err := pgBrowserAuthorityResult(o.original, workCtx, o.authority, ErrWikiMCPInputsChanged); err != nil {
		return err
	}
	if err := pgBrowserContextError(o.original, workCtx); err != nil {
		return err
	}
	return workCtx.Err()
}

func readPGBrowserCandidateSeal(db *gorm.DB, page *types.WikiPage) (*WikiMCPProvenance, error) {
	if db == nil || db.Statement == nil || db.Statement.Context == nil || page == nil {
		return nil, types.ErrAssetNotVisible
	}
	if err := db.Statement.Context.Err(); err != nil {
		return nil, err
	}
	var seal WikiMCPProvenance
	err := db.Where(`page_id=? AND tenant_id=? AND knowledge_base_id=? AND octet_length(source_versions) BETWEEN 1 AND 262144
 AND octet_length(page_sha256)=64 AND octet_length(dependency_sha256)=64`, page.ID, page.TenantID, page.KnowledgeBaseID).Take(&seal).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, wikiVerificationError("missing_provenance")
	}
	if err != nil {
		return nil, err
	}
	if _, err := wikiMetadataSealVersions(seal.SourceVersions); err != nil {
		return nil, err
	}
	return &seal, nil
}

// Private exact persisted-row recheck only; no caller-facing hydration/grant.
// Lock before bounded transport, then compare the complete Go digest. The same
// transaction owns locks and completion. Parents are looked up by persisted slug.
func loadPGBrowserCandidatePage(db *gorm.DB, tenant uint64, kb, field, key string, version int, budget *pgBrowserCandidateBudget) (*types.WikiPage, error) {
	if field != "id" && field != "slug" || budget == nil {
		return nil, types.ErrAssetNotVisible
	}
	if db == nil || db.Statement == nil || db.Statement.Context == nil {
		return nil, types.ErrAssetNotVisible
	}
	if err := db.Statement.Context.Err(); err != nil {
		return nil, err
	}
	where := "p.tenant_id=? AND p.knowledge_base_id=? AND p." + field + "=? AND p.deleted_at IS NULL"
	args := []any{tenant, kb, key}
	if version != 0 {
		where += " AND p.version=?"
		args = append(args, version)
	}
	var headers []struct{ Bytes int64 }
	if err := db.Raw("SELECT octet_length(row_to_json(p)::text) AS bytes FROM wiki_pages p WHERE "+where+" LIMIT 2 FOR SHARE", args...).Scan(&headers).Error; err != nil {
		return nil, err
	}
	if len(headers) != 1 {
		return nil, ErrWikiMCPInputsChanged
	}
	size := headers[0].Bytes
	if size < 0 || size > budget.remaining {
		return nil, &types.WikiMetadataReadBudgetError{}
	}
	budget.remaining -= size
	var rows []*types.WikiPage
	boundedArgs := append(append([]any(nil), args...), size)
	if err := db.Raw("SELECT p.* FROM wiki_pages p WHERE "+where+" AND octet_length(row_to_json(p)::text)=? LIMIT 2", boundedArgs...).Scan(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) != 1 {
		return nil, ErrWikiMCPInputsChanged
	}
	return rows[0], nil
}

// Fixed error-only original-source revalidation, shared with the final native
// browser guard. No page capability is copied to source work or returned.
func verifyPGBrowserOriginalSources(work *gorm.DB, original context.Context, authority types.WikiReadAuthoritySnapshot, proof *wikiGenerationProof, selected map[string]bool) (result error) {
	if work == nil || work.Config == nil || work.Dialector == nil || work.Statement == nil || work.Statement.Context == nil ||
		original == nil || proof == nil || len(selected) == 0 || len(selected) > 2048 {
		return types.ErrAssetNotVisible
	}
	workCtx := work.Statement.Context
	if err := pgBrowserAuthorityResult(original, workCtx, authority, types.ErrAssetNotVisible); err != nil {
		return err
	}
	sourceCtx, cancel := context.WithTimeout(original, pgBrowserSourceProofDuration)
	if deadline, ok := workCtx.Deadline(); ok {
		var earlier context.CancelFunc
		sourceCtx, earlier = context.WithDeadline(sourceCtx, deadline)
		defer earlier()
	}
	stop := context.AfterFunc(workCtx, cancel)
	defer func() {
		stop()
		cancel()
		if err := pgBrowserContextError(original, workCtx); err != nil {
			if result == nil || wikiGenerationMetadataCancellationOnly(result) {
				result = err
			} else {
				result = errors.Join(result, err)
			}
		}
	}()
	source := work.Session(&gorm.Session{NewDB: true, Context: sourceCtx, Initialized: true}).Session(&gorm.Session{})
	if err := pgBrowserContextError(original, workCtx); err != nil {
		return err
	}
	if err := sourceCtx.Err(); err != nil {
		return err
	}
	if types.WikiVerifiedReadActive(sourceCtx) || types.LocalSourceContentRead(sourceCtx) {
		return types.ErrAssetNotVisible
	}
	if err := types.CheckPrivateKBRead(source, "", proof.KB); err != nil {
		return err
	}
	for _, id := range wikiSelectionIDs(selected) {
		if !proof.SelectedSources[id] || proof.Sources[id] == "" {
			return ErrWikiMCPUnverified
		}
		if err := types.CheckPrivateKBRead(source, id, proof.KB); err != nil {
			return err
		}
		if err := types.CheckAssetDocumentRead(source, id, proof.KB); err != nil {
			return err
		}
		if err := types.CheckLegacySourceRead(source, id, proof.KB); err != nil {
			return err
		}
	}
	fresh, err := wikiDependenciesSelected(source, proof.KB, nil, selected)
	if err != nil {
		return err
	}
	for id := range selected {
		if fresh.Sources[id] != proof.Sources[id] || fresh.Epochs[id] != proof.Epochs[id] || fresh.SourceAliases[id] != proof.SourceAliases[id] {
			return ErrWikiMCPInputsChanged
		}
	}
	if err := pgBrowserContextError(original, workCtx); err != nil {
		return err
	}
	if err := sourceCtx.Err(); err != nil {
		return err
	}
	if err := pgBrowserAuthorityResult(original, workCtx, authority, types.ErrAssetNotVisible); err != nil {
		return err
	}
	if err := pgBrowserContextError(original, workCtx); err != nil {
		return err
	}
	return sourceCtx.Err()
}
