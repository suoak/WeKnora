package repository

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Applied explicitly by the native Wiki read query factory, never installed as
// an ORM callback. GORM evaluates scopes after the caller has composed WHERE,
// before COUNT/Find/Scan executes. It owns no transaction and is inactive unless
// the complete operation already owns this exact SQLite snapshot.
func wikiSQLiteMetadataSelectionScope(query *gorm.DB) *gorm.DB {
	owner, ok := query.Statement.Context.Value(wikiSQLiteSnapshotKey{}).(*wikiSQLiteSnapshot)
	if !ok {
		return query // existing conservative affected-row exclusion remains
	}
	if !owner.accepts(query.Statement.Context, query) {
		_ = query.AddError(ErrWikiMCPInputsChanged)
		return query
	}
	base := query.Session(&gorm.Session{})
	if grouped, present := base.Statement.Clauses["GROUP BY"]; present {
		group, valid := grouped.Expression.(clause.GroupBy)
		if !valid || len(group.Having) != 0 || len(group.Columns) != 1 ||
			group.Columns[0].Raw || group.Columns[0].Table != "" ||
			(group.Columns[0].Name != "folder_id" && group.Columns[0].Name != "page_type") {
			_ = query.AddError(ErrWikiMCPUnverified)
			return query
		}
		// The two fixed native aggregates group already-authorized physical
		// rows without HAVING. Prove those rows before aggregation; retain the
		// original GROUP BY on the eventual output query.
		base = base.WithContext(base.Statement.Context)
		delete(base.Statement.Clauses, "GROUP BY")
	}
	prepared, err := prepareWikiSQLiteMetadataRead(base, "wiki_pages")
	if err != nil {
		_ = query.AddError(err)
		return query
	}
	// Preserve the selected key on this executing statement. Returning a
	// WithContext clone would consume the original query's scope but leave its
	// context unchanged; reusing that base for Find after Count would then lose
	// the complete approval set and incorrectly exclude its affected rows.
	query.Statement.Context = prepared.Statement.Context
	return query
}

// Ordinary proof for the private SQLite pre-count engine. This does not grant
// an API document read or mint a metadata receipt. It rehashes the complete
// actual producer closure under the same caller/private/source/transaction
// scope before any affected row can join totals or ordering.
func verifyWikiMetadataSelectionSource(db *gorm.DB, page *types.WikiPage) error {
	return verifyWikiMetadataSelectionSourceCached(db, page, nil)
}

func verifyWikiMetadataSelectionSourceCached(db *gorm.DB, page *types.WikiPage, cache map[string]*wikiGenerationProof) error {
	if page == nil {
		return types.ErrAssetNotVisible
	}
	if err := types.CheckPrivateKBRead(db, "", page.KnowledgeBaseID); err != nil {
		return err
	}
	var seal WikiMCPProvenance
	if err := db.Where("page_id=? AND tenant_id=? AND knowledge_base_id=?", page.ID, page.TenantID,
		page.KnowledgeBaseID).Take(&seal).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return types.ErrAssetNotVisible
		}
		return err
	}
	if isWikiManualSeal(&seal) {
		// A legitimate unaffected manual parent keeps its existing authority
		// protocol. This never mints a fresh-metadata receipt or recertifies an
		// affected manual target (the metadata verifier already refuses it).
		proof, err := wikiManualReadProof(db, page)
		if err == nil {
			err = verifyWikiProof(db, page, proof, false, nil)
		}
		if WikiLinkReadDenied(err) {
			return types.ErrAssetNotVisible
		}
		return err
	}
	var versions map[string]string
	if len(seal.SourceVersions) > 256<<10 || json.Unmarshal([]byte(seal.SourceVersions), &versions) != nil ||
		len(versions) == 0 || len(versions) > 2048 {
		return types.ErrAssetNotVisible
	}
	selected := make(map[string]bool, len(versions))
	for id := range versions {
		if err := db.Statement.Context.Err(); err != nil {
			return err
		}
		if err := types.CheckLegacySourceRead(db, id, page.KnowledgeBaseID); err != nil {
			return err
		}
		selected[id] = true
	}
	work := db
	if types.LocalSourceContentRead(db.Statement.Context) {
		// Identical private serving mode used by wikiPageReadProof: current
		// actual document/chunk content is still hashed. No header/flag input.
		work = db.WithContext(context.WithValue(db.Statement.Context, wikiLocalPublishedReadKey{}, true))
	}
	key := wikiDigest([]any{page.TenantID, page.KnowledgeBaseID, wikiSelectionIDs(selected), types.LocalSourceContentRead(db.Statement.Context)})
	proof := cache[key]
	if proof == nil {
		if err := reserveWikiMetadataSourceInputs(work, page.TenantID, page.KnowledgeBaseID, selected); err != nil {
			return err
		}
		var err error
		// Do NOT reuse an epoch-only source cache from an earlier operation.
		// The first proof in this exact owned snapshot hashes current content.
		proof, err = wikiDependenciesSelected(work, page.KnowledgeBaseID, nil, selected)
		if err != nil {
			if WikiLinkReadDenied(err) {
				return types.ErrAssetNotVisible
			}
			return err
		}
		if cache != nil {
			cache[key] = proof
		}
	}
	affected, err := types.WikiAssetMetadataAffected(db, page)
	if err != nil {
		return err
	}
	if affected {
		// A freshness receipt was issued from exact CURRENT inputs, never an
		// old source-alias fallback. Same-epoch drift must not retain it.
		for id, version := range versions {
			if proof.Sources[id] != version {
				return types.ErrAssetNotVisible
			}
		}
	}
	// Unaffected parents retain ordinary current-input alias semantics; the
	// existing verifier recomputes those aliases from complete current inputs.
	if err := verifyWikiProof(work, page, proof, false, selected); err != nil {
		if WikiLinkReadDenied(err) {
			return types.ErrAssetNotVisible
		}
		return err
	}
	return nil
}

func prepareWikiSQLiteMetadataRead(query *gorm.DB, alias string) (*gorm.DB, error) {
	if query == nil || query.Statement == nil || query.Statement.Context == nil {
		return nil, types.ErrAssetNotVisible
	}
	if query.Name() != "sqlite" || !types.AssetLifecycleGuardsEnabled(query) {
		return query, nil
	}
	authority, err := types.CaptureWikiReadAuthority(query.Statement.Context, access.WikiReadIdentity)
	if err != nil {
		return nil, err
	}
	pool := query.Statement.ConnPool
	callback := func(cache map[string]*wikiGenerationProof) func(*gorm.DB, *types.WikiPage) error {
		return func(db *gorm.DB, page *types.WikiPage) error {
			if !wikiSamePool(pool, db.Statement.ConnPool) || !authority.Matches(db.Statement.Context) {
				return types.ErrAssetNotVisible
			}
			return verifyWikiMetadataSelectionSourceCached(db, page, cache)
		}
	}
	// Separate private snapshot-local caches: final completion rehashes each
	// complete producer set once after count/fetch. No cache crosses requests,
	// DB handles, caller policies, or the pre-count/final boundary.
	return types.PrepareWikiAssetMetadataRead(query, alias, callback(map[string]*wikiGenerationProof{}), callback(map[string]*wikiGenerationProof{}))
}

func reserveWikiMetadataSourceInputs(db *gorm.DB, tenant uint64, kb string, selected map[string]bool) error {
	return reserveWikiMetadataSourceInputsWithBudget(db, db, tenant, kb, selected)
}

// Private selected reads keep the ORIGINAL source policy context on sourceDB;
// only accounting uses the exact operation-owned bounded proof context.
func reserveWikiMetadataSourceInputsWithBudget(sourceDB, budgetDB *gorm.DB, tenant uint64, kb string, selected map[string]bool) error {
	ids := wikiSelectionIDs(selected)
	parts := func(columns string) string {
		terms := []string{}
		for _, column := range strings.Split(columns, ",") {
			terms = append(terms, `COALESCE(length(CAST("`+column+`" AS BLOB)),0)`)
		}
		return strings.Join(terms, "+")
	}
	// Exact fields fetched by the ordinary source hasher, plus its descriptor
	// metadata and connector config. Size before the original complete fallback
	// can hydrate an oversized source. This conservative aggregate is charged on
	// every actual rehash, not on a same-snapshot cached digest comparison.
	for _, statement := range []struct {
		sql  string
		args []any
	}{
		{`SELECT COALESCE(sum(` + parts(wikiIdentityColumns+",id,parse_status,enable_status,channel,metadata,file_hash") + `),0) FROM knowledges WHERE id IN ? AND tenant_id=? AND knowledge_base_id=? AND deleted_at IS NULL`, []any{ids, tenant, kb}},
		{`SELECT COALESCE(sum(` + parts(wikiInputColumns) + `),0) FROM chunks WHERE knowledge_id IN ? AND tenant_id=? AND knowledge_base_id=? AND chunk_type IN ('','text','parent_text','image_ocr','image_caption')`, []any{ids, tenant, kb}},
		{`SELECT COALESCE(sum(` + parts("id,tenant_id,knowledge_base_id,type,status,legacy_access_state,config") + `),0) FROM data_sources WHERE tenant_id=? AND knowledge_base_id=? AND type IN ('gitlab','confluence') AND id IN
 (SELECT CASE WHEN json_valid(metadata) THEN json_extract(metadata,'$.datasource_id') ELSE NULL END FROM knowledges WHERE id IN ? AND tenant_id=? AND knowledge_base_id=? AND channel IN ('gitlab','confluence'))`, []any{tenant, kb, ids, tenant, kb}},
	} {
		var raw int64
		if err := sourceDB.Raw(statement.sql, statement.args...).Scan(&raw).Error; err != nil {
			return err
		}
		if err := types.ReserveWikiMetadataSourceBytes(budgetDB, raw); err != nil {
			return err
		}
	}
	return nil
}
