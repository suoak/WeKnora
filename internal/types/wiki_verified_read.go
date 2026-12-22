package types

import (
	"context"
	"database/sql"
	"reflect"
	"sort"
	"strconv"
	"sync/atomic"

	"gorm.io/gorm"
)

type (
	wikiVerifiedReadKey struct{}
	wikiVerifiedRead    struct {
		KB                string
		Guard             WikiVerifiedReadGuard
		PageIDs           []string
		PageRestricted    bool
		CandidateVerified bool
		GenerationPages   func() []string
		nativeOwner       NativeBrowserPageProofOwner
	}
)

// NativeBrowserPageProofOwner is an opaque server-owned native verifier object.
// The only valid implementation is the private repository
// *nativeBrowserPageProofOwner; exact package/type attestation is enforced and
// custom wrappers, promoted interfaces, functions and no-op objects are
// refused. Types never exposes an owner getter, database handle or context
// capability.
type NativeBrowserPageProofOwner interface {
	RevalidateNativeBrowserPage(db *gorm.DB, knowledge, target string, page *WikiPage) error
	NativeBrowserPageProofScope() []string
}

const nativeBrowserOwnerPackage = "github.com/Tencent/WeKnora/internal/application/repository"

func nativeBrowserProofOwnerValid(owner NativeBrowserPageProofOwner) bool {
	if owner == nil {
		return false
	}
	t := reflect.TypeOf(owner)
	return t.Kind() == reflect.Pointer && t.Elem().PkgPath() == nativeBrowserOwnerPackage &&
		t.Elem().Name() == "nativeBrowserPageProofOwner" && !reflect.ValueOf(owner).IsNil()
}

// sealedBrowserProofKey carries a private metadata-proof receipt minted ONLY
// by VerifyWithSealedBrowserPageProof from an active metadata snapshot transaction
// (owner.owns(tx)) after the fixed metadata receipt/seal/source/epoch/hold
// verifier accepted an affected page. Exported guard constructors never set
// it, so fabricated no-op callbacks cannot admit affected metadata rows.
type sealedBrowserProofKey struct{}

type nativeBrowserOwnerKey struct{}

type nativeBrowserProofInstallKey struct{}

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
	owner     NativeBrowserPageProofOwner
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

func sealedBrowserProofState(db *gorm.DB) (*sealedBrowserPageProof, wikiVerifiedRead, bool) {
	var zero wikiVerifiedRead
	if db == nil || db.Statement == nil || db.Statement.Context == nil {
		return nil, zero, false
	}
	ctx := db.Statement.Context
	if err := ctx.Err(); err != nil {
		return nil, zero, false
	}
	if BrowserCandidateProofReadOnly(ctx) {
		return nil, zero, false // candidate proof phase is private inspection, never output authority
	}
	scope, ok := ctx.Value(wikiVerifiedReadKey{}).(wikiVerifiedRead)
	if !ok || scope.Guard == nil || !scope.PageRestricted || scope.KB == "" ||
		scope.nativeOwner == nil || !nativeBrowserProofOwnerValid(scope.nativeOwner) {
		return nil, zero, false
	}
	proof, ok := ctx.Value(sealedBrowserProofKey{}).(*sealedBrowserPageProof)
	if !ok || proof == nil || proof.pool == nil || proof.kb == "" || scope.KB != proof.kb || proof.tenant == 0 ||
		len(proof.digests) == 0 || proof.owner == nil || !nativeBrowserProofOwnerValid(proof.owner) ||
		proof.owner != scope.nativeOwner {
		return nil, zero, false
	}
	if WorkspaceWebReadTenant(ctx) != proof.tenant || !proof.authority.Matches(ctx) {
		return nil, zero, false
	}
	pool, ok := browserProofUnderlyingDB(db)
	if !ok || pool != proof.pool {
		return nil, zero, false
	}
	return proof, scope, true
}

// sealVerifiedBrowserPageLockedSnapshot validates one proven page inside the
// active metadata snapshot transaction and returns the sealed metadata proof
// derived from base. Only affected pages receive a digest entry after the
// full fixed metadata receipt/seal/source/epoch/navigation verifier succeeds.
func sealVerifiedBrowserPageLockedSnapshot(base context.Context, tx *gorm.DB, nativeOwner NativeBrowserPageProofOwner, tenant uint64, kb string, page *WikiPage) (context.Context, error) {
	if base == nil || tx == nil || tx.Statement == nil || tx.Statement.Context == nil || tx.Config == nil ||
		tx.Dialector == nil || nativeOwner == nil || !nativeBrowserProofOwnerValid(nativeOwner) || tenant == 0 || kb == "" || len(kb) > 256 ||
		page == nil || page.ID == "" || len(page.ID) > 256 ||
		page.TenantID != tenant || page.KnowledgeBaseID != kb || page.DeletedAt.Valid ||
		WorkspaceWebReadTenant(base) != tenant {
		return base, ErrAssetNotVisible
	}
	if tx.Name() != "sqlite" || !AssetLifecycleGuardsEnabled(tx) {
		return base, nil // PostgreSQL and guardless fixtures keep their existing metadata policy
	}
	scoped := tx.Statement.Context
	snapshot, ok := scoped.Value(wikiMetadataSnapshotKey{}).(*wikiMetadataSnapshot)
	if !ok || snapshot == nil || !snapshot.owns(tx) || !snapshot.active.Load() || !snapshot.authority.Matches(scoped) ||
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
			existing.owner == nil || !nativeBrowserProofOwnerValid(existing.owner) || existing.owner != nativeOwner ||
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
	proof, err := wikiSQLiteVerifyMetadataReserved(tx, page, &snapshot.budget, false, false)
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
	physical, err := wikiMetadataVerifiedPhysical(tx, snapshot, page)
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
	sealed := &sealedBrowserPageProof{pool: pool, tenant: tenant, kb: kb, authority: snapshot.authority, digests: digests, owner: nativeOwner}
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
func SealVerifiedBrowserPageProof(base context.Context, tx *gorm.DB, nativeOwner NativeBrowserPageProofOwner, tenant uint64, kb string, page *WikiPage) (context.Context, error) {
	return sealVerifiedBrowserPageLockedSnapshot(base, tx, nativeOwner, tenant, kb, page)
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

// clearSealedBrowserProof removes/shadows any inherited sealed metadata receipt
// and native owner. Public callback guard constructors can never retain,
// launder or mint proof authority.
func clearSealedBrowserProof(ctx context.Context) context.Context {
	if ctx == nil {
		return ctx
	}
	ctx = context.WithValue(ctx, sealedBrowserProofKey{}, (*sealedBrowserPageProof)(nil))
	ctx = context.WithValue(ctx, nativeBrowserOwnerKey{}, (NativeBrowserPageProofOwner)(nil))
	return context.WithValue(ctx, nativeBrowserProofInstallKey{}, true)
}

// WithSealedVerifiedBrowserPageReadGuard is retained only as a compatibility
// constructor. It accepts an arbitrary callback guard and therefore shadows
// any inherited sealed proof/native owner instead of laundering it. Genuine
// issuance uses InstallNativeBrowserPageProofGuard with the exact native owner.
func WithSealedVerifiedBrowserPageReadGuard(
	base context.Context, kb string, pages []string, guard WikiVerifiedReadGuard,
) context.Context {
	return WithWikiVerifiedPageReadGuard(base, kb, pages, guard)
}

// InstallNativeBrowserPageProofGuard is called only by the genuine repository
// browser verifier after sealing pages. It requires an exact attested private
// native owner already bound into every sealed page receipt and installs only
// that owner's fixed revalidator. It refuses any existing verified page scope,
// any existing native owner capability, any prior installation marker, and any
// request to expand beyond an existing restricted scope. Arbitrary callbacks,
// wrappers, no-ops and unbound proofs are refused; no proof is minted here and
// the installer is a one-time issuance boundary.
func InstallNativeBrowserPageProofGuard(base context.Context, kb string, pages []string, owner NativeBrowserPageProofOwner) (context.Context, error) {
	if base == nil || kb == "" || len(kb) > 256 || len(pages) > 4096 || owner == nil || !nativeBrowserProofOwnerValid(owner) {
		return base, ErrAssetNotVisible
	}
	// Monotonic issuance: never reinstall or widen from any existing verified
	// page scope or previously installed native proof capability.
	if _, exists := base.Value(wikiVerifiedReadKey{}).(wikiVerifiedRead); exists {
		return base, ErrAssetNotVisible
	}
	if installed, _ := base.Value(nativeBrowserProofInstallKey{}).(bool); installed {
		return base, ErrAssetNotVisible
	}
	if existing, present := base.Value(nativeBrowserOwnerKey{}).(NativeBrowserPageProofOwner); present && existing != nil {
		return base, ErrAssetNotVisible
	}
	allowed := owner.NativeBrowserPageProofScope()
	allowedSet := make(map[string]bool, len(allowed))
	for _, id := range allowed {
		if id == "" || len(id) > 256 || allowedSet[id] {
			return base, ErrAssetNotVisible
		}
		allowedSet[id] = true
	}
	seen := make(map[string]bool, len(pages))
	for _, id := range pages {
		if id == "" || len(id) > 256 || seen[id] || !allowedSet[id] {
			return base, ErrAssetNotVisible
		}
		seen[id] = true
	}
	ctx := clearSealedBrowserProof(base)
	proof, _ := base.Value(sealedBrowserProofKey{}).(*sealedBrowserPageProof)
	if proof != nil {
		if proof.owner != owner || proof.kb != kb {
			return base, ErrAssetNotVisible
		}
		for id := range proof.digests {
			if !seen[id] {
				return base, ErrAssetNotVisible
			}
		}
		ctx = context.WithValue(ctx, sealedBrowserProofKey{}, proof)
	}
	ctx = context.WithValue(ctx, nativeBrowserProofInstallKey{}, true)
	ctx = context.WithValue(ctx, wikiVerifiedReadKey{}, wikiVerifiedRead{
		KB: kb, Guard: owner.RevalidateNativeBrowserPage, PageIDs: append([]string(nil), pages...),
		PageRestricted: true, nativeOwner: owner,
	})
	return ctx, nil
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
	proof, scope, ok := sealedBrowserProofState(db)
	if !ok || proof.kb != kb || proof.tenant != tenant {
		return false
	}
	if !browserScopeAllowsID(scope, pageID) {
		return false
	}
	digest, exists := proof.digests[pageID]
	return exists && digest == goDigest
}

func browserScopeAllowsID(scope wikiVerifiedRead, pageID string) bool {
	if pageID == "" || !scope.PageRestricted {
		return false
	}
	live := scope.PageIDs
	if scope.GenerationPages != nil {
		live = scope.GenerationPages()
	}
	for _, id := range live {
		if id == pageID {
			return true
		}
	}
	return false
}

func sealedBrowserProofIDs(db *gorm.DB) (string, []string, bool) {
	proof, scope, ok := sealedBrowserProofState(db)
	if !ok || proof.kb == "" || len(proof.kb) > 256 || len(proof.digests) == 0 || len(proof.digests) > 4096 {
		return "", nil, false
	}
	ids := make([]string, 0, len(proof.digests))
	for id := range proof.digests {
		if id == "" || len(id) > 256 {
			return "", nil, false
		}
		if browserScopeAllowsID(scope, id) {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return "", nil, false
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

// WithWikiGenerationCandidateReadGuard enforces server-owned per-candidate
// verification for over-cap generation reads without constructing an unbounded
// page-ID IN list. SQL predicates restrict rows to active, sealed, non-held
// pages in this KB, and every loaded WikiPage still passes CheckWikiVerifiedPageRead.
func WithWikiGenerationCandidateReadGuard(
	ctx context.Context, kb string, guard WikiVerifiedReadGuard,
) context.Context {
	ctx = clearSealedBrowserProof(ctx)
	return context.WithValue(ctx, wikiVerifiedReadKey{}, wikiVerifiedRead{
		KB: kb, Guard: guard, CandidateVerified: true,
	})
}

// WithWikiVerifiedPageSubset narrows a server-issued page scope without
// replacing its proof guard or granting any additional page authority.
func WithWikiVerifiedPageSubset(ctx context.Context, kb string, ids []string) context.Context {
	scope, ok := ctx.Value(wikiVerifiedReadKey{}).(wikiVerifiedRead)
	if !ok || scope.Guard == nil || !scope.PageRestricted || scope.KB != kb {
		return ctx
	}
	// A subset preserves the SAME native owner/proof for revalidation and only
	// intersects already-certified IDs. An inherited/exported owner capability
	// and any previous installation marker are shadowed on the returned
	// context, so neither extraction nor reinstall can re-expand the subset. A
	// forged/sealed scope without the exact bound native owner is not preserved.
	proof, _ := ctx.Value(sealedBrowserProofKey{}).(*sealedBrowserPageProof)
	if proof != nil && (scope.nativeOwner == nil || proof.owner != scope.nativeOwner || !nativeBrowserProofOwnerValid(scope.nativeOwner)) {
		return clearSealedBrowserProof(ctx)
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
	out := context.WithValue(ctx, wikiVerifiedReadKey{}, scope)
	out = context.WithValue(out, nativeBrowserOwnerKey{}, (NativeBrowserPageProofOwner)(nil))
	out = context.WithValue(out, nativeBrowserProofInstallKey{}, true)
	return out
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
	if !ok || (!scope.PageRestricted && !scope.CandidateVerified) {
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
