package businessdata

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// MetadataAdmissionInput is the trusted input for one metadata tool call
// (list_data_tables or get_data_table_schema). It carries no client SQL or
// connection details; SourceID is selected server-side.
type MetadataAdmissionInput struct {
	SourceID string
	TableID  string // required for get_data_table_schema, empty for list_data_tables
}

// MetadataAuthority is the locked snapshot returned by AdmitMetadata for the
// metadata executor to encode the visible payload from. It is discarded after
// the single Finalize transaction commits.
type MetadataAuthority struct {
	Snapshot AuthoritySnapshot
	Catalog  Catalog
	Grant    VerifiedGrant
	// VisibilityHash binds the exact visible metadata set at admission; it
	// is an in-memory fingerprint only and is never persisted or returned.
	VisibilityHash [32]byte
}

// metadataVisibilityHash computes a canonical SHA-256 fingerprint of the
// exact visible metadata entries for one metadata tool/catalog/grant
// snapshot. It returns false when the visible set is empty, so callers fail
// closed. Byte-for-byte set equality at Finalize prevents partial revocation
// of one table/field from being overlooked while other entries remain.
func metadataVisibilityHash(
	tool ToolName, tableID string, catalog Catalog, grant VerifiedGrant,
) ([32]byte, bool) {
	var zero [32]byte
	if !validAuthoritySnapshot(catalog, grant) {
		return zero, false
	}
	var payload struct {
		Tool      ToolName          `json:"tool"`
		TableID   string            `json:"table_id,omitempty"`
		Tables    []VisibleTable    `json:"tables,omitempty"`
		Fields    []VisibleField    `json:"fields,omitempty"`
		Relations []VisibleRelation `json:"relations,omitempty"`
	}
	switch tool {
	case ToolListDataTables:
		tables := VisibleTables(catalog, grant)
		if len(tables) == 0 {
			return zero, false
		}
		payload.Tool, payload.Tables = tool, tables
	case ToolGetTableSchema:
		if !IsValidIdentifier(tableID) {
			return zero, false
		}
		fields := VisibleFields(catalog, grant, tableID)
		relations := VisibleRelations(catalog, grant, tableID)
		if len(fields) == 0 && len(relations) == 0 {
			return zero, false
		}
		payload.Tool, payload.TableID = tool, tableID
		payload.Fields, payload.Relations = fields, relations
	default:
		return zero, false
	}
	canonical, err := json.Marshal(payload)
	if err != nil {
		return zero, false
	}
	return sha256.Sum256(canonical), true
}

// AdmitMetadata performs the one bounded READ COMMITTED admission transaction
// for a metadata tool call in the same global namespace and lock order as
// AdmitExecution: owner user, key generation, source, catalog/grants, policy,
// own audit row, quota singleton, then rolling QPS/concurrency counts and the
// short operation lease insert. No MySQL session is opened; the lease is
// terminalized by the single Finalize transaction.
func (a *PGBeginAdmission) AdmitMetadata(
	ctx context.Context,
	attempt AttemptHandle,
	in MetadataAdmissionInput,
) (LeaseHandle, MetadataAuthority, error) {
	var zero MetadataAuthority
	if a == nil || a.pools == nil {
		return LeaseHandle{}, zero, codeError(CodeCoordinatorUnavailable)
	}
	if !attempt.validFor(a) {
		return LeaseHandle{}, zero, codeError(CodePermissionDenied)
	}
	inv := attempt.inv
	tool := inv.ToolName()
	if tool != ToolListDataTables && tool != ToolGetTableSchema {
		return LeaseHandle{}, zero, codeError(CodeInvalidArguments)
	}
	if in.SourceID == "" || len(in.SourceID) > 128 || containsControl(in.SourceID) {
		return LeaseHandle{}, zero, codeError(CodeInvalidArguments)
	}
	if tool == ToolGetTableSchema {
		if in.TableID == "" || !IsValidIdentifier(in.TableID) {
			return LeaseHandle{}, zero, codeError(CodeInvalidArguments)
		}
	} else if in.TableID != "" {
		return LeaseHandle{}, zero, codeError(CodeInvalidArguments)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	namespace := PGNamespaceDefault
	token, err := randomToken()
	if err != nil {
		return LeaseHandle{}, zero, err
	}
	var lease LeaseHandle
	var authority MetadataAuthority
	err = a.pools.withBusinessTx(ctx, inv.AbsoluteDeadline(), inv.QueryID(),
		func(txCtx context.Context, tx *sql.Tx, _ pgTxTiming) error {
			// 1. owner user FOR UPDATE.
			var active bool
			var deletedAt sql.NullTime
			if err := tx.QueryRowContext(txCtx, `
SELECT is_active, deleted_at FROM users WHERE id = $1 FOR UPDATE`,
				inv.UserID()).Scan(&active, &deletedAt); err != nil {
				return codeError(CodePermissionDenied)
			}
			if !active || deletedAt.Valid {
				return codeError(CodePermissionDenied)
			}

			// 2. key FOR UPDATE: owner, not revoked, not expired, hash.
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
			if !ownerUser.Valid || ownerUser.String != inv.UserID() || revokedAt.Valid ||
				(expiresAt.Valid && !keyNow.Before(expiresAt.Time)) ||
				!keyHashMatches(keyHash, inv.expectedKeyHashCopy()) {
				return codeError(CodePermissionDenied)
			}

			// 3. source FOR SHARE: enabled, live, positive versions.
			src, err := readSourceRowTx(txCtx, tx, in.SourceID, true)
			if err != nil {
				return codeError(CodePermissionDenied)
			}
			if !src.Enabled || src.Tombstone.Valid || src.CatalogVersion < 1 || src.ConfigVersion < 1 {
				return codeError(CodePermissionDenied)
			}

			// 4. catalog rows (FOR SHARE) at the locked source's
			// catalog_version, then grants/field grants FOR SHARE in
			// grant-id/field order, matching the Finalizer revalidation lock
			// sequence; metadata authorization is evaluated against these
			// live rows.
			catalog, lerr := loadCatalogTx(txCtx, tx, in.SourceID, src.CatalogVersion, src.ConfigVersion, true)
			if lerr != nil {
				if code := CodeOf(lerr); code.Valid() && code != CodeInvalidArguments {
					return codeError(code)
				}
				return codeError(CodeSchemaChanged)
			}
			grant, gerr := loadGrantTx(txCtx, tx, inv.UserID(), in.SourceID,
				src.ConfigVersion, src.CatalogVersion)
			if gerr != nil {
				return codeError(CodeCoordinatorUnavailable)
			}

			// 5. policy FOR SHARE: authoritative version and flags. The
			// policy gate is evaluated before visibility so a disabled module
			// or disallowed isolated entry always reports its fixed policy
			// code rather than a grant denial.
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

			// 5b. metadata visibility evaluated against the locked live rows.
			visibilityHash, vok := metadataVisibilityHash(tool, in.TableID, catalog, grant)
			if !vok {
				return codeError(CodePermissionDenied)
			}

			// 6. own audit row FOR UPDATE, must still be non-terminal.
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

			// 7. quota singleton FOR UPDATE.
			var quotaVersion int64
			if err := tx.QueryRowContext(txCtx, `
SELECT policy_version FROM business_data_quota_state
WHERE namespace = $1 FOR UPDATE`, namespace).Scan(&quotaVersion); err != nil {
				return codeError(CodeCoordinatorUnavailable)
			}
			if quotaVersion != policyVersion {
				return codeError(CodeCoordinatorUnavailable)
			}

			// 8. PG clock read, then rolling QPS/lease counts in new statements.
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

			// 9. insert consumed QPS timestamp and metadata operation lease.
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
)`, inv.QueryID(), namespace, inv.UserID(), in.SourceID, src.ConfigVersion,
				a.instance, a.boot, token, deadline, expires); err != nil {
				return classifyPGError(err)
			}

			// 10. update audit row to executing with the metadata snapshot.
			tableIDs := "[]"
			if tool == ToolGetTableSchema {
				buf, _ := json.Marshal([]string{in.TableID})
				tableIDs = string(buf)
			}
			if _, err := tx.ExecContext(txCtx, `
UPDATE business_data_query_logs SET
  status = 'executing', phase = 'executing',
  source_id = $2, table_ids = $3::jsonb,
  schema_version = $4, catalog_version = $5, source_version = $6,
  grant_version = $7, policy_version = $8,
  heartbeat_at = clock_timestamp()
WHERE query_id = $1`,
				inv.QueryID(), in.SourceID, tableIDs, src.CatalogVersion,
				src.CatalogVersion, src.ConfigVersion, grant.GrantVersion, policyVersion); err != nil {
				return classifyPGError(err)
			}
			lease = LeaseHandle{
				queryID: inv.QueryID(), instance: a.instance, boot: a.boot,
				token: token, revision: 1, generated: true, deadline: deadline,
			}
			authority = MetadataAuthority{
				Snapshot: AuthoritySnapshot{
					UserID: inv.UserID(), SourceID: in.SourceID,
					CatalogVersion: src.CatalogVersion, SourceVersion: src.ConfigVersion,
					GrantVersion: grant.GrantVersion,
				},
				Catalog:        catalog,
				Grant:          grant,
				VisibilityHash: visibilityHash,
			}
			return nil
		})
	if err != nil {
		return LeaseHandle{}, zero, err
	}
	return lease, authority, nil
}

// revalidateMetadataAuthority is called inside the Finalize transaction for
// metadata candidates. It re-locks the source and checks that the same
// visibility conditions still hold for the current catalog/grants at the same
// versions, using the same Visible* helpers as admission/response building.
func revalidateMetadataAuthority(
	ctx context.Context,
	tx *sql.Tx,
	inv *VerifiedInvocation,
	cand FinalizationCandidate,
) (bool, error) {
	src := cand.Snapshot
	if src.SourceID == "" || src.CatalogVersion < 1 || src.SourceVersion < 1 {
		return true, nil
	}
	row, err := readSourceRowTx(ctx, tx, src.SourceID, true)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return true, nil
		}
		return false, classifyPGError(err)
	}
	if !row.Enabled || row.Tombstone.Valid ||
		row.CatalogVersion != src.CatalogVersion || row.ConfigVersion != src.SourceVersion {
		return true, nil
	}
	catalog, lerr := loadCatalogTx(ctx, tx, src.SourceID, row.CatalogVersion, row.ConfigVersion, true)
	if lerr != nil {
		return true, nil
	}
	grant, gerr := loadGrantTx(ctx, tx, inv.UserID(), src.SourceID, row.ConfigVersion, row.CatalogVersion)
	if gerr != nil {
		return false, gerr
	}
	if grant.GrantVersion != cand.Snapshot.GrantVersion {
		return true, nil
	}
	currentHash, ok := metadataVisibilityHash(inv.ToolName(), cand.TableID, catalog, grant)
	if !ok {
		return true, nil
	}
	var zero [32]byte
	if subtle.ConstantTimeCompare(cand.MetadataHash[:], zero[:]) == 1 ||
		subtle.ConstantTimeCompare(currentHash[:], cand.MetadataHash[:]) != 1 {
		return true, nil
	}
	return false, nil
}
