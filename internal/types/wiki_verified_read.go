package types

import (
	"context"
	"database/sql"
	"sort"
	"strconv"
	"sync/atomic"

	"gorm.io/gorm"
)

type (
	wikiVerifiedReadKey struct{}
	wikiVerifiedRead    struct {
		KB              string
		Guard           WikiVerifiedReadGuard
		PageIDs         []string
		PageRestricted  bool
		GenerationPages func() []string
	}
)

// sealedBrowserProofKey carries a private metadata-proof receipt minted ONLY
// by VerifyWithSealedBrowserPageProof from an active metadata snapshot transaction
// (owner.owns(tx)) after the fixed metadata receipt/seal/source/epoch/hold
// verifier accepted an affected page. Exported guard constructors never set
// it, so fabricated no-op callbacks cannot admit affected metadata rows.
type sealedBrowserProofKey struct{}

// browserCandidatePageKey marks the private exact-page proof-inspection
// phase. The phase is constructed only inside VerifyWithSealedBrowserPageProof
// and expires on return; it never certifies provenance or grants output.
type browserCandidatePageKey struct{}

type browserCandidatePage struct {
	owner    *wikiMetadataSnapshot
	tenant   uint64
	kb, id   string
	goDigest string
	active   atomic.Bool
	pool     *sql.DB
}

// BrowserCandidateProofReadOnly reports the temporary private proof-inspection
// phase. It is not an authority marker and is false outside that exact phase.
func BrowserCandidateProofReadOnly(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	c, _ := ctx.Value(browserCandidatePageKey{}).(*browserCandidatePage)
	return c != nil && c.active.Load()
}

type sealedBrowserPageProof struct {
	pool      *sql.DB
	tenant    uint64
	kb        string
	authority WikiReadAuthoritySnapshot
	digests   map[string]string
}

func browserProofUnderlyingDB(db *gorm.DB) (*sql.DB, bool) {
	if db == nil || db.Config == nil || db.Dialector == nil || db.Statement == nil {
		return nil, false
	}
	pool, err := db.DB()
	if err != nil || pool == nil {
		return nil, false
	}
	return pool, true
}

func sealedBrowserProofForDB(db *gorm.DB) (*sealedBrowserPageProof, bool) {
	if db == nil || db.Statement == nil || db.Statement.Context == nil {
		return nil, false
	}
	ctx := db.Statement.Context
	if err := ctx.Err(); err != nil {
		return nil, false
	}
	if BrowserCandidateProofReadOnly(ctx) {
		return nil, false // candidate proof phase is private inspection, never output authority
	}
	scope, ok := ctx.Value(wikiVerifiedReadKey{}).(wikiVerifiedRead)
	if !ok || scope.Guard == nil || !scope.PageRestricted || scope.KB == "" {
		return nil, false
	}
	// Only the final revalidating browser guard can carry a sealed receipt;
	// public callback guard constructors shadow it and never qualify here.
	proof, ok := ctx.Value(sealedBrowserProofKey{}).(*sealedBrowserPageProof)
	if !ok || proof == nil || proof.pool == nil || proof.kb == "" || scope.KB != proof.kb || proof.tenant == 0 || len(proof.digests) == 0 {
		return nil, false
	}
	if WorkspaceWebReadTenant(ctx) != proof.tenant || !proof.authority.Matches(ctx) {
		return nil, false
	}
	pool, ok := browserProofUnderlyingDB(db)
	if !ok || pool != proof.pool {
		return nil, false
	}
	return proof, true
}

// sealVerifiedBrowserPageLockedSnapshot validates one proven page inside the
// active metadata snapshot transaction and returns the sealed metadata proof
// derived from base. Only affected pages receive a digest entry after the
// full fixed metadata receipt/seal/source/epoch/navigation verifier succeeds.
func sealVerifiedBrowserPageLockedSnapshot(base context.Context, tx *gorm.DB, tenant uint64, kb string, page *WikiPage) (context.Context, error) {
	if base == nil || tx == nil || tx.Statement == nil || tx.Statement.Context == nil || tx.Config == nil ||
		tx.Dialector == nil || tenant == 0 || kb == "" || len(kb) > 256 || page == nil || page.ID == "" || len(page.ID) > 256 ||
		page.TenantID != tenant || page.KnowledgeBaseID != kb || page.DeletedAt.Valid ||
		WorkspaceWebReadTenant(base) != tenant {
		return base, ErrAssetNotVisible
	}
	if tx.Name() != "sqlite" || !AssetLifecycleGuardsEnabled(tx) {
		return base, nil // PostgreSQL and guardless fixtures keep their existing metadata policy
	}
	scoped := tx.Statement.Context
	owner, ok := scoped.Value(wikiMetadataSnapshotKey{}).(*wikiMetadataSnapshot)
	if !ok || owner == nil || !owner.owns(tx) || !owner.active.Load() || !owner.authority.Matches(scoped) ||
		WorkspaceWebReadTenant(scoped) != tenant {
		return base, ErrAssetNotVisible
	}
	pool, ok := browserProofUnderlyingDB(tx)
	if !ok || pool == nil {
		return base, ErrAssetNotVisible
	}
	var previous *sealedBrowserPageProof
	if existing, present := base.Value(sealedBrowserProofKey{}).(*sealedBrowserPageProof); present {
		if existing == nil || existing.pool != pool || existing.tenant != tenant || existing.kb != kb ||
			!existing.authority.Matches(base) {
			return base, ErrAssetNotVisible
		}
		previous = existing
	}
	var held int64
	if err := tx.Raw("SELECT count(*) FROM knowledge_asset_wiki_holds WHERE tenant_id=? AND page_id=? AND resolved_at IS NULL",
		tenant, page.ID).Scan(&held).Error; err != nil || held != 0 {
		return base, ErrAssetNotVisible
	}
	affected, err := WikiAssetMetadataAffected(tx, page)
	if err != nil {
		return base, err
	}
	if !affected {
		return base, nil // unaffected rows need no metadata proof; existing receipts stay unchanged
	}
	proof, err := wikiSQLiteVerifyMetadataReserved(tx, page, &owner.budget, false, false)
	if err != nil || proof == nil || proof.receipt == nil || proof.receipt.KB != kb ||
		proof.receipt.Tenant != strconv.FormatUint(tenant, 10) || proof.receipt.Page != page.ID || proof.receipt.Version != page.Version {
		if err == nil {
			err = ErrAssetNotVisible
		}
		return base, err
	}
	goDigest, err := WikiAssetMetadataGoDigest(page)
	if err != nil || goDigest == "" || proof.receipt.GoSHA256 != goDigest {
		return base, ErrAssetNotVisible
	}
	physical, err := wikiMetadataVerifiedPhysical(tx, owner, page)
	if err != nil || physical == "" || proof.receipt.RowSHA256 != physical {
		return base, ErrAssetNotVisible
	}
	digests := make(map[string]string, 1)
	if previous != nil {
		digests = make(map[string]string, len(previous.digests)+1)
		for id, digest := range previous.digests {
			digests[id] = digest
		}
	}
	if _, exists := digests[page.ID]; exists || len(digests) >= 4096 {
		return base, ErrAssetNotVisible
	}
	digests[page.ID] = goDigest
	sealed := &sealedBrowserPageProof{pool: pool, tenant: tenant, kb: kb, authority: owner.authority, digests: digests}
	return context.WithValue(base, sealedBrowserProofKey{}, sealed), nil
}

// WithBrowserCandidatePageProof runs verify inside an expiring, transaction-
// bound candidate-inspection phase for exactly one page in an active metadata
// snapshot transaction. It lets the genuine repository verifier inspect the
// page metadata check before output is authorized. The phase expires on return
// and never mints a proof, guard or SQL widening; a no-op callback gains
// nothing from this function.
func WithBrowserCandidatePageProof(tx *gorm.DB, page *WikiPage, verify func(*gorm.DB) error) error {
	if tx == nil || tx.Config == nil || tx.Dialector == nil || tx.Statement == nil || tx.Statement.Context == nil ||
		verify == nil || page == nil || page.ID == "" || len(page.ID) > 256 || page.DeletedAt.Valid {
		return ErrAssetNotVisible
	}
	if tx.Name() != "sqlite" || !AssetLifecycleGuardsEnabled(tx) {
		return verify(tx.WithContext(tx.Statement.Context))
	}
	candidate, err := beginBrowserCandidateVerification(tx, page)
	if err != nil {
		return err
	}
	defer candidate.expire()
	return verify(tx.WithContext(candidate.contextWithGuard(tx.Statement.Context, page)))
}

// SealVerifiedBrowserPageProof is the sole issuer of the private sealed
// browser metadata-proof receipt. It requires an already active server-owned
// metadata snapshot transaction (owner owns tx) and independently runs the
// complete fixed receipt/seal/source/epoch/navigation/hold/physical-row
// verifier for this exact affected page before adding its Go row digest to
// the sealed receipt derived from base. It accepts no callback or caller-
// supplied proof, never trusts a guard, and can only certify an affected page
// that already has a genuine current receipt. Unaffected pages need no seal.
func SealVerifiedBrowserPageProof(base context.Context, tx *gorm.DB, tenant uint64, kb string, page *WikiPage) (context.Context, error) {
	return sealVerifiedBrowserPageLockedSnapshot(base, tx, tenant, kb, page)
}

// WithSealedVerifiedBrowserPageReadGuard installs the final revalidating
// guard and retains an existing genuine sealed receipt on base. It mints no
// proof: without a sealed receipt from SealVerifiedBrowserPageProof it behaves
// like an ordinary exported guard and never admits affected metadata rows.
func WithSealedVerifiedBrowserPageReadGuard(base context.Context, kb string, pages []string, guard WikiVerifiedReadGuard) context.Context {
	return installBrowserGuard(base, kb, pages, guard)
}

func beginBrowserCandidateVerification(tx *gorm.DB, page *WikiPage) (*browserCandidatePage, error) {
	ctx := tx.Statement.Context
	owner, ok := ctx.Value(wikiMetadataSnapshotKey{}).(*wikiMetadataSnapshot)
	if !ok || owner == nil || !owner.owns(tx) || !owner.active.Load() || !owner.authority.Matches(ctx) {
		return nil, ErrAssetNotVisible
	}
	tenant := WorkspaceWebReadTenant(ctx)
	kb := page.KnowledgeBaseID
	if tenant == 0 || page.TenantID != tenant || kb == "" || len(kb) > 256 || len(page.ID) > 256 {
		return nil, ErrAssetNotVisible
	}
	goDigest, err := WikiAssetMetadataGoDigest(page)
	if err != nil || goDigest == "" {
		return nil, ErrAssetNotVisible
	}
	pool, ok := browserProofUnderlyingDB(tx)
	if !ok || pool == nil {
		return nil, ErrAssetNotVisible
	}
	var held int64
	if err := tx.Raw("SELECT count(*) FROM knowledge_asset_wiki_holds WHERE tenant_id=? AND page_id=? AND resolved_at IS NULL",
		tenant, page.ID).Scan(&held).Error; err != nil || held != 0 {
		return nil, ErrAssetNotVisible
	}
	candidate := &browserCandidatePage{owner: owner, tenant: tenant, kb: kb, id: page.ID, goDigest: goDigest, pool: pool}
	candidate.active.Store(true)
	return candidate, nil
}

func (c *browserCandidatePage) expire() { c.active.Store(false) }

func (c *browserCandidatePage) contextWithGuard(ctx context.Context, page *WikiPage) context.Context {
	phased := context.WithValue(ctx, browserCandidatePageKey{}, c)
	guard := func(db *gorm.DB, knowledge, target string, row *WikiPage) error {
		if !c.active.Load() || db == nil || db.Statement == nil || db.Statement.Context == nil ||
			db.Statement.Context.Value(browserCandidatePageKey{}) != c ||
			knowledge != "" || target != c.kb || row != nil && (row.ID != page.ID || row.TenantID != c.tenant || row.KnowledgeBaseID != c.kb) {
			return ErrLegacySourceRestricted
		}
		return nil
	}
	return context.WithValue(phased, wikiVerifiedReadKey{}, wikiVerifiedRead{
		KB: c.kb, Guard: guard, PageIDs: []string{page.ID}, PageRestricted: true,
	})
}

// clearSealedBrowserProof shadows any inherited sealed metadata receipt so
// exported callback guard constructors cannot retain or mint proof authority.
func clearSealedBrowserProof(ctx context.Context) context.Context {
	if ctx == nil {
		return ctx
	}
	return context.WithValue(ctx, sealedBrowserProofKey{}, (*sealedBrowserPageProof)(nil))
}

func installBrowserGuard(base context.Context, kb string, pages []string, guard WikiVerifiedReadGuard) context.Context {
	proof, _ := base.Value(sealedBrowserProofKey{}).(*sealedBrowserPageProof)
	ctx := clearSealedBrowserProof(base)
	ctx = context.WithValue(ctx, wikiVerifiedReadKey{}, wikiVerifiedRead{
		KB: kb, Guard: guard, PageIDs: append([]string(nil), pages...), PageRestricted: true,
	})
	if proof != nil {
		ctx = context.WithValue(ctx, sealedBrowserProofKey{}, proof)
	}
	return ctx
}

// browserCandidateMetadataAllows admits ONLY the exact candidate page's
// metadata check during the expiring private proof-inspection phase. It cannot
// widen SQL predicates and never survives the phase or issues a proof.
func browserCandidateMetadataAllows(db *gorm.DB, page *WikiPage) bool {
	if db == nil || db.Statement == nil || db.Statement.Context == nil || page == nil || page.ID == "" || page.DeletedAt.Valid {
		return false
	}
	ctx := db.Statement.Context
	candidate, ok := ctx.Value(browserCandidatePageKey{}).(*browserCandidatePage)
	if !ok || candidate == nil || !candidate.active.Load() || candidate.owner == nil || !candidate.owner.active.Load() ||
		!candidate.owner.owns(db) || !candidate.owner.authority.Matches(ctx) ||
		WorkspaceWebReadTenant(ctx) != candidate.tenant || page.ID != candidate.id || page.TenantID != candidate.tenant ||
		page.KnowledgeBaseID != candidate.kb || len(page.ID) > 256 || len(page.KnowledgeBaseID) > 256 {
		return false
	}
	if pool, ok := browserProofUnderlyingDB(db); !ok || pool != candidate.pool {
		return false
	}
	digest, err := WikiAssetMetadataGoDigest(page)
	return err == nil && digest != "" && digest == candidate.goDigest
}

// sealedBrowserProofAllowsValid reports whether the active sealed receipt (not
// a callback guard) allows this exact pool/tenant/KB/page/digest.
func sealedBrowserProofAllowsValid(db *gorm.DB, kb, pageID string, tenant uint64, goDigest string) bool {
	if kb == "" || pageID == "" || tenant == 0 || goDigest == "" {
		return false
	}
	proof, ok := sealedBrowserProofForDB(db)
	if !ok || proof.kb != kb || proof.tenant != tenant {
		return false
	}
	digest, exists := proof.digests[pageID]
	return exists && digest == goDigest
}

func sealedBrowserProofIDs(db *gorm.DB) (string, []string, bool) {
	proof, ok := sealedBrowserProofForDB(db)
	if !ok || proof.kb == "" || len(proof.kb) > 256 || len(proof.digests) == 0 || len(proof.digests) > 4096 {
		return "", nil, false
	}
	ids := make([]string, 0, len(proof.digests))
	for id := range proof.digests {
		if id == "" || len(id) > 256 {
			return "", nil, false
		}
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return proof.kb, ids, true
}

// WithWikiGenerationPageReadGuard filters reads through a server-owned live
// page set. Newly committed, verified generation outputs may join this set.
func WithWikiGenerationPageReadGuard(
	ctx context.Context, kb string, pages func() []string, guard WikiVerifiedReadGuard,
) context.Context {
	ctx = clearSealedBrowserProof(ctx)
	return context.WithValue(ctx, wikiVerifiedReadKey{}, wikiVerifiedRead{
		KB: kb, Guard: guard, GenerationPages: pages, PageRestricted: true,
	})
}

// WithWikiVerifiedPageSubset narrows a server-issued page scope without
// replacing its proof guard or granting any additional page authority.
func WithWikiVerifiedPageSubset(ctx context.Context, kb string, ids []string) context.Context {
	scope, ok := ctx.Value(wikiVerifiedReadKey{}).(wikiVerifiedRead)
	if !ok || scope.Guard == nil || !scope.PageRestricted || scope.KB != kb {
		return ctx
	}
	live := scope.PageIDs
	if scope.GenerationPages != nil {
		live = scope.GenerationPages()
	}
	allowed := make(map[string]bool, len(live))
	for _, id := range live {
		allowed[id] = true
	}
	scope.PageIDs = nil
	for _, id := range ids {
		if allowed[id] {
			scope.PageIDs = append(scope.PageIDs, id)
		}
	}
	scope.GenerationPages = nil
	return context.WithValue(ctx, wikiVerifiedReadKey{}, scope)
}

// WithWikiVerifiedPageReadGuard attaches a page-specific verified-read guard.
func WithWikiVerifiedPageReadGuard(
	ctx context.Context,
	kb string,
	pages []string,
	guard WikiVerifiedReadGuard,
) context.Context {
	ctx = clearSealedBrowserProof(ctx)
	return context.WithValue(
		ctx,
		wikiVerifiedReadKey{},
		wikiVerifiedRead{KB: kb, Guard: guard, PageIDs: append([]string(nil), pages...), PageRestricted: true},
	)
}

// CheckWikiVerifiedPageRead checks the current page-specific verified-read guard.
func CheckWikiVerifiedPageRead(db *gorm.DB, page *WikiPage) error {
	scope, ok := db.Statement.Context.Value(wikiVerifiedReadKey{}).(wikiVerifiedRead)
	if !ok || !scope.PageRestricted {
		return nil
	}
	if scope.Guard == nil {
		return ErrLegacySourceRestricted
	}
	return scope.Guard(db, "", page.KnowledgeBaseID, page)
}

// WikiVerifiedReadGuard is issued only after the worker has captured and
// isolated a complete input closure. It is never serialized or accepted from
// request headers. Private KB checks still run before it is consumed.
type WikiVerifiedReadGuard func(*gorm.DB, string, string, *WikiPage) error

// WikiVerifiedReadActive reports a server-issued current-provenance read scope.
// Presentation overlays must not substitute historical rows into that scope.
func WikiVerifiedReadActive(ctx context.Context) bool {
	scope, ok := ctx.Value(wikiVerifiedReadKey{}).(wikiVerifiedRead)
	return ok && scope.Guard != nil
}

// WithWikiVerifiedReadGuard attaches a knowledge-base verified-read guard.
func WithWikiVerifiedReadGuard(ctx context.Context, kb string, guard WikiVerifiedReadGuard) context.Context {
	ctx = clearSealedBrowserProof(ctx)
	return context.WithValue(ctx, wikiVerifiedReadKey{}, wikiVerifiedRead{KB: kb, Guard: guard})
}

// CheckWikiVerifiedRead checks the current knowledge-base verified-read guard.
func CheckWikiVerifiedRead(db *gorm.DB, knowledge, kb string, page *WikiPage) (bool, error) {
	scope, ok := db.Statement.Context.Value(wikiVerifiedReadKey{}).(wikiVerifiedRead)
	if !ok || scope.Guard == nil {
		return false, nil
	}
	return true, scope.Guard(db, knowledge, kb, page)
}
