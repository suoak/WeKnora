package types

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/Tencent/WeKnora/internal/assetlifecycle/wikiref"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type wikiProducerClosureInternalKey struct{}

const wikiManualClosureCandidateLimit = 256

type wikiProvenanceRow struct {
	PageID           string
	TenantID         uint64
	KnowledgeBaseID  string
	PageSHA256       string
	DependencySHA256 string
	SourceVersions   string
}

type wikiManualPinPG struct {
	ID               string
	TenantID         uint64
	KnowledgeBaseID  string
	PhysicalSHA256   string
	PageSHA256       string
	DependencySHA256 string
	SourceVersions   string
}

type wikiManualPinSQLite struct {
	Cells []wikiSQLiteCell `json:"cells"`
	Seal  [3]string        `json:"seal"`
}

type wikiManualClosureHeader struct {
	ID        string
	TenantID  uint64
	KB        string
	PageBytes int64
	SealBytes int64
}

// Test-only seam (internal package) to inject a deterministic mutation between
// single-statement manual verification and outer SQL execution, proving zero
// COUNT/rank grant when a row or seal mutates after Build().
var wikiManualClosureAfterVerifyHook func(ctx context.Context) error

func cleanProducerClosureDB(db *gorm.DB, ctx context.Context) (*gorm.DB, error) {
	if db == nil || ctx == nil {
		return nil, errors.New("invalid Wiki producer closure execution database")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	internalCtx := context.WithValue(ctx, wikiProducerClosureInternalKey{}, true)
	return db.Session(&gorm.Session{NewDB: true, Context: internalCtx, Initialized: true}).Session(&gorm.Session{}), nil
}

func queryProducerClosureBool(clean *gorm.DB, query string) (bool, error) {
	rows, err := clean.Raw(query).Rows()
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return false, err
		}
		return false, errors.New("empty Wiki producer closure probe result")
	}
	var value bool
	if err := rows.Scan(&value); err != nil {
		return false, err
	}
	if rows.Next() {
		return false, errors.New("ambiguous Wiki producer closure probe result")
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	return value, nil
}

func wikiProducerHasProvenanceTable(clean *gorm.DB) (bool, error) {
	switch clean.Name() {
	case "postgres":
		return queryProducerClosureBool(clean, "SELECT to_regclass('wiki_mcp_provenance') IS NOT NULL")
	case "sqlite":
		return queryProducerClosureBool(clean,
			"SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='wiki_mcp_provenance')")
	default:
		return false, fmt.Errorf("unsupported Wiki producer closure backend: %s", clean.Name())
	}
}

func wikiProducerSoftJSONCapability(clean *gorm.DB) (bool, error) {
	switch clean.Name() {
	case "postgres":
		return queryProducerClosureBool(clean,
			"SELECT to_regprocedure('pg_catalog.pg_input_is_valid(text,text)') IS NOT NULL")
	case "sqlite":
		return queryProducerClosureBool(clean,
			`SELECT json_valid('{"a":1}')=1 AND json_type('{"a":1}')='object' AND (SELECT count(*) FROM json_each('{"a":1}'))=1`)
	default:
		return false, fmt.Errorf("unsupported Wiki producer closure JSON backend: %s", clean.Name())
	}
}

func wikiClosureDigest(v any) string {
	b, _ := json.Marshal(v)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// Mirrors repository.wikiPageDigest field-for-field so copied digest logic
// cannot drift; cross-checked against genuine sealWikiManualMutation fixtures.
func wikiClosurePageDigest(p *WikiPage) string {
	return wikiClosureDigest([]any{
		p.ID,
		p.TenantID,
		p.KnowledgeBaseID,
		p.Slug,
		p.Title,
		p.Content,
		p.Summary,
		p.Status,
		p.PageType,
		p.Aliases,
		p.SourceRefs,
		p.ChunkRefs,
		p.OutLinks,
		p.PageMetadata,
	})
}

func wikiClosureManualVersion(p *WikiPage) string {
	return wikiClosureDigest([]any{
		wikiref.ManualProofKey,
		wikiClosurePageDigest(p),
		p.Version,
		p.LastEditSource,
		p.LastEditorID,
	})
}

// verifyWikiManualClosureSeal implements the exact repository.verifyWikiManualSeal
// authentication protocol. It never accepts mixed maps, altered bodies, wrong
// authorship, non-empty source/chunk refs, or mismatched digests.
func verifyWikiManualClosureSeal(page *WikiPage, seal *wikiProvenanceRow, parsed map[string]string) bool {
	if page == nil || seal == nil || page.DeletedAt.Valid || page.Version < 1 ||
		page.LastEditorID == "" || len(page.SourceRefs) != 0 || len(page.ChunkRefs) != 0 ||
		(page.LastEditSource != WikiEditSourceUser && page.LastEditSource != WikiEditSourceRevert) {
		return false
	}
	if seal.PageID != page.ID || seal.TenantID != page.TenantID || seal.KnowledgeBaseID != page.KnowledgeBaseID {
		return false
	}
	if len(parsed) != 1 || parsed[wikiref.ManualProofKey] == "" {
		return false
	}
	pageDigest := wikiClosurePageDigest(page)
	if seal.PageSHA256 != pageDigest {
		return false
	}
	expectedVersion := wikiClosureManualVersion(page)
	if parsed[wikiref.ManualProofKey] != expectedVersion {
		return false
	}
	if wikiClosureDigest(parsed) != seal.DependencySHA256 {
		return false
	}
	return true
}

func loadWikiProvenanceByPageID(clean *gorm.DB, pageID string) (*wikiProvenanceRow, error) {
	rows, err := clean.Raw(`SELECT page_id,tenant_id,knowledge_base_id,page_sha256,dependency_sha256,source_versions
FROM wiki_mcp_provenance WHERE page_id=? LIMIT 2`, pageID).Rows()
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []wikiProvenanceRow
	for rows.Next() {
		var (
			r          wikiProvenanceRow
			tenant     sql.NullInt64
			kb, pHash  sql.NullString
			dHash, raw sql.NullString
		)
		if err := rows.Scan(&r.PageID, &tenant, &kb, &pHash, &dHash, &raw); err != nil {
			return nil, err
		}
		if !tenant.Valid || tenant.Int64 <= 0 || !kb.Valid || !pHash.Valid || !dHash.Valid || !raw.Valid {
			return nil, fmt.Errorf("wiki provenance row invalid: %w", ErrAssetNotVisible)
		}
		r.TenantID = uint64(tenant.Int64)
		r.KnowledgeBaseID = kb.String
		r.PageSHA256 = pHash.String
		r.DependencySHA256 = dHash.String
		r.SourceVersions = raw.String
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, nil
	}
	if len(out) != 1 {
		return nil, fmt.Errorf("ambiguous wiki provenance row: %w", ErrAssetNotVisible)
	}
	return &out[0], nil
}

func wikiClosurePGRawSizeSQL(alias string) string {
	parts := make([]string, 0, len(wikiAssetMetadataColumns))
	for _, name := range wikiAssetMetadataColumns {
		col := `"` + alias + `"."` + name + `"`
		switch name {
		case "tenant_id", "depth", "sort_order", "version", "created_at", "updated_at", "deleted_at":
			parts = append(parts, "32")
		case "aliases", "category_path", "source_refs", "chunk_refs", "in_links", "out_links", "page_metadata":
			parts = append(parts, "COALESCE(octet_length("+col+"::text),0)")
		default:
			parts = append(parts, "COALESCE(octet_length("+col+"),0)")
		}
	}
	return strings.Join(parts, "+")
}

func wikiClosureEmptyJSONArraySQL(dialect, col string) string {
	if dialect == "postgres" {
		return fmt.Sprintf(`(%[1]s IS NULL OR %[1]s::jsonb='null'::jsonb OR %[1]s::jsonb='[]'::jsonb)`, col)
	}
	return fmt.Sprintf(`CASE WHEN %[1]s IS NULL THEN 1 WHEN json_valid(%[1]s)=1 THEN CASE WHEN json_type(%[1]s)='null' THEN 1 WHEN json_type(%[1]s)='array' THEN json_array_length(%[1]s)=0 ELSE 0 END ELSE 0 END=1`, col)
}

func wikiManualClosureBudget(db *gorm.DB, ctx context.Context) *wikiMetadataProofBudget {
	if owner, ok := ctx.Value(wikiMetadataSnapshotKey{}).(*wikiMetadataSnapshot); ok && owner != nil && owner.owns(db) {
		return &owner.budget
	}
	return &wikiMetadataProofBudget{}
}

// verifyManualClosurePins discovers manual-seal candidates WITHOUT relying on
// source_versions LIKE as authority, reserves raw bytes against cumulative
// budget BEFORE any body hydration, and derives BOTH the hydrated Go WikiPage
// AND its exact physical pin + seal tuple from ONE single database statement
// (zero TOCTOU under PG READ COMMITTED or SQLite).
func verifyManualClosurePins(
	clean *gorm.DB, outerCtx context.Context, alias, prefix string, softJSON bool,
) (string, []any, error) {
	started := time.Now()
	budget := wikiManualClosureBudget(clean, outerCtx)
	dialect := clean.Name()
	if dialect == "sqlite" && !softJSON {
		return "", nil, nil
	}

	// Filter only by exact schema columns and server-proven KB/private scope.
	// Never rely on source_versions LIKE as authority.
	where := []string{
		"p.deleted_at IS NULL",
		"p.version>=1",
		"p.last_editor_id<>''",
		"p.last_edit_source IN (?,?)",
		"mp.tenant_id=p.tenant_id",
		"mp.knowledge_base_id=p.knowledge_base_id",
		wikiClosureEmptyJSONArraySQL(dialect, "p.source_refs"),
		wikiClosureEmptyJSONArraySQL(dialect, "p.chunk_refs"),
	}
	args := []any{WikiEditSourceUser, WikiEditSourceRevert}
	if scope, ok := outerCtx.Value(wikiVerifiedReadKey{}).(wikiVerifiedRead); ok && scope.Guard != nil && scope.KB != "" {
		where = append(where, "p.knowledge_base_id=?")
		args = append(args, scope.KB)
	} else if kb := LegacyWikiCleanupKB(outerCtx); kb != "" {
		where = append(where, "p.knowledge_base_id=?")
		args = append(args, kb)
	}
	if PrivateKBGuardsEnabled(clean) {
		access := privateKBReadExpression(outerCtx, clause.Column{Table: "p", Name: "knowledge_base_id"})
		where = append(where, "("+access.SQL+")")
		args = append(args, access.Vars...)
	}

	// Fast metadata-only existence & candidate-count check BEFORE checking full
	// physical schema readiness or reserving bytes. Generated-only KBs hit 0 rows.
	var quickCount int64
	countQuery := `SELECT count(*) FROM (SELECT 1 FROM wiki_pages p
JOIN wiki_mcp_provenance mp ON mp.page_id=p.id
WHERE ` + strings.Join(where, " AND ") + ` LIMIT ` + strconv.Itoa(wikiManualClosureCandidateLimit+1) + `) c`
	countRows, err := clean.Raw(countQuery, args...).Rows()
	if err != nil {
		return "", nil, err
	}
	if countRows.Next() {
		err = countRows.Scan(&quickCount)
	}
	closeErr := countRows.Close()
	if err != nil {
		return "", nil, err
	}
	if err := countRows.Err(); err != nil {
		return "", nil, err
	}
	if closeErr != nil {
		return "", nil, closeErr
	}
	if quickCount == 0 {
		return "", nil, nil
	}
	if quickCount > wikiManualClosureCandidateLimit {
		// Exceeding complete manual candidate bound MUST fail the whole read
		// with a typed budget error, never return truncated successful totals.
		return "", nil, &WikiMetadataReadBudgetError{}
	}

	// Physical row pinning requires the full migrated wiki_pages column contract.
	var ready bool
	if dialect == "postgres" {
		ready, err = WikiAssetMetadataSQLReady(clean)
	} else {
		ready, err = WikiAssetMetadataSQLiteReady(clean)
	}
	if err != nil {
		return "", nil, err
	}
	if !ready {
		// Partial/non-ready schema cannot physically pin rows; conservatively
		// admit 0 manual candidates (never approximate grant).
		return "", nil, nil
	}

	// Metadata-only size header query BEFORE hydrating any page body.
	var pageSizeExpr, sealSizeExpr string
	if dialect == "postgres" {
		pageSizeExpr = wikiClosurePGRawSizeSQL("p")
		sealSizeExpr = "COALESCE(octet_length(mp.source_versions),0)"
	} else {
		pageSizeExpr = wikiMetadataRawSizeSQL("p")
		sealSizeExpr = "COALESCE(length(CAST(mp.source_versions AS BLOB)),0)"
	}
	headerQuery := `SELECT p.id,p.tenant_id,p.knowledge_base_id,` + pageSizeExpr + ` AS page_bytes,` +
		sealSizeExpr + ` AS seal_bytes
FROM wiki_pages p
JOIN wiki_mcp_provenance mp ON mp.page_id=p.id
WHERE ` + strings.Join(where, " AND ") + ` ORDER BY p.id LIMIT ` + strconv.Itoa(wikiManualClosureCandidateLimit+1)
	headerRows, err := clean.Raw(headerQuery, args...).Rows()
	if err != nil {
		return "", nil, err
	}
	var headers []wikiManualClosureHeader
	for headerRows.Next() {
		var h wikiManualClosureHeader
		if err := headerRows.Scan(&h.ID, &h.TenantID, &h.KB, &h.PageBytes, &h.SealBytes); err != nil {
			_ = headerRows.Close()
			return "", nil, err
		}
		headers = append(headers, h)
	}
	headerErr := headerRows.Err()
	headerCloseErr := headerRows.Close()
	if headerErr != nil {
		return "", nil, headerErr
	}
	if headerCloseErr != nil {
		return "", nil, headerCloseErr
	}
	if len(headers) == 0 {
		return "", nil, nil
	}
	if len(headers) > wikiManualClosureCandidateLimit {
		return "", nil, &WikiMetadataReadBudgetError{}
	}

	// Reserve raw & encoded bytes BEFORE hydrating any candidate body.
	for _, h := range headers {
		if h.PageBytes < 0 || h.SealBytes < 0 {
			return "", nil, &WikiMetadataReadBudgetError{}
		}
		if h.SealBytes < 1 || h.SealBytes > wikiref.ProducerSourcesMaxBytes {
			continue
		}
		rawBytes := h.PageBytes + h.SealBytes
		var encodedBytes int64
		if dialect == "sqlite" {
			encodedBytes, err = wikiMetadataHexTransportBytes(h.PageBytes)
			if err != nil {
				return "", nil, err
			}
			encodedBytes += h.SealBytes + 256
		}
		if err := budget.consume(outerCtx, 1, rawBytes, encodedBytes, time.Since(started)); err != nil {
			return "", nil, err
		}
		started = time.Now()
	}

	if dialect == "postgres" {
		return verifyManualClosurePinsPG(clean, outerCtx, alias, prefix, headers, pageSizeExpr, budget)
	}
	return verifyManualClosurePinsSQLite(clean, outerCtx, alias, prefix, headers, pageSizeExpr, budget)
}

func scanManualSingleStatementPage(
	rows *sql.Rows, extraDests ...any,
) (*WikiPage, *wikiProvenanceRow, error) {
	var (
		page                                            WikiPage
		slug, title, content, summary, status, pageType sql.NullString
		lastEditSource, lastEditorID                    sql.NullString
		rawAliases, rawSourceRefs, rawChunkRefs         any
		rawOutLinks, rawPageMetadata                    any
		seal                                            wikiProvenanceRow
		sealTenant                                      sql.NullInt64
		sealKB, sealPageSHA, sealDepSHA, sealSources    sql.NullString
	)
	dests := []any{
		&page.ID, &page.TenantID, &page.KnowledgeBaseID,
		&slug, &title, &content, &summary, &status, &pageType,
		&rawAliases, &rawSourceRefs, &rawChunkRefs, &rawOutLinks, &rawPageMetadata,
		&page.Version, &lastEditSource, &lastEditorID, &page.DeletedAt,
		&seal.PageID, &sealTenant, &sealKB, &sealPageSHA, &sealDepSHA, &sealSources,
	}
	dests = append(dests, extraDests...)
	if err := rows.Scan(dests...); err != nil {
		return nil, nil, err
	}
	// Decode JSON columns per candidate so corrupt JSON on one candidate page
	// rejects only that candidate instead of aborting healthy sibling reads.
	if err := page.Aliases.Scan(rawAliases); err != nil {
		return nil, nil, nil
	}
	if err := page.SourceRefs.Scan(rawSourceRefs); err != nil {
		return nil, nil, nil
	}
	if err := page.ChunkRefs.Scan(rawChunkRefs); err != nil {
		return nil, nil, nil
	}
	if err := page.OutLinks.Scan(rawOutLinks); err != nil {
		return nil, nil, nil
	}
	if err := page.PageMetadata.Scan(rawPageMetadata); err != nil {
		return nil, nil, nil
	}
	page.Slug = slug.String
	page.Title = title.String
	page.Content = content.String
	page.Summary = summary.String
	page.Status = status.String
	page.PageType = pageType.String
	page.LastEditSource = lastEditSource.String
	page.LastEditorID = lastEditorID.String
	if !sealTenant.Valid || sealTenant.Int64 <= 0 || !sealKB.Valid ||
		!sealPageSHA.Valid || !sealDepSHA.Valid || !sealSources.Valid {
		return nil, nil, nil
	}
	seal.TenantID = uint64(sealTenant.Int64)
	seal.KnowledgeBaseID = sealKB.String
	seal.PageSHA256 = sealPageSHA.String
	seal.DependencySHA256 = sealDepSHA.String
	seal.SourceVersions = sealSources.String
	return &page, &seal, nil
}

func verifyManualClosurePinsPG(
	clean *gorm.DB,
	outerCtx context.Context,
	alias, prefix string,
	headers []wikiManualClosureHeader,
	pageSizeExpr string,
	budget *wikiMetadataProofBudget,
) (string, []any, error) {
	innerRowDigest, err := WikiAssetMetadataRowDigestSQL("p")
	if err != nil {
		return "", nil, err
	}
	outerRowDigest, err := WikiAssetMetadataRowDigestSQL(alias)
	if err != nil {
		return "", nil, err
	}
	var pins [][]string
	for _, h := range headers {
		if h.SealBytes < 1 || h.SealBytes > wikiref.ProducerSourcesMaxBytes {
			continue
		}
		if err := outerCtx.Err(); err != nil {
			return "", nil, err
		}
		stepStart := time.Now()
		// SINGLE SQL statement: Go WikiPage fields, exact 27-column physical
		// digest, and wiki_mcp_provenance seal tuple all come from the same
		// PostgreSQL statement MVCC snapshot (zero TOCTOU window).
		query := `SELECT p.id,p.tenant_id,p.knowledge_base_id,p.slug,p.title,p.content,p.summary,
 p.status,p.page_type,p.aliases,p.source_refs,p.chunk_refs,p.out_links,p.page_metadata,
 p.version,p.last_edit_source,p.last_editor_id,p.deleted_at,
 mp.page_id,mp.tenant_id,mp.knowledge_base_id,mp.page_sha256,mp.dependency_sha256,mp.source_versions,
 ` + innerRowDigest + ` AS physical_sha256
FROM wiki_pages p
JOIN wiki_mcp_provenance mp ON mp.page_id=p.id
WHERE p.id=? AND p.tenant_id=? AND p.knowledge_base_id=? AND p.deleted_at IS NULL
 AND mp.tenant_id=p.tenant_id AND mp.knowledge_base_id=p.knowledge_base_id
 AND (` + pageSizeExpr + `)<=? AND octet_length(mp.source_versions)<=?
LIMIT 2`
		rows, err := clean.Raw(query, h.ID, h.TenantID, h.KB, h.PageBytes, wikiref.ProducerSourcesMaxBytes).Rows()
		if err != nil {
			return "", nil, err
		}
		count := 0
		var (
			page           *WikiPage
			seal           *wikiProvenanceRow
			physicalSHA256 string
			scanErr        error
		)
		for rows.Next() {
			count++
			if count > 1 {
				break
			}
			var phys sql.NullString
			page, seal, scanErr = scanManualSingleStatementPage(rows, &phys)
			if scanErr != nil {
				break
			}
			physicalSHA256 = phys.String
		}
		rowsErr := rows.Err()
		closeErr := rows.Close()
		if scanErr != nil {
			return "", nil, scanErr
		}
		if rowsErr != nil {
			return "", nil, rowsErr
		}
		if closeErr != nil {
			return "", nil, closeErr
		}
		if err := budget.consume(outerCtx, 0, 0, 0, time.Since(stepStart)); err != nil {
			return "", nil, err
		}
		if count == 0 {
			// Check whether the row concurrently grew past the reserved byte cap.
			grew, err := wikiManualCandidateExceededBound(clean, "postgres", h.ID, h.TenantID, h.KB, h.PageBytes, pageSizeExpr)
			if err != nil {
				return "", nil, err
			}
			if grew {
				return "", nil, &WikiMetadataReadBudgetError{}
			}
			continue
		}
		if count != 1 || page == nil || seal == nil || !wikiref.IsLowerHex64(physicalSHA256) {
			continue
		}
		parsed, err := wikiref.ParseProducerSources(seal.SourceVersions)
		if err != nil || !verifyWikiManualClosureSeal(page, seal, parsed) {
			continue
		}
		if PrivateKBGuardsEnabled(clean) {
			checkDB := clean.Session(&gorm.Session{NewDB: true, Context: outerCtx, Initialized: true}).Session(&gorm.Session{})
			if err := CheckPrivateKBRead(checkDB, "", page.KnowledgeBaseID); err != nil {
				if errors.Is(err, ErrPrivateKnowledgeBase) {
					continue
				}
				return "", nil, err
			}
		}
		pins = append(pins, []string{
			page.ID,
			strconv.FormatUint(page.TenantID, 10),
			page.KnowledgeBaseID,
			physicalSHA256,
			seal.PageSHA256,
			seal.DependencySHA256,
			seal.SourceVersions,
		})
	}
	if wikiManualClosureAfterVerifyHook != nil {
		if err := wikiManualClosureAfterVerifyHook(outerCtx); err != nil {
			return "", nil, err
		}
	}
	if len(pins) == 0 {
		return "", nil, nil
	}
	encoded, err := json.Marshal(pins)
	if err != nil {
		return "", nil, err
	}
	if len(encoded) > wikiMetadataEncodedLimit {
		return "", nil, &WikiMetadataReadBudgetError{}
	}
	q := `"` + alias + `"`
	mp := prefix + "mp"
	man := prefix + "man"
	expr := fmt.Sprintf(`EXISTS(SELECT 1 FROM jsonb_array_elements(?::jsonb) %[1]s
WHERE %[1]s->>0=%[2]s.id
 AND %[1]s->>1=%[2]s.tenant_id::text
 AND %[1]s->>2=%[2]s.knowledge_base_id
 AND %[1]s->>3=%[3]s
 AND %[1]s->>4=%[4]s.page_sha256
 AND %[1]s->>5=%[4]s.dependency_sha256
 AND %[1]s->>6=%[4]s.source_versions)`, man, q, outerRowDigest, mp)
	return expr, []any{wikiMetadataSQLPayload(string(encoded))}, nil
}

func verifyManualClosurePinsSQLite(
	clean *gorm.DB,
	outerCtx context.Context,
	alias, prefix string,
	headers []wikiManualClosureHeader,
	pageSizeExpr string,
	budget *wikiMetadataProofBudget,
) (string, []any, error) {
	cellSelects := make([]string, 0, len(wikiAssetMetadataColumns)*2)
	for _, name := range wikiAssetMetadataColumns {
		col := `p."` + name + `"`
		cellSelects = append(cellSelects, "typeof("+col+")", "COALESCE(hex(CAST("+col+" AS BLOB)),'')")
	}
	var pins []wikiManualPinSQLite
	for _, h := range headers {
		if h.SealBytes < 1 || h.SealBytes > wikiref.ProducerSourcesMaxBytes {
			continue
		}
		if err := outerCtx.Err(); err != nil {
			return "", nil, err
		}
		stepStart := time.Now()
		// SINGLE SQL statement: Go WikiPage fields, all 27 exact SQLite
		// (typeof, hex(CAST(... AS BLOB))) cells, and wiki_mcp_provenance seal
		// tuple come from the exact same SQLite statement snapshot.
		query := `SELECT p.id,p.tenant_id,p.knowledge_base_id,p.slug,p.title,p.content,p.summary,
 p.status,p.page_type,p.aliases,p.source_refs,p.chunk_refs,p.out_links,p.page_metadata,
 p.version,p.last_edit_source,p.last_editor_id,p.deleted_at,
 mp.page_id,mp.tenant_id,mp.knowledge_base_id,mp.page_sha256,mp.dependency_sha256,mp.source_versions,` +
			strings.Join(cellSelects, ",") + `
FROM wiki_pages p
JOIN wiki_mcp_provenance mp ON mp.page_id=p.id
WHERE p.id=? AND p.tenant_id=? AND p.knowledge_base_id=? AND p.deleted_at IS NULL
 AND mp.tenant_id=p.tenant_id AND mp.knowledge_base_id=p.knowledge_base_id
 AND (` + pageSizeExpr + `)<=? AND length(CAST(mp.source_versions AS BLOB))<=?
LIMIT 2`
		rows, err := clean.Raw(query, h.ID, h.TenantID, h.KB, h.PageBytes, wikiref.ProducerSourcesMaxBytes).Rows()
		if err != nil {
			return "", nil, err
		}
		count := 0
		var (
			page    *WikiPage
			seal    *wikiProvenanceRow
			cells   []wikiSQLiteCell
			scanErr error
		)
		for rows.Next() {
			count++
			if count > 1 {
				break
			}
			cells = make([]wikiSQLiteCell, len(wikiAssetMetadataColumns))
			extra := make([]any, 0, len(cells)*2)
			for i := range cells {
				extra = append(extra, &cells[i][0], &cells[i][1])
			}
			page, seal, scanErr = scanManualSingleStatementPage(rows, extra...)
			if scanErr != nil {
				break
			}
		}
		rowsErr := rows.Err()
		closeErr := rows.Close()
		if scanErr != nil {
			return "", nil, scanErr
		}
		if rowsErr != nil {
			return "", nil, rowsErr
		}
		if closeErr != nil {
			return "", nil, closeErr
		}
		if err := budget.consume(outerCtx, 0, 0, 0, time.Since(stepStart)); err != nil {
			return "", nil, err
		}
		if count == 0 {
			grew, err := wikiManualCandidateExceededBound(clean, "sqlite", h.ID, h.TenantID, h.KB, h.PageBytes, pageSizeExpr)
			if err != nil {
				return "", nil, err
			}
			if grew {
				return "", nil, &WikiMetadataReadBudgetError{}
			}
			continue
		}
		if count != 1 || page == nil || seal == nil {
			continue
		}
		if _, err := wikiSQLiteCellsHash(cells); err != nil {
			return "", nil, err
		}
		parsed, err := wikiref.ParseProducerSources(seal.SourceVersions)
		if err != nil || !verifyWikiManualClosureSeal(page, seal, parsed) {
			continue
		}
		if PrivateKBGuardsEnabled(clean) {
			checkDB := clean.Session(&gorm.Session{NewDB: true, Context: outerCtx, Initialized: true}).Session(&gorm.Session{})
			if err := CheckPrivateKBRead(checkDB, "", page.KnowledgeBaseID); err != nil {
				if errors.Is(err, ErrPrivateKnowledgeBase) {
					continue
				}
				return "", nil, err
			}
		}
		pins = append(pins, wikiManualPinSQLite{
			Cells: cells,
			Seal:  [3]string{seal.PageSHA256, seal.DependencySHA256, seal.SourceVersions},
		})
	}
	if wikiManualClosureAfterVerifyHook != nil {
		if err := wikiManualClosureAfterVerifyHook(outerCtx); err != nil {
			return "", nil, err
		}
	}
	if len(pins) == 0 {
		return "", nil, nil
	}
	encoded, err := json.Marshal(pins)
	if err != nil {
		return "", nil, err
	}
	if len(encoded) > wikiMetadataEncodedLimit {
		return "", nil, &WikiMetadataReadBudgetError{}
	}
	q := `"` + alias + `"`
	mp := prefix + "mp"
	man := prefix + "man"
	conds := make([]string, 0, len(wikiAssetMetadataColumns)*2+3)
	for i, name := range wikiAssetMetadataColumns {
		col := q + `."` + name + `"`
		path := fmt.Sprintf("$.cells[%d]", i)
		conds = append(conds,
			"typeof("+col+")=json_extract("+man+".value,'"+path+"[0]')",
			"COALESCE(hex(CAST("+col+" AS BLOB)),'')=json_extract("+man+".value,'"+path+"[1]')",
		)
	}
	conds = append(conds,
		mp+".page_sha256=json_extract("+man+".value,'$.seal[0]')",
		mp+".dependency_sha256=json_extract("+man+".value,'$.seal[1]')",
		mp+".source_versions=json_extract("+man+".value,'$.seal[2]')",
	)
	expr := fmt.Sprintf("EXISTS(SELECT 1 FROM json_each(?) %s WHERE %s)", man, strings.Join(conds, " AND "))
	return expr, []any{wikiMetadataSQLPayload(string(encoded))}, nil
}

func wikiManualCandidateExceededBound(
	clean *gorm.DB, dialect, id string, tenant uint64, kb string, reservedBytes int64, pageSizeExpr string,
) (bool, error) {
	sealCheck := "octet_length(mp.source_versions)>?"
	if dialect == "sqlite" {
		sealCheck = "length(CAST(mp.source_versions AS BLOB))>?"
	}
	query := `SELECT EXISTS(SELECT 1 FROM wiki_pages p JOIN wiki_mcp_provenance mp ON mp.page_id=p.id
WHERE p.id=? AND p.tenant_id=? AND p.knowledge_base_id=? AND p.deleted_at IS NULL
 AND mp.tenant_id=p.tenant_id AND mp.knowledge_base_id=p.knowledge_base_id
 AND ((` + pageSizeExpr + `)>? OR ` + sealCheck + `))`
	rows, err := clean.Raw(query, id, tenant, kb, reservedBytes, wikiref.ProducerSourcesMaxBytes).Rows()
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	var exceeded bool
	if rows.Next() {
		if err := rows.Scan(&exceeded); err != nil {
			return false, err
		}
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	return exceeded, nil
}
