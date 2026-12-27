package businessdata

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"time"
)

// AdmissionInput carries the compiled authority snapshot for admission
// revalidation. Every value is derived from the trusted catalog/grant, never
// from client input. PolicyVersion is retained for API compatibility only and
// is ignored: the authoritative policy version, flags and quotas are always
// read from business_data_policy inside the admission transaction.
type AdmissionInput struct {
	SourceID       string
	TableID        string
	CatalogVersion int64
	SourceVersion  int64
	GrantVersion   int64
	PolicyVersion  int64
	References     []Reference
}

// DispatchState is the lease dispatch dimension.
type DispatchState string

const (
	// DispatchNotSent means no dispatch intent has been recorded for the lease.
	DispatchNotSent DispatchState = "not_sent"
	// DispatchPossiblySent means MarkDispatchIntent committed and the holder may
	// already have sent SQL.
	DispatchPossiblySent DispatchState = "possibly_sent"
)

// SQLLaunchBinding is the per-dispatch binding derived from a validated lease
// and handed by the executor to the trusted MySQL adapter. The adapter echoes
// it in a SQLDispatchReceipt only after the business SELECT has actually been
// sent to the server.
type SQLLaunchBinding struct {
	queryID string
	token   string
	nonce   string
}

// SQLDispatchReceipt is issued only by the trusted MySQL session adapter at
// the point the driver sent the business SELECT. Setup/EXPLAIN never produce
// it. It is not persisted and carries no SQL, arguments or results.
type SQLDispatchReceipt struct {
	issued  bool
	queryID string
	token   string
	nonce   string
}

// SQLDispatchArming is optionally implemented by ExecSession adapters that
// can report the actual business SELECT send point. The adapter must invoke
// onSent exactly once, and only after the statement was handed to the driver
// or server. An adapter that cannot provide this proof must not be used for
// business dispatch (the executor fails closed before sending SQL).
type SQLDispatchArming interface {
	ArmBusinessSQLDispatch(binding SQLLaunchBinding, onSent func(SQLDispatchReceipt))
}

// NewSQLLaunchBinding creates a fresh dispatch binding for a validated lease.
func (a *PGBeginAdmission) NewSQLLaunchBinding(lease LeaseHandle) (SQLLaunchBinding, error) {
	if a == nil || a.pools == nil || !lease.valid() || lease.instance != a.instance || lease.boot != a.boot {
		return SQLLaunchBinding{}, codeError(CodePermissionDenied)
	}
	nonce, err := randomToken()
	if err != nil {
		return SQLLaunchBinding{}, err
	}
	return SQLLaunchBinding{queryID: lease.queryID, token: lease.token, nonce: nonce}, nil
}

// AdmitExecution performs the one bounded READ COMMITTED admission
// transaction. It revalidates identity, key hash generation, source, grants
// and policy from current PG rows, locks them in the normative order, locks
// the quota singleton, reads the PG clock, then counts the rolling 1s
// admission window and active non-terminal leases in new statements under the
// fresh READ COMMITTED snapshot. On success it inserts the query start
// timestamp and the executing lease and marks the audit row executing. On any
// rejection it rolls back and creates no lease.
func (a *PGBeginAdmission) AdmitExecution(
	ctx context.Context,
	attempt AttemptHandle,
	in AdmissionInput,
) (LeaseHandle, error) {
	if a == nil || a.pools == nil {
		return LeaseHandle{}, codeError(CodeCoordinatorUnavailable)
	}
	if !attempt.validFor(a) {
		return LeaseHandle{}, codeError(CodePermissionDenied)
	}
	inv := attempt.inv
	if !validAdmissionInput(in) {
		return LeaseHandle{}, codeError(CodeInvalidArguments)
	}
	namespace := PGNamespaceDefault
	token, err := randomToken()
	if err != nil {
		return LeaseHandle{}, err
	}
	var lease LeaseHandle
	err = a.pools.withBusinessTx(ctx, inv.AbsoluteDeadline(), inv.QueryID(),
		func(txCtx context.Context, tx *sql.Tx, _ pgTxTiming) error {
			// 1. owner user row (FOR UPDATE).
			owner, err := lockBusinessOwner(txCtx, tx, inv.UserID(), true)
			if err != nil {
				return codeError(CodePermissionDenied)
			}
			if !owner.allowed() {
				return codeError(CodePermissionDenied)
			}

			// 2. key row (FOR UPDATE): owner, not revoked, not expired, hash.
			var ownerUser sql.NullString
			var keyHash string
			var revokedAt, expiresAt sql.NullTime
			var keyNow time.Time
			if err := tx.QueryRowContext(txCtx, `
SELECT owner_user_id, key_hash, revoked_at, expires_at, clock_timestamp()
FROM tenant_api_keys WHERE id = $1 FOR UPDATE`,
				inv.KeyID()).Scan(&ownerUser, &keyHash, &revokedAt, &expiresAt, &keyNow); err != nil {
				return codeError(CodePermissionDenied)
			}
			if !ownerUser.Valid || ownerUser.String != inv.UserID() || revokedAt.Valid {
				return codeError(CodePermissionDenied)
			}
			if expiresAt.Valid && !keyNow.Before(expiresAt.Time) {
				return codeError(CodePermissionDenied)
			}
			expected := inv.expectedKeyHashCopy()
			if !keyHashMatches(keyHash, expected) {
				return codeError(CodePermissionDenied)
			}

			// 3. source row (FOR SHARE): enabled, live, versions.
			if err := validateTrustedSourceTx(txCtx, tx, in.SourceID,
				in.CatalogVersion, in.SourceVersion, in.TableID, in.References); err != nil {
				return codeError(CodePermissionDenied)
			}
			var sourceEnabled bool
			var tombstone sql.NullTime
			var catalogVersion, configVersion int64
			if err := tx.QueryRowContext(txCtx, `
SELECT enabled, catalog_version, config_version, tombstone_at
FROM business_data_sources WHERE source_id = $1 FOR SHARE`,
				in.SourceID).Scan(&sourceEnabled, &catalogVersion, &configVersion, &tombstone); err != nil {
				return codeError(CodePermissionDenied)
			}
			if !sourceEnabled || tombstone.Valid ||
				catalogVersion != in.CatalogVersion || configVersion != in.SourceVersion {
				return codeError(CodePermissionDenied)
			}

			// 4. table row (FOR SHARE): enabled and current catalog version.
			var queryEnabled bool
			var tableCatalog int64
			if err := tx.QueryRowContext(txCtx, `
SELECT query_enabled, catalog_version FROM business_data_tables
WHERE source_id = $1 AND table_id = $2 FOR SHARE`,
				in.SourceID, in.TableID).Scan(&queryEnabled, &tableCatalog); err != nil {
				return codeError(CodePermissionDenied)
			}
			if !queryEnabled || tableCatalog != in.CatalogVersion {
				return codeError(CodePermissionDenied)
			}

			// 5. grant row (FOR SHARE): active, version, actions, no row policy.
			var grantID string
			var actions string
			var rowPolicy sql.NullString
			var grantVersion int64
			var notBefore, grantExpires, grantRevoked sql.NullTime
			var grantNow time.Time
			if err := tx.QueryRowContext(txCtx, `
SELECT grant_id::text, actions::text, row_policy_id::text, version,
       not_before, expires_at, revoked_at, clock_timestamp()
FROM business_data_grants
WHERE source_id = $1 AND user_id = $2 AND table_id = $3 FOR SHARE`,
				in.SourceID, inv.UserID(), in.TableID).Scan(&grantID, &actions, &rowPolicy,
				&grantVersion, &notBefore, &grantExpires, &grantRevoked, &grantNow); err != nil {
				return codeError(CodePermissionDenied)
			}
			if grantRevoked.Valid || rowPolicy.Valid || grantVersion != in.GrantVersion {
				return codeError(CodePermissionDenied)
			}
			if notBefore.Valid && grantNow.Before(notBefore.Time) {
				return codeError(CodePermissionDenied)
			}
			if grantExpires.Valid && !grantNow.Before(grantExpires.Time) {
				return codeError(CodePermissionDenied)
			}
			if !jsonbBoolTrue(actions, "query") || !jsonbBoolTrue(actions, "discover") ||
				!jsonbBoolTrue(actions, "schema") {
				return codeError(CodePermissionDenied)
			}

			// 6. sorted references: field grants (FOR SHARE) checked in order.
			refs := append([]Reference(nil), in.References...)
			sort.Slice(refs, func(i, j int) bool {
				return refs[i].CanonicalKey() < refs[j].CanonicalKey()
			})
			if len(refs) == 0 {
				return codeError(CodePermissionDenied)
			}
			for _, ref := range refs {
				if err := validateReferenceGrant(txCtx, tx, grantID, in.TableID, ref); err != nil {
					return err
				}
			}

			// 7. policy row (FOR SHARE): authoritative version and flags. The
			// caller-supplied PolicyVersion is ignored; the current persisted
			// policy version and enabled/isolated/audit flags govern admission.
			var policyVersion int64
			var globalQPS, maxConcurrent, perUser int
			var auditRequired, policyEnabled, allowIsolated bool
			var policyOrigins string
			if err := tx.QueryRowContext(txCtx, `
SELECT version, enabled, allow_isolated_access, global_qps, max_concurrent_queries,
       per_user_max_concurrent_queries, audit_required, allowed_origins::text
FROM business_data_policy WHERE namespace = $1 FOR SHARE`, namespace).
				Scan(&policyVersion, &policyEnabled, &allowIsolated, &globalQPS,
					&maxConcurrent, &perUser, &auditRequired, &policyOrigins); err != nil {
				return codeError(CodeCoordinatorUnavailable)
			}
			if !auditRequired {
				return codeError(CodeCoordinatorUnavailable)
			}
			if gate := policyGateCode(inv, policyEnabled, allowIsolated, policyOrigins); gate != "" {
				return codeError(gate)
			}
			if globalQPS < 1 || maxConcurrent < 1 || perUser < 1 {
				return codeError(CodeCoordinatorUnavailable)
			}

			// 8. own audit row (FOR UPDATE), must still be non-terminal.
			var status string
			var endedAt sql.NullTime
			if err := tx.QueryRowContext(txCtx, `
SELECT status, ended_at FROM business_data_query_logs
WHERE query_id = $1 AND event_key = $2 FOR UPDATE`,
				inv.QueryID(), inv.EventKey()).Scan(&status, &endedAt); err != nil {
				return codeError(CodeCoordinatorUnavailable)
			}
			if endedAt.Valid || (status != "started" && status != "executing") {
				return codeError(CodePermissionDenied)
			}

			// 9. quota singleton (first statement; no count in this statement).
			var quotaVersion int64
			if err := tx.QueryRowContext(txCtx, `
SELECT policy_version FROM business_data_quota_state
WHERE namespace = $1 FOR UPDATE`, namespace).Scan(&quotaVersion); err != nil {
				return codeError(CodeCoordinatorUnavailable)
			}
			if quotaVersion != policyVersion {
				return codeError(CodeCoordinatorUnavailable)
			}

			// 10. After the quota lock: PG clock read, then counts in NEW
			// statements under the fresh READ COMMITTED snapshot.
			var pgNow time.Time
			if err := tx.QueryRowContext(txCtx, `SELECT clock_timestamp()`).Scan(&pgNow); err != nil {
				return classifyPGError(err)
			}
			windowStart := pgNow.Add(-time.Second)
			var recentStarts int
			if err := tx.QueryRowContext(txCtx, `
SELECT count(*) FROM business_data_query_starts
WHERE namespace = $1 AND admitted_at > $2 AND admitted_at <= $3`,
				namespace, windowStart, pgNow).Scan(&recentStarts); err != nil {
				return classifyPGError(err)
			}
			if recentStarts >= globalQPS {
				return codeError(CodeRateLimited)
			}
			var activeLeases int
			if err := tx.QueryRowContext(txCtx, `
SELECT count(*) FROM business_data_query_leases
WHERE namespace = $1 AND terminal_at IS NULL`, namespace).Scan(&activeLeases); err != nil {
				return classifyPGError(err)
			}
			if activeLeases >= maxConcurrent {
				return codeError(CodeConcurrencyLimited)
			}
			var userLeases int
			if err := tx.QueryRowContext(txCtx, `
SELECT count(*) FROM business_data_query_leases
WHERE namespace = $1 AND user_id = $2 AND terminal_at IS NULL`,
				namespace, inv.UserID()).Scan(&userLeases); err != nil {
				return classifyPGError(err)
			}
			if userLeases >= perUser {
				return codeError(CodeConcurrencyLimited)
			}

			// 11. Insert the consumed QPS timestamp and the executing lease.
			if _, err := tx.ExecContext(txCtx, `
INSERT INTO business_data_query_starts (query_id, namespace, admitted_at)
VALUES ($1, $2, $3)`, inv.QueryID(), namespace, pgNow); err != nil {
				return classifyPGError(err)
			}
			deadline := inv.AbsoluteDeadline()
			expires := deadline.Add(time.Second)
			if _, err := tx.ExecContext(txCtx, `
INSERT INTO business_data_query_leases (
  query_id, namespace, user_id, source_id, source_generation,
  holder_instance, holder_boot, attempt_token, revision, phase,
  dispatch_state, deadline, heartbeat_at, expires_at, created_at, updated_at
) VALUES (
  $1, $2, $3, $4, $5, $6, $7, $8, 1, 'executing',
  'not_sent', $9, clock_timestamp(), $10, clock_timestamp(), clock_timestamp()
)`, inv.QueryID(), namespace, inv.UserID(), in.SourceID, in.SourceVersion,
				a.instance, a.boot, token, deadline, expires); err != nil {
				return classifyPGError(err)
			}

			// 12. Update the audit row to executing with compiled snapshot.
			tableIDsBytes, _ := json.Marshal([]string{in.TableID})
			tableIDs := string(tableIDsBytes)
			if _, err := tx.ExecContext(txCtx, `
UPDATE business_data_query_logs SET
  status = 'executing', phase = 'executing',
  source_id = $2, table_ids = $3::jsonb,
  schema_version = $4, catalog_version = $5, source_version = $6,
  grant_version = $7, policy_version = $8,
  heartbeat_at = clock_timestamp()
WHERE query_id = $1`,
				inv.QueryID(), in.SourceID, tableIDs, in.CatalogVersion,
				in.CatalogVersion, in.SourceVersion, in.GrantVersion, policyVersion); err != nil {
				return classifyPGError(err)
			}
			lease = LeaseHandle{
				queryID: inv.QueryID(), instance: a.instance, boot: a.boot,
				token: token, revision: 1, generated: true, deadline: deadline,
			}
			return nil
		})
	if err != nil {
		return LeaseHandle{}, err
	}
	return lease, nil
}

func validAdmissionInput(in AdmissionInput) bool {
	if in.SourceID == "" || len(in.SourceID) > 128 || containsControl(in.SourceID) {
		return false
	}
	if in.TableID == "" || len(in.TableID) > 64 || containsControl(in.TableID) {
		return false
	}
	if in.CatalogVersion < 1 || in.SourceVersion < 1 || in.GrantVersion < 1 {
		return false
	}
	return len(in.References) > 0
}

func jsonbBoolTrue(raw string, key string) bool {
	s := strings.ToLower(strings.ReplaceAll(raw, " ", ""))
	return strings.Contains(s, `"`+strings.ToLower(key)+`":true`)
}

func validateReferenceGrant(
	ctx context.Context,
	tx *sql.Tx,
	grantID, tableID string,
	ref Reference,
) error {
	if ref.RelationID != "" || (ref.TableID != "" && ref.TableID != tableID) {
		return codeError(CodePermissionDenied)
	}
	if ref.Use == UseQuery || ref.FieldID == "" {
		// Table-level reference; query action already verified.
		return nil
	}
	var discover, schema, project, filter, order, group, join bool
	var aggOps string
	if err := tx.QueryRowContext(ctx, `
SELECT discover, schema, project, filter, "order", "group", "join", aggregate_ops::text
FROM business_data_field_grants
WHERE grant_id = $1::uuid AND field_id = $2 AND table_id = $3 FOR SHARE`,
		grantID, ref.FieldID, tableID).Scan(&discover, &schema, &project, &filter,
		&order, &group, &join, &aggOps); err != nil {
		return codeError(CodePermissionDenied)
	}
	switch ref.Use {
	case UseDiscover:
		if !discover {
			return codeError(CodePermissionDenied)
		}
	case UseSchema:
		if !schema {
			return codeError(CodePermissionDenied)
		}
	case UseProject:
		if !project {
			return codeError(CodePermissionDenied)
		}
	case UseFilter:
		if !filter {
			return codeError(CodePermissionDenied)
		}
	case UseOrder:
		if !order {
			return codeError(CodePermissionDenied)
		}
	case UseGroup:
		if !group {
			return codeError(CodePermissionDenied)
		}
	case UseJoin:
		if !join {
			return codeError(CodePermissionDenied)
		}
	case UseAggregate:
		op := strings.ToLower(ref.Aggregate)
		if op == "" || !strings.Contains(strings.ToLower(aggOps), `"`+op+`"`) {
			return codeError(CodePermissionDenied)
		}
	default:
		return codeError(CodePermissionDenied)
	}
	return nil
}

func (h AttemptHandle) validFor(a *PGBeginAdmission) bool {
	return a != nil && h.inv != nil && h.instance == a.instance && h.boot == a.boot &&
		h.inv.QueryID() != ""
}

// CheckDispatch is read-only validation: it verifies the full handle against
// durable lease state (holder instance, boot, token, revision, phase and
// expiry) immediately before dispatch. It does not mutate or change the
// revision and returns no handle; callers must keep using the latest returned
// handle. Stale, quarantined, terminating, terminal or expired state refuses
// with zero SQL.
func (a *PGBeginAdmission) CheckDispatch(ctx context.Context, lease LeaseHandle) error {
	if a == nil || a.pools == nil || a.pools.business == nil {
		return codeError(CodeCoordinatorUnavailable)
	}
	if !lease.valid() || lease.instance != a.instance || lease.boot != a.boot {
		return codeError(CodePermissionDenied)
	}
	checkCtx, cancel := boundedReadContext(ctx, PGStatementTimeout)
	defer cancel()
	var phase, dispatchState string
	var instance, boot, token string
	var revision int64
	var terminalAt sql.NullTime
	var expired bool
	err := a.pools.business.QueryRowContext(checkCtx, `
SELECT phase, dispatch_state, holder_instance, holder_boot, attempt_token, revision,
       terminal_at, (clock_timestamp() > expires_at)
FROM business_data_query_leases WHERE query_id = $1`, lease.queryID).
		Scan(&phase, &dispatchState, &instance, &boot, &token, &revision, &terminalAt, &expired)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return codeError(CodePermissionDenied)
		}
		return classifyPGError(err)
	}
	if terminalAt.Valid || phase != "executing" {
		return codeError(CodePermissionDenied)
	}
	if expired {
		return codeError(CodeTimedOut)
	}
	if instance != lease.instance || boot != lease.boot || token != lease.token || revision != lease.revision {
		return codeError(CodePermissionDenied)
	}
	// A lease that already recorded dispatch intent may have sent SQL and
	// must never be re-dispatched.
	if dispatchState != string(DispatchNotSent) {
		return codeError(CodePermissionDenied)
	}
	return nil
}

func boundedReadContext(parent context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if parent == nil {
		parent = context.Background()
	}
	return context.WithTimeout(parent, d)
}

// leaseTxDeadline bounds lease mutations by the attempt's absolute deadline
// and the per-transaction 1s cap, whichever is earlier.
func (a *PGBeginAdmission) leaseTxDeadline(lease LeaseHandle) time.Time {
	capDeadline := a.now().Add(PGTxBudgetCap)
	if !lease.deadline.IsZero() && lease.deadline.Before(capDeadline) {
		return lease.deadline
	}
	return capDeadline
}

// MarkDispatchIntent records, after the dispatch gate and before any MySQL
// statement can be sent, that the holder intends to send SQL and may already
// have sent it. It sets dispatch_intent_at and dispatch_state=possibly_sent
// and returns the next LeaseHandle. It never writes sql_started_at.
func (a *PGBeginAdmission) MarkDispatchIntent(
	ctx context.Context,
	lease LeaseHandle,
) (LeaseHandle, error) {
	if a == nil || a.pools == nil || !lease.valid() || lease.instance != a.instance || lease.boot != a.boot {
		return LeaseHandle{}, codeError(CodePermissionDenied)
	}
	var next LeaseHandle
	err := a.pools.withBusinessTx(ctx, a.leaseTxDeadline(lease), lease.queryID,
		func(txCtx context.Context, tx *sql.Tx, _ pgTxTiming) error {
			var newRevision int64
			err := tx.QueryRowContext(txCtx, `
UPDATE business_data_query_leases SET
  dispatch_state = 'possibly_sent',
  dispatch_intent_at = clock_timestamp(),
  revision = revision + 1,
  updated_at = clock_timestamp()
WHERE query_id = $1 AND holder_instance = $2 AND holder_boot = $3
  AND attempt_token = $4 AND revision = $5
  AND phase = 'executing' AND terminal_at IS NULL
  AND clock_timestamp() <= expires_at
RETURNING revision`,
				lease.queryID, lease.instance, lease.boot, lease.token, lease.revision).
				Scan(&newRevision)
			if err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return codeError(CodePermissionDenied)
				}
				return classifyPGError(err)
			}
			next = lease
			next.revision = newRevision
			return nil
		})
	if err != nil {
		return LeaseHandle{}, err
	}
	return next, nil
}

// RecordBusinessSQLStarted records sql_started_at only when the trusted MySQL
// session adapter issued a receipt proving the business SELECT was actually
// sent. Preflight/EXPLAIN/setup and executor-synthesized values never qualify;
// without a valid receipt sql_started_at stays NULL and no estimated timestamp
// is written.
func (a *PGBeginAdmission) RecordBusinessSQLStarted(
	ctx context.Context,
	lease LeaseHandle,
	receipt SQLDispatchReceipt,
) (LeaseHandle, error) {
	if a == nil || a.pools == nil || !lease.valid() || lease.instance != a.instance || lease.boot != a.boot {
		return LeaseHandle{}, codeError(CodePermissionDenied)
	}
	if !receipt.issued || receipt.queryID != lease.queryID || receipt.token != lease.token ||
		receipt.nonce == "" {
		return LeaseHandle{}, codeError(CodePermissionDenied)
	}
	var next LeaseHandle
	err := a.pools.withBusinessTx(ctx, a.leaseTxDeadline(lease), lease.queryID,
		func(txCtx context.Context, tx *sql.Tx, _ pgTxTiming) error {
			var newRevision int64
			err := tx.QueryRowContext(txCtx, `
UPDATE business_data_query_leases SET
  sql_started_at = COALESCE(sql_started_at, clock_timestamp()),
  revision = revision + 1,
  updated_at = clock_timestamp()
WHERE query_id = $1 AND holder_instance = $2 AND holder_boot = $3
  AND attempt_token = $4 AND revision = $5
  AND phase = 'executing' AND terminal_at IS NULL
  AND dispatch_intent_at IS NOT NULL
RETURNING revision`,
				lease.queryID, lease.instance, lease.boot, lease.token, lease.revision).
				Scan(&newRevision)
			if err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return codeError(CodePermissionDenied)
				}
				return classifyPGError(err)
			}
			next = lease
			next.revision = newRevision
			return nil
		})
	if err != nil {
		return LeaseHandle{}, err
	}
	return next, nil
}
