package types

import (
	"context"
	"fmt"
	"reflect"
	"sync/atomic"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// WikiMetadataCandidateHeader contains private inspection metadata only. Its
// presence proves no source/page authority and must not become a public count.
type WikiMetadataCandidateHeader struct {
	ID, KB  string
	Tenant  uint64
	Version int
	Bytes   int64
}

// ReadWikiMetadataCandidateHeaders is PRIVATE operation-owned discovery before
// source proof. No current metadata exclusion or temporary page guard is used.
// Every body still requires original source proof plus the existing private
// receipt/current-row verifier. Fixed headers, exact namespace and unresolved
// holds bound inspection without disclosing labels or granting candidate IDs.
func ReadWikiMetadataCandidateHeaders(db *gorm.DB, tenant uint64, kb, after string) ([]WikiMetadataCandidateHeader, error) {
	if db == nil || db.Statement == nil || db.Statement.Context == nil || tenant == 0 || kb == "" || len(kb) > 36 || len(after) > 36 {
		return nil, ErrAssetNotVisible
	}
	owner, ok := db.Statement.Context.Value(wikiMetadataSnapshotKey{}).(*wikiMetadataSnapshot)
	if !ok || !owner.owns(db) || WorkspaceWebReadTenant(db.Statement.Context) != tenant || WikiVerifiedReadActive(db.Statement.Context) {
		return nil, ErrAssetNotVisible
	}
	var headers []WikiMetadataCandidateHeader
	err := wikiMetadataBoundedProof(db, owner, func(work *gorm.DB) error {
		ready, err := WikiAssetMetadataSQLiteReady(work)
		if err != nil {
			return err
		}
		if !ready {
			return fmt.Errorf("Wiki metadata SQLite capability unavailable")
		}
		if err := CheckPrivateKBRead(work, "", kb); err != nil {
			return err
		}
		if err := owner.budget.consume(work.Statement.Context, 0, 0, wikiMetadataBatchSize*128, 0); err != nil {
			return err
		}
		sql := `SELECT p.id,p.tenant_id AS tenant,p.knowledge_base_id AS kb,p.version,` + wikiMetadataRawSizeSQL("p") + ` AS bytes
 FROM wiki_pages p WHERE p.tenant_id=? AND p.knowledge_base_id=? AND p.deleted_at IS NULL
 AND p.id COLLATE BINARY>? AND NOT EXISTS(SELECT 1 FROM knowledge_asset_wiki_holds h
 WHERE h.tenant_id=p.tenant_id AND h.page_id=p.id AND h.resolved_at IS NULL)
 ORDER BY p.id COLLATE BINARY LIMIT ?`
		if err := work.Raw(sql, tenant, kb, after, wikiMetadataBatchSize).Scan(&headers).Error; err != nil {
			return err
		}
		for _, h := range headers {
			if h.Tenant != tenant || h.KB != kb || h.ID == "" || len(h.ID) > 36 || h.ID <= after || h.Version < 1 || h.Bytes < 0 {
				return ErrAssetNotVisible
			}
			if _, err := wikiMetadataHexTransportBytes(h.Bytes); err != nil {
				return err
			}
			after = h.ID
		}
		return nil
	})
	return headers, err
}

// WikiMetadataCandidateSizePredicate prevents same-transaction storage faults
// from replacing a bounded header with a larger row before private hydration.
// It is a fixed size comparison, never an authorization predicate.
func WikiMetadataCandidateSizePredicate(alias string, bytes int64) (clause.Expression, error) {
	if !assetSQLIdentifier.MatchString(alias) {
		return nil, ErrAssetNotVisible
	}
	if _, err := wikiMetadataHexTransportBytes(bytes); err != nil {
		return nil, err
	}
	return clause.Expr{SQL: "(" + wikiMetadataRawSizeSQL(alias) + ")=?", Vars: []any{bytes}}, nil
}

// RunWikiMetadataInputProof bounds independent ORIGINAL-context proof work too.
// Its callback receives no new grant; caller/source/namespace checks remain
// mandatory before any temporary derived-page phase may be constructed.
func RunWikiMetadataInputProof(db *gorm.DB, proof func(*gorm.DB) error) error {
	if db == nil || db.Statement == nil || db.Statement.Context == nil || proof == nil {
		return ErrAssetNotVisible
	}
	owner, ok := db.Statement.Context.Value(wikiMetadataSnapshotKey{}).(*wikiMetadataSnapshot)
	if !ok || !owner.owns(db) {
		return ErrAssetNotVisible
	}
	return wikiMetadataBoundedProof(db, owner, proof)
}

type wikiMetadataVerifiedCandidate struct {
	page               *WikiPage
	goDigest, physical string
}

type wikiMetadataVerifiedPhaseKey struct{}

func wikiMetadataBoundCandidate(db *gorm.DB, owner *wikiMetadataSnapshot, p *WikiPage) error {
	if p == nil {
		return ErrAssetNotVisible
	}
	raw := int64(256 + len(p.PageMetadata))
	add := func(n int) error {
		if int64(n) > wikiMetadataRawLimit-raw {
			return &WikiMetadataReadBudgetError{}
		}
		raw += int64(n)
		return nil
	}
	for _, s := range []string{p.ID, p.KnowledgeBaseID, p.Slug, p.Title, p.PageType, p.Status, p.Content, p.Summary, p.ParentSlug, p.FolderID, p.WikiPath, p.LastEditSource, p.LastEditorID} {
		if err := add(len(s)); err != nil {
			return err
		}
	}
	for _, a := range []StringArray{p.Aliases, p.CategoryPath, p.SourceRefs, p.ChunkRefs, p.InLinks, p.OutLinks} {
		if len(a) > wikiMetadataRawLimit/4 {
			return &WikiMetadataReadBudgetError{}
		}
		if err := add(len(a) * 4); err != nil {
			return err
		}
		for _, s := range a {
			if err := add(len(s)); err != nil {
				return err
			}
		}
	}
	return owner.budget.consume(db.Statement.Context, 0, raw, 0, 0)
}

func wikiMetadataVerifiedPhysical(db *gorm.DB, owner *wikiMetadataSnapshot, p *WikiPage) (string, error) {
	var raw int64
	if err := db.Raw("SELECT "+wikiMetadataRawSizeSQL("p")+" FROM wiki_pages p WHERE id=? AND tenant_id=? AND knowledge_base_id=? AND deleted_at IS NULL",
		p.ID, p.TenantID, p.KnowledgeBaseID).Scan(&raw).Error; err != nil {
		return "", err
	}
	encoded, err := wikiMetadataHexTransportBytes(raw)
	if err != nil {
		return "", err
	}
	if err := owner.budget.consume(db.Statement.Context, 0, raw, encoded, 0); err != nil {
		return "", err
	}
	// A caller-held Go object must describe THIS current physical row. Binding
	// an old Go digest to a newly observed physical digest would otherwise let
	// an unaffected row's changed body influence COUNT/search before AfterFind.
	var current []*WikiPage
	if err := db.Raw("SELECT p.* FROM wiki_pages p WHERE id=? AND tenant_id=? AND knowledge_base_id=? AND version=? AND deleted_at IS NULL AND ("+
		wikiMetadataRawSizeSQL("p")+")=? LIMIT 2", p.ID, p.TenantID, p.KnowledgeBaseID, p.Version, raw).Scan(&current).Error; err != nil {
		return "", err
	}
	if len(current) != 1 {
		return "", ErrAssetNotVisible
	}
	expected, err := WikiAssetMetadataGoDigest(p)
	if err != nil {
		return "", err
	}
	actual, err := WikiAssetMetadataGoDigest(current[0])
	if err != nil {
		return "", err
	}
	if actual != expected {
		return "", ErrAssetNotVisible
	}
	return WikiAssetMetadataPhysicalDigest(db, "page", p.ID, p.TenantID, p.KnowledgeBaseID)
}

// PrepareWikiMetadataReadVerifiedPages is a narrow PRIVATE compositor, not a
// selected-set constructor. before must prove complete original authority,
// actual source closure/channel/content and the ordinary seal independently.
// Only after every exposed candidate has passed may a temporary header guard
// exist. Existing PrepareWikiAssetMetadataRead alone constructs final approval.
// No phase context/query, staging capability or receipt is returned.
func PrepareWikiMetadataReadVerifiedPages(query *gorm.DB, alias string, pages []*WikiPage,
	before, ordinary, final func(*gorm.DB, *WikiPage) error,
) (*gorm.DB, error) {
	if query == nil || query.Statement == nil || query.Statement.Context == nil || query.Statement.SkipHooks ||
		query.Statement.SQL.Len() != 0 || !assetSQLIdentifier.MatchString(alias) || before == nil || ordinary == nil || final == nil || len(pages) > 20000 {
		return nil, ErrAssetNotVisible
	}
	ctx := query.Statement.Context
	// Page guards reach Count/Scan through the installed legacy Query/Row
	// plugin. Never enter a phase on a partial DB where those execution hooks
	// are absent: calling the guard manually is not an execution fence.
	if !LegacyReadGuardsEnabled(query) {
		return nil, fmt.Errorf("Wiki metadata preparation requires installed source read guards")
	}
	owner, ok := ctx.Value(wikiMetadataSnapshotKey{}).(*wikiMetadataSnapshot)
	if !ok || !owner.owns(query) || WikiVerifiedReadActive(ctx) {
		return nil, ErrAssetNotVisible
	}
	// Materialize the protected original statement before callbacks. The
	// compositor never accepts a replacement table/filter/query from a phase.
	base := query.Session(&gorm.Session{Context: ctx, Initialized: true}).Session(&gorm.Session{})
	verified := map[string]wikiMetadataVerifiedCandidate{}
	var tenant uint64
	var kb string
	err := wikiMetadataBoundedProof(base, owner, func(work *gorm.DB) error {
		seen := map[string]bool{}
		for _, p := range pages {
			if p == nil || p.ID == "" || p.DeletedAt.Valid || p.TenantID == 0 || p.KnowledgeBaseID == "" {
				return ErrAssetNotVisible
			}
			if seen[p.ID] {
				return ErrAssetNotVisible
			}
			seen[p.ID] = true
			if tenant == 0 {
				tenant, kb = p.TenantID, p.KnowledgeBaseID
			}
			if p.TenantID != tenant || p.KnowledgeBaseID != kb {
				return ErrAssetNotVisible
			}
			if err := wikiMetadataBoundCandidate(work, owner, p); err != nil {
				return err
			}
			goDigest, err := WikiAssetMetadataGoDigest(p)
			if err != nil {
				return err
			}
			if err := before(work, p); err != nil {
				if wikiMetadataDeniedOnly(err) {
					continue
				}
				return err
			}
			actual, err := WikiAssetMetadataGoDigest(p)
			if err != nil {
				return err
			}
			if actual != goDigest {
				return ErrAssetNotVisible
			}
			physical, err := wikiMetadataVerifiedPhysical(work, owner, p)
			if err != nil {
				return err
			}
			verified[p.ID] = wikiMetadataVerifiedCandidate{page: p, goDigest: goDigest, physical: physical}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	// Each ordinary/final proof receives a NEW owned one-page phase. It never
	// closes over the header phase or carries that expired context into finish.
	wrap := func(verify func(*gorm.DB, *WikiPage) error) func(*gorm.DB, *WikiPage) error {
		return wikiMetadataVerifiedOrdinary(owner, before, verify)
	}
	var prepared *gorm.DB
	err = wikiMetadataVerifiedPhase(base, owner, kb, verified, func(phased *gorm.DB) error {
		var err error
		prepared, err = PrepareWikiAssetMetadataRead(phased, alias, wrap(ordinary), wrap(final))
		return err
	})
	if err != nil {
		return nil, err
	}
	if !owner.owns(base) {
		return nil, ErrAssetNotVisible
	}
	err = wikiMetadataBoundedProof(base, owner, func(work *gorm.DB) error {
		for _, v := range verified {
			digest, err := WikiAssetMetadataGoDigest(v.page)
			if err != nil {
				return err
			}
			physical, err := wikiMetadataVerifiedPhysical(work, owner, v.page)
			if err != nil {
				return err
			}
			if digest != v.goDigest || physical != v.physical {
				return ErrAssetNotVisible
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	selected, ok := prepared.Statement.Context.Value(wikiMetadataSelectedKey{}).(*wikiMetadataSelected)
	if !ok || selected.owner != owner || !owner.owns(base) {
		return nil, ErrAssetNotVisible
	}
	return base.WithContext(context.WithValue(ctx, wikiMetadataSelectedKey{}, selected)), nil
}

func wikiMetadataVerifiedOrdinary(owner *wikiMetadataSnapshot, before, verify func(*gorm.DB, *WikiPage) error) func(*gorm.DB, *WikiPage) error {
	return func(db *gorm.DB, p *WikiPage) error {
		if !owner.owns(db) {
			return ErrAssetNotVisible
		}
		if err := wikiMetadataBoundCandidate(db, owner, p); err != nil {
			return err
		}
		digest, err := WikiAssetMetadataGoDigest(p)
		if err != nil {
			return err
		}
		if err := before(db, p); err != nil {
			return err
		}
		actual, err := WikiAssetMetadataGoDigest(p)
		if err != nil {
			return err
		}
		if actual != digest {
			return ErrAssetNotVisible
		}
		physical, err := wikiMetadataVerifiedPhysical(db, owner, p)
		if err != nil {
			return err
		}
		if err := wikiMetadataVerifiedPhase(db, owner, p.KnowledgeBaseID, map[string]wikiMetadataVerifiedCandidate{p.ID: {page: p, goDigest: digest}}, func(phased *gorm.DB) error { return verify(phased, p) }); err != nil {
			return err
		}
		// Unaffected parents have no metadata staging receipt. Their ordinary
		// verifier still cannot mutate a source-derived row and leave a newly
		// minted phase digest standing in for the original physical object.
		actual, err = WikiAssetMetadataGoDigest(p)
		if err != nil {
			return err
		}
		current, err := wikiMetadataVerifiedPhysical(db, owner, p)
		if err != nil {
			return err
		}
		if actual != digest || current != physical || !owner.owns(db) {
			return ErrAssetNotVisible
		}
		return db.Statement.Context.Err()
	}
}

func wikiMetadataVerifiedPhase(db *gorm.DB, owner *wikiMetadataSnapshot, kb string, pages map[string]wikiMetadataVerifiedCandidate, use func(*gorm.DB) error) error {
	if !owner.owns(db) || use == nil {
		return ErrAssetNotVisible
	}
	ids := make([]string, 0, len(pages))
	for id := range pages {
		ids = append(ids, id)
	}
	var active atomic.Bool
	active.Store(true)
	defer active.Store(false)
	var phased context.Context
	lease := new(int) // opaque per-phase identity inherited by trusted deadline derivatives
	guard := func(current *gorm.DB, knowledge, target string, row *WikiPage) error {
		if !active.Load() || current == nil || current.Statement == nil || current.Statement.Context == nil ||
			current.Statement.Context.Value(wikiMetadataVerifiedPhaseKey{}) != lease ||
			!owner.owns(current) || knowledge != "" || target != kb {
			return ErrLegacySourceRestricted
		}
		if err := current.Statement.Context.Err(); err != nil {
			return err
		}
		// A temporary header/source verification phase never permits a public
		// page COUNT. Internal hold/epoch counts do not consume a Wiki guard.
		if current.Statement.Dest != nil {
			kind := reflect.TypeOf(current.Statement.Dest)
			if kind.Kind() == reflect.Pointer {
				switch kind.Elem().Kind() {
				case reflect.Int, reflect.Int64, reflect.Uint, reflect.Uint64:
					return ErrAssetNotVisible
				}
			}
		}
		if row != nil {
			v, found := pages[row.ID]
			if !found || row.KnowledgeBaseID != kb {
				return ErrAssetNotVisible
			}
			digest, err := WikiAssetMetadataGoDigest(row)
			if err != nil {
				return err
			}
			if digest != v.goDigest {
				return ErrAssetNotVisible
			}
		}
		return nil
	}
	phased = WithWikiVerifiedPageReadGuard(context.WithValue(db.Statement.Context, wikiMetadataVerifiedPhaseKey{}, lease), kb, ids, guard)
	return use(db.WithContext(phased))
}
