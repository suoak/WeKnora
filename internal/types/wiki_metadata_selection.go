package types

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type (
	wikiMetadataProbeKey    struct{}
	wikiMetadataSelectedKey struct{}
)

type wikiMetadataProbe struct {
	owner  *wikiMetadataSnapshot
	active atomic.Bool
}

type wikiMetadataSelected struct {
	owner   *wikiMetadataSnapshot
	payload string
	proofs  map[string]*wikiSQLiteMetadataProof
}

// database/sql converts a string alias by its underlying string value. GORM's
// pinned ExplainSQL checks fmt.Stringer first; automatic slow/error logging or
// JSON/fmt diagnostics of Vars must never emit recoverable body hex. Do NOT
// implement driver.Valuer: GORM would unwrap it before log redaction.
type wikiMetadataSQLPayload string

func (wikiMetadataSQLPayload) String() string { return "[private Wiki proof parameter]" }
func (wikiMetadataSQLPayload) Format(state fmt.State, _ rune) {
	_, _ = state.Write([]byte("[private Wiki proof parameter]"))
}

func (wikiMetadataSQLPayload) MarshalJSON() ([]byte, error) {
	return []byte(`"[private Wiki proof parameter]"`), nil
}

func wikiMetadataDeniedOnly(err error) bool {
	if err == nil {
		return false
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		if len(joined.Unwrap()) == 0 {
			return false
		}
		for _, child := range joined.Unwrap() {
			if !wikiMetadataDeniedOnly(child) {
				return false
			}
		}
		return true
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		return wikiMetadataDeniedOnly(wrapped.Unwrap())
	}
	return errors.Is(err, ErrAssetNotVisible) || errors.Is(err, ErrPrivateKnowledgeBase) || errors.Is(err, ErrLegacySourceRestricted)
}

func wikiMetadataRawSizeSQL(alias string) string {
	columns := make([]string, 0, len(wikiAssetMetadataColumns))
	for _, name := range wikiAssetMetadataColumns {
		columns = append(columns, `COALESCE(length(CAST("`+alias+`"."`+name+`" AS BLOB)),0)`)
	}
	return strings.Join(columns, "+")
}

// Malformed retained JSON cannot force a body hydration/decoder exception.
// This is a restrictive fixed-field shape check, never value normalization;
// final approval still compares every physical typeof/BLOB byte exactly.
func wikiMetadataJSONShapeSQL(alias string) string {
	parts := make([]string, 0, len(wikiPublishedJSONColumns))
	for _, name := range wikiPublishedJSONColumns {
		column := `"` + alias + `"."` + name + `"`
		valid := "json_valid(" + column + ")"
		if name != "page_metadata" {
			valid += " AND (json_type(" + column + ")='null' OR (json_type(" + column + ")='array' AND NOT EXISTS(" +
				"SELECT 1 FROM json_each(" + column + ") metadata_shape WHERE metadata_shape.type<>'text')))"
		}
		parts = append(parts, "CASE WHEN "+column+" IS NULL THEN true WHEN json_valid("+column+") THEN ("+valid+") ELSE false END")
	}
	return strings.Join(parts, " AND ")
}

// Bound ordinary source verification too, including SQL dependency latency.
// Nested metadata checks already charge their own time; account only remaining
// wall time here. A proof-owned timeout is a typed budget refusal, while actual
// request cancellation and unrelated dependency failures retain classification.
func wikiMetadataBoundedProof(db *gorm.DB, owner *wikiMetadataSnapshot, verify func(*gorm.DB) error) error {
	ctx := db.Statement.Context
	if err := ctx.Err(); err != nil {
		return err
	}
	owner.budget.mu.Lock()
	before := owner.budget.work
	remaining := wikiMetadataProofDuration - before
	owner.budget.mu.Unlock()
	if remaining <= 0 {
		return &WikiMetadataReadBudgetError{}
	}
	limited, cancel := context.WithTimeout(ctx, remaining)
	defer cancel()
	started := time.Now()
	// The caller may be a composed wiki_pages COUNT/Find statement. Private
	// receipt/source readers must start with an empty statement, while keeping
	// its exact transaction, owner, caller and deadline. Otherwise Take(&op)
	// inherits the outer model and queries wiki_pages.task_type.
	// Materialize before any following Session/WithContext: in pinned GORM,
	// NewDB alone is lazy and WithContext would otherwise restore clone=2 over
	// the original outer statement. The final empty Session makes each nested
	// reader clone its own statement instead of mutating this clean root.
	clean := db.Session(&gorm.Session{NewDB: true, Context: limited, Initialized: true}).Session(&gorm.Session{})
	err := verify(clean)
	elapsed := time.Since(started)
	owner.budget.mu.Lock()
	nested := owner.budget.work - before
	owner.budget.mu.Unlock()
	if extra := elapsed - nested; extra > 0 {
		err = errors.Join(err, owner.budget.consume(ctx, 0, 0, 0, extra))
	}
	if ctx.Err() != nil {
		return errors.Join(err, ctx.Err())
	}
	if limited.Err() == context.DeadlineExceeded {
		if err == nil || wikiMetadataTimeoutOnly(err) {
			return &WikiMetadataReadBudgetError{}
		}
		// Do not hide an unrelated joined failure as a retryable budget error.
		return errors.Join(err, &WikiMetadataReadBudgetError{})
	}
	return err
}

func wikiMetadataTimeoutOnly(err error) bool {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		if len(joined.Unwrap()) == 0 {
			return false
		}
		for _, cause := range joined.Unwrap() {
			if !wikiMetadataTimeoutOnly(cause) {
				return false
			}
		}
		return true
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		return wikiMetadataTimeoutOnly(wrapped.Unwrap())
	}
	return errors.Is(err, context.DeadlineExceeded) || WikiMetadataReadBudgetOnly(err)
}

// PrepareWikiAssetMetadataRead is INTERNAL server read composition, not an
// HTTP/model capability. The supplied query must already contain the complete
// authorized operation filter. Only its limit/order are removed for proof;
// the returned query retains all original filtering/count/order semantics.
// The fixed repository callback MUST perform ordinary CURRENT full source/seal
// proof for each candidate and parent. A private metadata receipt alone cannot
// create the final selected set. PostgreSQL remains unchanged.
func PrepareWikiAssetMetadataRead(query *gorm.DB, alias string, ordinary func(*gorm.DB, *WikiPage) error,
	finalProof ...func(*gorm.DB, *WikiPage) error,
) (*gorm.DB, error) {
	if query == nil || query.Statement == nil || query.Statement.Context == nil {
		return nil, ErrAssetNotVisible
	}
	if query.Name() != "sqlite" || !AssetLifecycleGuardsEnabled(query) {
		return query, nil
	}
	if query.Statement.SkipHooks {
		return nil, ErrAssetNotVisible // never silently inherit/reset a caller's hook bypass
	}
	ctx := query.Statement.Context
	owner, ok := ctx.Value(wikiMetadataSnapshotKey{}).(*wikiMetadataSnapshot)
	if !ok || !owner.owns(query) || ordinary == nil || !assetSQLIdentifier.MatchString(alias) {
		return nil, ErrAssetNotVisible
	}
	if len(finalProof) > 1 || len(finalProof) == 1 && finalProof[0] == nil {
		return nil, ErrAssetNotVisible
	}
	finishOrdinary := ordinary
	if len(finalProof) == 1 {
		finishOrdinary = finalProof[0]
	}
	base := query.WithContext(ctx)
	if base.Statement.Table == "" && base.Statement.Model != nil {
		if err := base.Statement.Parse(base.Statement.Model); err != nil {
			return nil, err
		}
	}
	table, actualAlias := resourceQueryIdentity(base)
	if table != "wiki_pages" || actualAlias != alias || base.Statement.SQL.Len() != 0 {
		return nil, ErrAssetNotVisible
	}
	if _, grouped := base.Statement.Clauses["GROUP BY"]; grouped {
		return nil, fmt.Errorf("unsupported Wiki metadata aggregate selection")
	}
	selected := &wikiMetadataSelected{owner: owner, proofs: map[string]*wikiSQLiteMetadataProof{}}
	transport := map[string][]wikiSQLiteCell{}
	if err := owner.budget.consume(ctx, 0, 0, 2, 0); err != nil {
		return nil, err
	}
	q := `"` + alias + `"`
	err := wikiMetadataBoundedProof(query, owner, func(work *gorm.DB) error {
		ready, err := WikiAssetMetadataSQLiteReady(work)
		if err != nil {
			return err
		}
		if !ready {
			return fmt.Errorf("Wiki metadata SQLite capability unavailable")
		}
		affected, err := WikiAssetMetadataAffectedSQL(work, alias)
		if err != nil {
			return err
		}
		cursor := ""
		for {
			if err := work.Statement.Context.Err(); err != nil {
				return err
			}
			var headers []struct {
				ID, KB  string
				Tenant  uint64
				Version int
				Bytes   int64
			}
			err := func() error {
				probe := &wikiMetadataProbe{owner: owner}
				probe.active.Store(true)
				defer probe.active.Store(false) // exact batch lifetime, including panic/error
				probeCtx := context.WithValue(work.Statement.Context, wikiMetadataProbeKey{}, probe)
				candidates := base.WithContext(probeCtx)
				delete(candidates.Statement.Clauses, "LIMIT")
				delete(candidates.Statement.Clauses, "ORDER BY")
				visible, err := WikiPageReadPredicate(candidates, alias)
				if err != nil {
					return err
				}
				candidates = candidates.Where(visible).Where(affected).Where(wikiMetadataJSONShapeSQL(alias)).
					Where(`EXISTS(SELECT 1 FROM task_pending_ops metadata_candidate
 WHERE metadata_candidate.tenant_id=`+q+`.tenant_id AND metadata_candidate.scope=?
 AND metadata_candidate.scope_id=`+q+`.knowledge_base_id AND metadata_candidate.task_type='wiki:metadata_attestation'
 AND metadata_candidate.op='attested' AND metadata_candidate.claimed_at IS NULL AND metadata_candidate.fail_count=0
 AND CASE WHEN length(CAST(metadata_candidate.payload AS BLOB)) BETWEEN 1 AND 262144 AND json_valid(metadata_candidate.payload)
 THEN json_extract(metadata_candidate.payload,'$.page_id')=`+q+`.id
 AND json_type(metadata_candidate.payload,'$.version')='integer'
 AND json_extract(metadata_candidate.payload,'$.version')=`+q+`.version ELSE false END)`, WikiAssetMetadataAttestationScope)
				if cursor != "" {
					candidates = candidates.Where(q+`.id COLLATE BINARY>?`, cursor)
				}
				return candidates.Distinct().Select(q + `.id,` + q + `.tenant_id AS tenant,` + q + `.knowledge_base_id AS kb,` +
					q + `.version,` + wikiMetadataRawSizeSQL(alias) + ` AS bytes`).Order(q + `.id COLLATE BINARY`).
					Limit(wikiMetadataBatchSize).Scan(&headers).Error
			}()
			if err != nil {
				return err
			}
			if len(headers) == 0 {
				break
			}
			for _, header := range headers {
				if header.ID == "" || header.ID <= cursor || header.Tenant == 0 || header.KB == "" || header.Version < 1 {
					return ErrAssetNotVisible
				}
				cursor = header.ID
				encoded, err := wikiMetadataHexTransportBytes(header.Bytes)
				if err != nil {
					return err
				}
				key := wikiMetadataCandidate{tenant: header.Tenant, kb: header.KB, id: header.ID, version: header.Version}
				if err := owner.reserveCandidate(work.Statement.Context, key); err != nil {
					return err
				}
				if err := owner.budget.consume(work.Statement.Context, 0, header.Bytes, encoded, 0); err != nil {
					return err
				}
				var pages []*WikiPage
				if err := work.Raw(`SELECT * FROM wiki_pages WHERE id=? AND tenant_id=? AND knowledge_base_id=?
 AND version=? AND deleted_at IS NULL AND (`+wikiMetadataRawSizeSQL("wiki_pages")+`)=? LIMIT 2`,
					header.ID, header.Tenant, header.KB, header.Version, header.Bytes).Scan(&pages).Error; err != nil {
					return err
				}
				if len(pages) != 1 {
					return ErrAssetNotVisible
				}
				page := pages[0]
				proof, err := wikiSQLiteVerifyMetadataReserved(work, page, &owner.budget, false, true)
				if wikiMetadataDeniedOnly(err) {
					continue
				}
				if err != nil {
					return err
				}
				if err := wikiMetadataVerifyTree(work, page, proof, owner, ordinary, map[string]bool{}); err != nil {
					if wikiMetadataDeniedOnly(err) {
						continue
					}
					return err
				}
				// Include exact JSON transport overhead BEFORE constructing it.
				overhead := int64(2*len(header.ID) + 5)
				for _, cell := range proof.cells {
					overhead += int64(len(cell[0]) + 8)
				}
				if err := owner.budget.consume(work.Statement.Context, 0, 0, overhead, 0); err != nil {
					return err
				}
				selected.proofs[header.ID] = proof
				transport[proof.cells[0][1]] = proof.cells
				if err := owner.addFinish(key, proof.key+":"+proof.receipt.GoSHA256, func(final *gorm.DB) error {
					return wikiMetadataBoundedProof(final, owner, func(current *gorm.DB) error {
						return wikiMetadataVerifyTree(current, page, proof, owner, finishOrdinary, map[string]bool{})
					})
				}); err != nil {
					return err
				}
			}
			if len(headers) < wikiMetadataBatchSize {
				break
			}
		}
		payload, err := json.Marshal(transport)
		if err != nil {
			return err
		}
		if len(payload) > wikiMetadataEncodedLimit {
			return &WikiMetadataReadBudgetError{}
		}
		selected.payload = string(payload)
		return work.Statement.Context.Err()
	})
	if err != nil {
		return nil, err
	}
	return query.WithContext(context.WithValue(ctx, wikiMetadataSelectedKey{}, selected)), nil
}

func wikiMetadataVerifyTree(db *gorm.DB, page *WikiPage, proof *wikiSQLiteMetadataProof, owner *wikiMetadataSnapshot,
	ordinary func(*gorm.DB, *WikiPage) error, path map[string]bool,
) error {
	return wikiMetadataVerifyTreeMode(db, page, proof, owner, ordinary, path, nil)
}

func wikiMetadataVerifyTreeMode(db *gorm.DB, page *WikiPage, proof *wikiSQLiteMetadataProof, owner *wikiMetadataSnapshot,
	ordinary func(*gorm.DB, *WikiPage) error, path map[string]bool, generation *wikiGenerationMetadataMode,
) error {
	// Private source verification returns no raw document/page to the caller.
	// Remove only the page-only derived-read capability; retain the ORIGINAL
	// caller, exact document/workspace/private/source policy and every guard.
	// The eventual public query keeps its original context and scope unchanged.
	db = db.WithContext(context.WithValue(db.Statement.Context, wikiVerifiedReadKey{}, wikiVerifiedRead{}))
	if len(path) >= 64 || path[page.ID] {
		return ErrAssetNotVisible
	}
	path[page.ID] = true
	defer delete(path, page.ID)
	if generation != nil {
		if err := generation.bind(db, page); err != nil {
			return err
		}
		if err := generation.revalidate(db, page, nil); err != nil {
			return err
		}
		if err := generation.bind(db, page); err != nil {
			return err
		}
	} else if proof != nil {
		if err := withWikiMetadataStaging(db, page, proof, func(staged *gorm.DB) error { return ordinary(staged, page) }); err != nil {
			return err
		}
	} else if err := ordinary(db, page); err != nil {
		return err
	}
	if page.ParentSlug == "" {
		return nil
	}
	var headers []struct {
		ID    string
		Bytes int64
	}
	parentID := "id"
	if generation != nil {
		if err := owner.budget.consume(db.Statement.Context, 0, 2*512, 0, 0); err != nil {
			return err
		}
		parentID = `CASE WHEN typeof(parent.id)='text' AND length(CAST(parent.id AS BLOB)) BETWEEN 1 AND 36 THEN parent.id ELSE NULL END AS id`
	}
	if err := db.Raw(`SELECT `+parentID+`,`+wikiMetadataRawSizeSQL("parent")+` AS bytes FROM wiki_pages parent
 WHERE tenant_id=? AND knowledge_base_id=? AND slug=? AND deleted_at IS NULL AND (`+wikiMetadataJSONShapeSQL("parent")+`) LIMIT 2`,
		page.TenantID, page.KnowledgeBaseID, page.ParentSlug).Scan(&headers).Error; err != nil {
		return err
	}
	if len(headers) != 1 {
		return ErrAssetNotVisible
	}
	if generation != nil && (headers[0].ID == "" || len(headers[0].ID) > 36) {
		return ErrAssetNotVisible
	}
	encoded, err := wikiMetadataHexTransportBytes(headers[0].Bytes)
	if err != nil {
		return err
	}
	if err := owner.budget.consume(db.Statement.Context, 0, headers[0].Bytes, encoded, 0); err != nil {
		return err
	}
	var parents []*WikiPage
	if err := db.Raw(`SELECT * FROM wiki_pages WHERE id=? AND tenant_id=? AND knowledge_base_id=?
 AND deleted_at IS NULL AND (`+wikiMetadataRawSizeSQL("wiki_pages")+`)=? LIMIT 2`,
		headers[0].ID, page.TenantID, page.KnowledgeBaseID, headers[0].Bytes).Scan(&parents).Error; err != nil {
		return err
	}
	if len(parents) != 1 {
		return ErrAssetNotVisible
	}
	parent := parents[0]
	affected, err := WikiAssetMetadataAffected(db, parent)
	if err != nil {
		return err
	}
	var parentProof *wikiSQLiteMetadataProof
	if affected {
		if err := owner.reserveCandidate(db.Statement.Context, wikiMetadataCandidateFor(parent)); err != nil {
			return err
		}
		parentProof, err = wikiSQLiteVerifyMetadataReservedMode(db, parent, &owner.budget, false, true, generation)
		if err != nil {
			return err
		}
	}
	return wikiMetadataVerifyTreeMode(db, parent, parentProof, owner, ordinary, path, generation)
}

func (s *wikiMetadataSelected) predicate(db *gorm.DB, alias, affected string) (clause.Expression, error) {
	if s == nil || !s.owner.owns(db) {
		return nil, ErrAssetNotVisible
	}
	q := `"` + alias + `"`
	conditions := make([]string, 0, len(wikiAssetMetadataColumns)*2)
	for i, column := range wikiAssetMetadataColumns {
		path := fmt.Sprintf("'$[%d]", i)
		value := q + `."` + column + `"`
		conditions = append(conditions, "typeof("+value+")=json_extract(metadata_allowed.value,"+path+"[0]')",
			"hex(CAST("+value+" AS BLOB))=json_extract(metadata_allowed.value,"+path+"[1]')")
	}
	return clause.Expr{SQL: `CASE WHEN NOT (` + affected + `) THEN true ELSE EXISTS(SELECT 1 FROM json_each(?) metadata_allowed
 WHERE metadata_allowed.key=hex(CAST(` + q + `.id AS BLOB)) AND ` + strings.Join(conditions, " AND ") + `) END`, Vars: []any{wikiMetadataSQLPayload(s.payload)}}, nil
}
