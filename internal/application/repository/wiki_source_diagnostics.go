package repository

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/google/uuid"
)

// WikiSourceDiagnosticScope is an exact operator metadata scope, never a content
// grant or an eligibility attestation. This reader is not an application route.
type WikiSourceDiagnosticScope struct {
	Tenant uint64 `json:"tenant_id"`
	KB     string `json:"knowledge_base_id"`
	Source string `json:"source_id"`
}

// Valid requires a positive tenant and canonical UUIDs for both IDs.
func (s WikiSourceDiagnosticScope) Valid() bool {
	kb, e1 := uuid.Parse(s.KB)
	source, e2 := uuid.Parse(s.Source)
	return s.Tenant > 0 && e1 == nil && e2 == nil && kb.String() == s.KB &&
		source.String() == s.Source
}

// WikiSourceDiagnosticBounds records the fixed limits applied to a diagnostic read.
type WikiSourceDiagnosticBounds struct {
	TimeoutMS    int64 `json:"timeout_ms"`
	StatementMS  int   `json:"statement_timeout_ms"`
	LockMS       int   `json:"lock_timeout_ms"`
	Ops          int   `json:"op_cap"`
	SpansPerLane int   `json:"span_cap_per_lane"`
}

// WikiSourceDiagnosticDocument contains only source processing metadata.
type WikiSourceDiagnosticDocument struct {
	ParseStatus           string    `json:"parse_status"`
	SummaryStatus         string    `json:"summary_status"`
	Pending               int       `json:"pending_subtasks"`
	UpdatedAt             time.Time `json:"updated_at"`
	LatestObservedAttempt int       `json:"latest_observed_attempt"`
	NonWikiRootPresent    bool      `json:"non_wiki_root_present"`
}

// WikiSourceDiagnosticOp identifies an original ingest operation without its payload.
type WikiSourceDiagnosticOp struct {
	ID         int64      `json:"id"`
	FailCount  int        `json:"fail_count"`
	Attempt    *int       `json:"attempt"`
	EnqueuedAt time.Time  `json:"enqueued_at"`
	ClaimedAt  *time.Time `json:"claimed_at"`
}

// WikiSourceDiagnosticBlock contains only closed reasons and validated metadata.
type WikiSourceDiagnosticBlock struct {
	Reason                string     `json:"reason"`
	CheckedAt             *time.Time `json:"checked_at"`
	RetryAfter            *time.Time `json:"retry_after"`
	DependencyFingerprint string     `json:"dependency_fingerprint"`
}

// WikiSourceDiagnosticSpan projects bounded processing metadata without stored names.
type WikiSourceDiagnosticSpan struct {
	ID         int64      `json:"id"`
	Kind       string     `json:"kind"`
	Phase      string     `json:"phase"`
	Status     string     `json:"status"`
	StartedAt  *time.Time `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at"`
}

// WikiSourceDiagnosticRuntime is supplied by the operator, not inferred from a
// database row or an old container. Its observation time must remain explicit.
type WikiSourceDiagnosticRuntime struct {
	AppSourceSHA string    `json:"app_source_sha"`
	ObservedAt   time.Time `json:"observed_at"`
	Provenance   string    `json:"provenance"`
}

// WikiSourceDiagnosticReport is a scoped metadata observation, never a recovery attestation.
type WikiSourceDiagnosticReport struct {
	Runtime                 *WikiSourceDiagnosticRuntime  `json:"runtime,omitempty"`
	SchemaVersion           int                           `json:"schema_version"`
	SourceSHA               string                        `json:"source_sha"`
	SourceModified          *bool                         `json:"source_modified,omitempty"`
	ObservedStart           time.Time                     `json:"observed_start"`
	ObservedEnd             time.Time                     `json:"observed_end"`
	Scope                   WikiSourceDiagnosticScope     `json:"scope"`
	QueryBounds             WikiSourceDiagnosticBounds    `json:"query_bounds"`
	Status                  string                        `json:"status"`
	ReadOnly                bool                          `json:"read_only"`
	Document                *WikiSourceDiagnosticDocument `json:"document,omitempty"`
	Ops                     []WikiSourceDiagnosticOp      `json:"original_ingest_ops,omitempty"`
	Block                   *WikiSourceDiagnosticBlock    `json:"block,omitempty"`
	NonWikiSpans            []WikiSourceDiagnosticSpan    `json:"non_wiki_spans,omitempty"`
	WikiSpans               []WikiSourceDiagnosticSpan    `json:"wiki_spans,omitempty"`
	LastCompletedPageSpanAt *time.Time                    `json:"last_completed_page_span_at,omitempty"`
	Truncated               map[string]bool               `json:"truncated"`
	Unknowns                []string                      `json:"unknowns"`
}

// diagnoseWikiSourceTx enforces READ ONLY at PostgreSQL, not just by convention.
// No GORM model hooks, model clients, queue consumers or task writers run here.
func diagnoseWikiSourceTx(ctx context.Context, db *sql.DB) (*sql.Tx, error) {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, err
	}
	if _, err = tx.ExecContext(ctx, "SET LOCAL statement_timeout = '8s'"); err == nil {
		_, err = tx.ExecContext(ctx, "SET LOCAL lock_timeout = '2s'")
	}
	if err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	return tx, nil
}

// DiagnoseWikiSource exposes a deliberately closed projection. It never SELECTs
// bodies, names, locators, prompts, errors, profiles or complete JSON payloads.
// Even on error only fixed reason codes escape; partial snapshots are discarded.
func DiagnoseWikiSource(
	ctx context.Context,
	db *sql.DB,
	scope WikiSourceDiagnosticScope,
	timeout time.Duration,
) (out WikiSourceDiagnosticReport) {
	out = WikiSourceDiagnosticReport{
		SchemaVersion: 1,
		SourceSHA:     "unknown",
		Scope:         scope,
		ObservedStart: time.Now().UTC(),
		ReadOnly:      true,
		QueryBounds: WikiSourceDiagnosticBounds{
			TimeoutMS:    timeout.Milliseconds(),
			StatementMS:  8000,
			LockMS:       2000,
			Ops:          32,
			SpansPerLane: 128,
		},
		Status:    "unknown",
		Truncated: map[string]bool{},
		Unknowns:  diagnosticBaseUnknowns(),
	}
	defer func() { out.ObservedEnd = time.Now().UTC() }()
	if !scope.Valid() || timeout <= 0 || timeout > 8*time.Second || db == nil {
		// Invalid caller strings never reach a report or a SQL/log parameter.
		out.Scope = WikiSourceDiagnosticScope{}
		out.Unknowns = append(out.Unknowns, "invalid_scope_or_bounds")
		return
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	tx, err := diagnoseWikiSourceTx(ctx, db)
	if err != nil {
		out.Unknowns = append(out.Unknowns, diagnosticReadReason(ctx, err))
		return
	}
	defer func() { _ = tx.Rollback() }()
	if err = readWikiSourceDiagnostic(ctx, tx, &out); err == nil {
		err = tx.Commit()
	}
	if err != nil {
		out.Document = nil
		out.Ops = nil
		out.Block = nil
		out.NonWikiSpans = nil
		out.WikiSpans = nil
		out.LastCompletedPageSpanAt = nil
		out.Truncated = map[string]bool{}
		out.Unknowns = append(diagnosticBaseUnknowns(), diagnosticReadReason(ctx, err))
		return
	}
	out.Status = "observed"
	return
}

func diagnosticBaseUnknowns() []string {
	return []string{
		"queue_task_state",
		"generation_lease_ttl",
		"source_proof_validity",
		"committed_page_proof",
		"finalize_internal_phase",
	}
}

// Timestamps are bounded text, never SQL casts of untrusted legacy JSON.
func diagnosticBlockTime(value string) (*time.Time, bool) {
	if value == "" {
		return nil, false
	}
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return nil, false
	}
	return &parsed, true
}

func diagnosticReadReason(ctx context.Context, err error) string {
	var state interface{ SQLState() string }
	if errors.As(err, &state) {
		switch state.SQLState() {
		case "57014":
			return "read_timeout"
		case "55P03":
			return "read_lock_timeout"
		}
	}
	if errors.Is(err, sql.ErrNoRows) {
		return "scope_not_found"
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return "read_timeout"
	}
	if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		return "read_canceled"
	}
	return "read_failed"
}

func diagnosticEnum(value string, allowed ...string) string {
	for _, a := range allowed {
		if value == a {
			return a
		}
	}
	return "unknown"
}

func diagnosticFingerprint(value string) string {
	if len(value) != 64 {
		return "unknown"
	}
	for _, c := range value {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return "unknown"
		}
	}
	return value
}

// predicate is constructed only from the two fixed reader lanes below.
func wikiDiagnosticSpanQuery(predicate string) string {
	return `SELECT id,kind,CASE WHEN name IN ('docreader','chunking','embedding','multimodal','postprocess')
THEN name WHEN name LIKE 'postprocess.wiki.page[%' THEN 'wiki_page' WHEN name LIKE
'postprocess.wiki%' THEN 'wiki' ELSE 'other' END,status,started_at,finished_at FROM
knowledge_processing_spans WHERE knowledge_id=$1 AND attempt=$2 AND ` + predicate + ` ORDER BY id DESC LIMIT 129`
}

func readWikiSourceDiagnostic(
	ctx context.Context,
	tx *sql.Tx,
	out *WikiSourceDiagnosticReport,
) error {
	s := out.Scope
	d := &WikiSourceDiagnosticDocument{}
	err := tx.QueryRowContext(ctx, `SELECT k.parse_status, COALESCE(k.summary_status,''),
k.pending_subtasks_count, k.updated_at FROM
knowledges k JOIN knowledge_bases kb ON kb.id=k.knowledge_base_id AND kb.tenant_id=k.tenant_id JOIN
tenants t ON t.id=kb.tenant_id AND t.status='active' AND t.deleted_at IS NULL WHERE k.tenant_id=$1
AND k.knowledge_base_id=$2 AND k.id=$3 AND k.deleted_at IS NULL AND kb.deleted_at IS NULL`, s.Tenant, s.KB, s.Source).
		Scan(&d.ParseStatus, &d.SummaryStatus, &d.Pending, &d.UpdatedAt)
	if err != nil {
		return err
	}
	d.ParseStatus = diagnosticEnum(
		d.ParseStatus,
		"pending",
		"processing",
		"finalizing",
		"completed",
		"failed",
		"cancelled",
		"deleting",
	)
	d.SummaryStatus = diagnosticEnum(
		d.SummaryStatus,
		"pending",
		"processing",
		"completed",
		"failed",
		"none",
		"",
	)
	if err = tx.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(attempt),0) FROM knowledge_processing_spans WHERE knowledge_id=$1`,
		s.Source,
	).Scan(&d.LatestObservedAttempt); err != nil {
		return err
	}
	if err = tx.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM knowledge_processing_spans WHERE knowledge_id=$1 AND attempt=$2 AND
kind='root' AND name NOT LIKE 'postprocess.wiki%' LIMIT 1)`,
		s.Source, d.LatestObservedAttempt,
	).Scan(&d.NonWikiRootPresent); err != nil {
		return err
	}
	out.Document = d
	rows, err := tx.QueryContext(
		ctx,
		`SELECT id,fail_count,CASE WHEN jsonb_typeof(payload->'attempt')='number' AND (payload->>'attempt') ~
'^[0-9]{1,9}$' THEN (payload->>'attempt')::integer ELSE NULL END,enqueued_at,claimed_at FROM
task_pending_ops WHERE tenant_id=$1 AND scope='knowledge_base' AND scope_id=$2 AND
task_type='wiki:ingest' AND op='ingest' AND dedup_key=$3 ORDER BY id LIMIT 33`,
		s.Tenant,
		s.KB,
		s.Source,
	)
	if err != nil {
		return err
	}
	for rows.Next() {
		var op WikiSourceDiagnosticOp
		if err = rows.Scan(&op.ID, &op.FailCount, &op.Attempt, &op.EnqueuedAt, &op.ClaimedAt); err != nil {
			_ = rows.Close()
			return err
		}
		out.Ops = append(out.Ops, op)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return err
	}
	if len(out.Ops) > 32 {
		out.Truncated["ops"] = true
		out.Ops = out.Ops[:32]
	}
	b := &WikiSourceDiagnosticBlock{}
	var checkedAt, retryAfter string
	err = tx.QueryRowContext(ctx, `SELECT
COALESCE(LEFT(payload->>'reason',80),''),LEFT(COALESCE(payload->>'checked_at',''),64),
LEFT(COALESCE(payload->>'retry_after',''),64),COALESCE(LEFT(payload->>'dependency_fingerprint',65),'')
FROM task_pending_ops WHERE tenant_id=$1 AND scope='wiki_processing_state' AND scope_id=$2 AND
task_type='wiki:state' ORDER BY id DESC LIMIT 1`, s.Tenant, s.KB).
		Scan(&b.Reason, &checkedAt, &retryAfter, &b.DependencyFingerprint)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil {
		b.Reason = diagnosticEnum(
			b.Reason,
			"",
			"resolved",
			"source_verification_required",
			"verified_regeneration_required",
			"strict_table_review_required",
			"strict_table_configuration_required",
		)
		var valid bool
		if b.CheckedAt, valid = diagnosticBlockTime(checkedAt); !valid {
			out.Unknowns = append(out.Unknowns, "block_checked_at_unknown")
		}
		if b.RetryAfter, valid = diagnosticBlockTime(retryAfter); !valid {
			out.Unknowns = append(out.Unknowns, "block_retry_after_unknown")
		}
		b.DependencyFingerprint = diagnosticFingerprint(b.DependencyFingerprint)
		out.Block = b
	} else {
		out.Unknowns = append(out.Unknowns, "block_absent")
	}
	for _, lane := range []string{"non_wiki", "wiki"} {
		predicate := "name NOT LIKE 'postprocess.wiki%'"
		if lane == "wiki" {
			predicate = "name LIKE 'postprocess.wiki%'"
		}
		rows, err = tx.QueryContext(
			ctx,
			wikiDiagnosticSpanQuery(predicate),
			s.Source,
			d.LatestObservedAttempt,
		)
		if err != nil {
			return err
		}
		spans := []WikiSourceDiagnosticSpan{}
		for rows.Next() {
			var sp WikiSourceDiagnosticSpan
			if err = rows.Scan(&sp.ID, &sp.Kind, &sp.Phase, &sp.Status, &sp.StartedAt, &sp.FinishedAt); err != nil {
				_ = rows.Close()
				return err
			}
			sp.Phase = diagnosticEnum(
				sp.Phase,
				"docreader",
				"chunking",
				"embedding",
				"multimodal",
				"postprocess",
				"wiki_page",
				"wiki",
				"other",
			)
			sp.Kind = diagnosticEnum(sp.Kind, "root", "stage", "subspan", "generation")
			sp.Status = diagnosticEnum(
				sp.Status,
				"pending",
				"running",
				"done",
				"failed",
				"skipped",
				"cancelled",
			)
			spans = append(spans, sp)
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return err
		}
		if len(spans) > 128 {
			out.Truncated[lane+"_spans"] = true
			spans = spans[:128]
		}
		if lane == "wiki" {
			out.WikiSpans = spans
		} else {
			out.NonWikiSpans = spans
		}
	}
	// A completed page span is observed progress, not proof that a page CAS
	// committed. Neither claim time nor a running span heartbeat advances it.
	if err = tx.QueryRowContext(ctx,
		`SELECT MAX(finished_at) FROM knowledge_processing_spans WHERE knowledge_id=$1 AND attempt=$2 AND
name LIKE 'postprocess.wiki.page[%' AND status='done'`,
		s.Source, d.LatestObservedAttempt,
	).Scan(&out.LastCompletedPageSpanAt); err != nil {
		return err
	}
	if out.LastCompletedPageSpanAt == nil {
		out.Unknowns = append(out.Unknowns, "completed_page_progress_unproven")
	}
	verifiedAttempt := d.LatestObservedAttempt > 0 && len(out.Ops) > 0 && !out.Truncated["ops"]
	for _, op := range out.Ops {
		if op.Attempt == nil || *op.Attempt != d.LatestObservedAttempt {
			verifiedAttempt = false
		}
	}
	if !verifiedAttempt {
		out.Unknowns = append(out.Unknowns, "current_attempt_unverified")
	}
	return nil
}
