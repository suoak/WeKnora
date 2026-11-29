package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type (
	portalLexicalScalarKey    struct{}
	portalLexicalScalarOption struct{ observer *PortalLexicalScalarObserver }
)

// WithPortalLexicalScalarTransport is a trusted operator context option. No
// header, environment, request parameter or production default enables it.
// It changes transport of a coarse ID set, never authorization or corpus scope.
func WithPortalLexicalScalarTransport(ctx context.Context, observer *PortalLexicalScalarObserver) context.Context {
	if observer == nil {
		return ctx
	}
	return context.WithValue(ctx, portalLexicalScalarKey{}, portalLexicalScalarOption{observer})
}

// NewPortalLexicalScalarObserver creates a numeric-only run observer.
func NewPortalLexicalScalarObserver() *PortalLexicalScalarObserver {
	return &PortalLexicalScalarObserver{}
}

// PortalLexicalScalarObserver stores numeric aggregates only, never IDs, SQL,
// source text, errors or a reusable lookup/authority. Own one per measured run.
type PortalLexicalScalarObserver struct {
	attempts, successes, failures, ids, bytes, overflows, empty, maxIDs atomic.Uint64
}

// PortalLexicalScalarObservation describes transport, not full corpus cardinality.
type PortalLexicalScalarObservation struct {
	Attempts           uint64 `json:"attempts"`
	Successes          uint64 `json:"successful_scalar_lookups"`
	Failures           uint64 `json:"failures"`
	MaterializedIDs    uint64 `json:"bounded_materialized_ids"`
	ScalarBytes        uint64 `json:"returned_scalar_array_bytes"`
	Overflows          uint64 `json:"overflow_fallbacks"`
	Empty              uint64 `json:"empty_sets"`
	MaxMaterializedIDs uint64 `json:"max_bounded_materialized_ids"`
}

// Snapshot reads the numeric counters; an in-flight lookup may still be pending.
func (o *PortalLexicalScalarObserver) Snapshot() PortalLexicalScalarObservation {
	if o == nil {
		return PortalLexicalScalarObservation{}
	}
	return PortalLexicalScalarObservation{
		Attempts: o.attempts.Load(), Successes: o.successes.Load(),
		Failures: o.failures.Load(), MaterializedIDs: o.ids.Load(), ScalarBytes: o.bytes.Load(),
		Overflows: o.overflows.Load(), Empty: o.empty.Load(), MaxMaterializedIDs: o.maxIDs.Load(),
	}
}

func (o *PortalLexicalScalarObserver) record(count int64, bytes int) {
	if o == nil {
		return
	}
	o.successes.Add(1)
	o.ids.Add(uint64(count))
	o.bytes.Add(uint64(bytes))
	if count == 0 {
		o.empty.Add(1)
	}
	if count > maxPortalLexicalCandidateIDs {
		o.overflows.Add(1)
	}
	for {
		old := o.maxIDs.Load()
		if old >= uint64(count) || o.maxIDs.CompareAndSwap(old, uint64(count)) {
			break
		}
	}
}

var errPortalLexicalScalarResult = errors.New("invalid bounded lexical scalar result")

type portalLexicalScalarResult struct {
	IDCount int64          `gorm:"column:id_count"`
	IDsText sql.NullString `gorm:"column:ids_text"`
}

// Build the original Pluck in DryRun to execute its exact Query callbacks,
// including PrivateKB guard injection, without executing a metadata query or
// evaluating Explain/log interpolation. Do not hand-copy any security predicate.
// GORM 1.31.1 Statement.AddVar embeds this built *DB and rebinds its parameters.
func portalLexicalScalarQuery(q *gorm.DB) (*gorm.DB, error) {
	var unused []int64
	bounded := q.Session(&gorm.Session{DryRun: true, Logger: logger.Discard}).
		Limit(maxPortalLexicalCandidateIDs+1).Pluck("e.id", &unused)
	if bounded.Error != nil {
		return nil, bounded.Error
	}
	projection := fmt.Sprintf("COUNT(*) AS id_count, CASE WHEN COUNT(*) <= %d "+
		"THEN array_agg(id ORDER BY id)::text ELSE NULL END AS ids_text", maxPortalLexicalCandidateIDs)
	return q.Session(&gorm.Session{NewDB: true}).Table("(?) AS portal_lexical_ids", bounded).Select(projection), nil
}

func portalLexicalScalarScope(ctx context.Context, q *gorm.DB, where string, vars []interface{},
	params types.RetrieveParams, observer *PortalLexicalScalarObserver,
) (string, []interface{}, error) {
	if observer != nil {
		observer.attempts.Add(1)
	}
	fail := func(err error) (string, []interface{}, error) {
		if observer != nil {
			observer.failures.Add(1)
		}
		return "", nil, err
	}
	query, err := portalLexicalScalarQuery(q)
	if err != nil {
		return fail(err)
	}
	var rows []portalLexicalScalarResult
	if err = query.WithContext(ctx).Find(&rows).Error; err != nil {
		return fail(err)
	}
	if len(rows) != 1 {
		return fail(errPortalLexicalScalarResult)
	}
	row := rows[0]
	if row.IDCount < 0 || row.IDCount > maxPortalLexicalCandidateIDs+1 {
		return fail(errPortalLexicalScalarResult)
	}
	if row.IDCount == 0 || row.IDCount > maxPortalLexicalCandidateIDs {
		if row.IDsText.Valid {
			return fail(errPortalLexicalScalarResult)
		}
		observer.record(row.IDCount, 0)
		if row.IDCount == 0 {
			return where + " AND FALSE", vars, nil
		}
		// The bounded set overflowed. As before, discard sampled identities and
		// retain the full original KB/document predicate; never truncate scope.
		where, vars = lexicalCandidateScope(where, vars, params)
		return where, vars, nil
	}
	array := row.IDsText.String
	if !row.IDsText.Valid || len(array) < 3 || array[0] != '{' || array[len(array)-1] != '}' ||
		int64(len(array)) > 21*row.IDCount+2 {
		return fail(errPortalLexicalScalarResult)
	}
	observer.record(row.IDCount, len(array))
	// PostgreSQL generated the numerically sorted complete bigint[] text. Use
	// that scalar directly; no per-ID Go scan/sort/decimal formatting or cache.
	vars = append(vars, array)
	return where + fmt.Sprintf(
		" AND id @@@ paradedb.boost(0::real,paradedb.term_set('id',$%d::bigint[]))",
		len(vars),
	), vars, nil
}
