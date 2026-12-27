package businessdata

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"time"

	"github.com/google/uuid"
)

// AdminVersionConflict is a fixed management error, separate from tool errors.
type AdminVersionConflict struct{ CurrentVersion int64 }

// Error returns a fixed management code without actor or request details.
func (*AdminVersionConflict) Error() string { return "VERSION_CONFLICT" }

// AdminPolicySnapshot contains no source endpoint or credential material.
type AdminPolicySnapshot struct {
	Policy         Policy `json:"policy"`
	CurrentVersion int64  `json:"current_version"`
}

// AdminPolicyChange uses an explicit operation identifier for uncertain commits.
// It is a complete validated policy replacement, not a partial defaulting patch.
type AdminPolicyChange struct {
	OperationID     string `json:"operation_id"`
	ExpectedVersion int64  `json:"expected_version"`
	Policy          Policy `json:"policy"`
}

// DecodeAdminPolicyChange rejects duplicate/unknown fields, nulls and partial
// policy replacements before any database transaction or audit operation.
func DecodeAdminPolicyChange(raw []byte) (AdminPolicyChange, error) {
	var change AdminPolicyChange
	root, err := parseStrictJSON(raw)
	if err != nil || root.kind != kindObject || len(root.obj) != 3 {
		return change, codeError(CodeInvalidArguments)
	}
	for _, member := range root.obj {
		if member.Value.kind == kindNull {
			return change, codeError(CodeInvalidArguments)
		}
		if member.Key == "policy" {
			if member.Value.kind != kindObject || len(member.Value.obj) != 13 {
				return change, codeError(CodeInvalidArguments)
			}
			for _, field := range member.Value.obj {
				if field.Value.kind == kindNull {
					return change, codeError(CodeInvalidArguments)
				}
			}
		}
	}
	if err := decodeStrictObject(raw, &change); err != nil {
		return AdminPolicyChange{}, codeError(CodeInvalidArguments)
	}
	if _, err := validateAdminPolicyChange(change); err != nil {
		return AdminPolicyChange{}, err
	}
	return change, nil
}

// PGAdminPolicy provides short control-plane operations only. It opens no
// MySQL connection, enables no source, creates no grant, and starts no worker.
// HTTP callers must additionally require owner JWT SystemAdmin and deny API keys.
type PGAdminPolicy struct{ pools *PGPools }

// NewPGAdminPolicy reuses the bounded dedicated business pool; it performs no IO.
func NewPGAdminPolicy(pools *PGPools) *PGAdminPolicy { return &PGAdminPolicy{pools: pools} }

func lockBusinessAdmin(ctx context.Context, tx *sql.Tx, actor string) error {
	if actor == "" || len(actor) > 36 || containsControl(actor) {
		return codeError(CodePermissionDenied)
	}
	var active, admin bool
	var deleted sql.NullTime
	err := tx.QueryRowContext(ctx, `SELECT is_active, is_system_admin, deleted_at
FROM users WHERE id=$1 FOR UPDATE`, actor).Scan(&active, &admin, &deleted)
	if err != nil || !active || !admin || deleted.Valid {
		return codeError(CodePermissionDenied)
	}
	return nil
}

func readAdminPolicy(ctx context.Context, tx *sql.Tx, lock bool) (AdminPolicySnapshot, error) {
	query := `SELECT version, (to_jsonb(p)-'namespace'-'actor'-'updated_at'-'version')::text
FROM business_data_policy p WHERE namespace=$1`
	if lock {
		query += " FOR UPDATE"
	}
	var version int64
	var raw string
	if err := tx.QueryRowContext(ctx, query, PGNamespaceDefault).Scan(&version, &raw); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return AdminPolicySnapshot{Policy: DefaultPolicy()}, nil
		}
		return AdminPolicySnapshot{}, codeError(CodeCoordinatorUnavailable)
	}
	p, err := ValidatePolicyJSON([]byte(raw))
	if err != nil || version < 1 {
		return AdminPolicySnapshot{}, codeError(CodeCoordinatorUnavailable)
	}
	return AdminPolicySnapshot{Policy: p, CurrentVersion: version}, nil
}

// Get returns defaults with version zero when no policy has been installed.
// Reads never seed policy/quota state or enable the module.
func (a *PGAdminPolicy) Get(ctx context.Context, actor string) (AdminPolicySnapshot, error) {
	var result AdminPolicySnapshot
	if a == nil || a.pools == nil {
		return result, codeError(CodeCoordinatorUnavailable)
	}
	err := a.pools.withBusinessTx(ctx, time.Now().Add(PGTxBudgetCap), "",
		func(txCtx context.Context, tx *sql.Tx, _ pgTxTiming) error {
			if err := lockBusinessAdmin(txCtx, tx, actor); err != nil {
				return err
			}
			var err error
			result, err = readAdminPolicy(txCtx, tx, false)
			return err
		})
	if err != nil {
		return AdminPolicySnapshot{}, err
	}
	return result, nil
}

type adminPolicyReceipt struct {
	AdminPolicySnapshot
	RequestHash string `json:"request_hash"`
}

func validateAdminPolicyChange(change AdminPolicyChange) (string, error) {
	id, err := uuid.Parse(change.OperationID)
	if err != nil || id == uuid.Nil || id.String() != change.OperationID ||
		change.ExpectedVersion < 0 || change.ExpectedVersion == math.MaxInt64 || ValidatePolicy(change.Policy) != nil {
		return "", codeError(CodeInvalidArguments)
	}
	// These limits currently have no live per-policy consumer. Never
	// acknowledge a tightened limit that execution/encoding would ignore.
	if change.Policy.MaxOpenConnections != DefaultMaxOpenConnections ||
		change.Policy.MaxIdleConnections != DefaultMaxIdleConnections ||
		change.Policy.MaxRows != DefaultMaxRows || change.Policy.MaxResultBytes != DefaultMaxResultBytes ||
		change.Policy.QueryTimeoutSeconds != DefaultQueryTimeoutSeconds {
		return "", codeError(CodeBusinessDataUnsupported)
	}
	raw, err := json.Marshal(struct {
		Version int64  `json:"expected_version"`
		Policy  Policy `json:"policy"`
	}{change.ExpectedVersion, change.Policy})
	if err != nil {
		return "", codeError(CodeInvalidArguments)
	}
	hash := sha256.Sum256(raw)
	return hex.EncodeToString(hash[:]), nil
}

// Put atomically replaces policy, synchronizes its quota version and appends the
// management audit. The same operation can recover its original receipt after an
// uncertain commit; a reused operation with a different actor/payload is refused.
func (a *PGAdminPolicy) Put(ctx context.Context, actor string, change AdminPolicyChange) (AdminPolicySnapshot, error) {
	var result AdminPolicySnapshot
	hash, err := validateAdminPolicyChange(change)
	if err != nil {
		return result, err
	}
	if a == nil || a.pools == nil {
		return result, codeError(CodeCoordinatorUnavailable)
	}
	err = a.pools.withBusinessTx(ctx, time.Now().Add(PGTxBudgetCap), "",
		func(txCtx context.Context, tx *sql.Tx, _ pgTxTiming) error {
			if err := lockBusinessAdmin(txCtx, tx, actor); err != nil {
				return err
			}
			// Serialize first installation as well as replacements, including
			// the no-row case which cannot be protected by FOR UPDATE alone.
			if _, err := tx.ExecContext(txCtx, "SELECT pg_advisory_xact_lock(734051, 7)"); err != nil {
				return codeError(CodeCoordinatorUnavailable)
			}
			var oldActor, action, target, receipt string
			err := tx.QueryRowContext(txCtx, `SELECT actor,action,target,redacted_after::text
FROM business_data_admin_audits WHERE operation_id=$1`, change.OperationID).
				Scan(&oldActor, &action, &target, &receipt)
			if err == nil {
				var saved adminPolicyReceipt
				if oldActor != actor || action != "policy.replace" || target != PGNamespaceDefault ||
					json.Unmarshal([]byte(receipt), &saved) != nil || saved.RequestHash != hash ||
					saved.CurrentVersion < 1 || ValidatePolicy(saved.Policy) != nil {
					return &AdminVersionConflict{}
				}
				result = saved.AdminPolicySnapshot
				return nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return codeError(CodeAuditUnavailable)
			}
			before, err := readAdminPolicy(txCtx, tx, true)
			if err != nil {
				return err
			}
			if change.ExpectedVersion != before.CurrentVersion {
				return &AdminVersionConflict{CurrentVersion: before.CurrentVersion}
			}
			// A missing policy is initialized disabled. Enabling is a separate
			// explicit edit; no source or connection verification is inferred.
			if before.CurrentVersion == 0 && change.Policy.Enabled {
				return codeError(CodeInvalidArguments)
			}
			result = AdminPolicySnapshot{Policy: change.Policy, CurrentVersion: before.CurrentVersion + 1}
			origins, _ := json.Marshal(change.Policy.AllowedOrigins)
			p := change.Policy
			_, err = tx.ExecContext(txCtx, `INSERT INTO business_data_policy
(namespace,version,actor,enabled,allowed_origins,global_qps,max_concurrent_queries,
per_user_max_concurrent_queries,max_result_bytes,max_rows,query_timeout_seconds,
max_open_connections,max_idle_connections,audit_required,retain_days,allow_isolated_access)
VALUES ($1,$2,$3,$4,$5::jsonb,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16)
ON CONFLICT(namespace) DO UPDATE SET version=EXCLUDED.version,actor=EXCLUDED.actor,
enabled=EXCLUDED.enabled,allowed_origins=EXCLUDED.allowed_origins,global_qps=EXCLUDED.global_qps,
max_concurrent_queries=EXCLUDED.max_concurrent_queries,
per_user_max_concurrent_queries=EXCLUDED.per_user_max_concurrent_queries,
max_result_bytes=EXCLUDED.max_result_bytes,max_rows=EXCLUDED.max_rows,
query_timeout_seconds=EXCLUDED.query_timeout_seconds,max_open_connections=EXCLUDED.max_open_connections,
max_idle_connections=EXCLUDED.max_idle_connections,audit_required=EXCLUDED.audit_required,
retain_days=EXCLUDED.retain_days,allow_isolated_access=EXCLUDED.allow_isolated_access,updated_at=clock_timestamp()`,
				PGNamespaceDefault, result.CurrentVersion, actor, p.Enabled, string(origins), p.GlobalQPS,
				p.MaxConcurrentQueries, p.PerUserMaxConcurrentQueries, p.MaxResultBytes, p.MaxRows,
				p.QueryTimeoutSeconds, p.MaxOpenConnections, p.MaxIdleConnections, p.AuditRequired,
				p.RetainDays, p.AllowIsolatedAccess)
			if err != nil {
				return codeError(CodeCoordinatorUnavailable)
			}
			// Same policy→quota lock order as admission; existing leases and
			// rolling starts remain intact when limits are tightened or disabled.
			_, err = tx.ExecContext(txCtx, `INSERT INTO business_data_quota_state(namespace,policy_version)
VALUES ($1,$2) ON CONFLICT(namespace) DO UPDATE SET policy_version=EXCLUDED.policy_version,
updated_at=clock_timestamp()`, PGNamespaceDefault, result.CurrentVersion)
			if err != nil {
				return codeError(CodeCoordinatorUnavailable)
			}
			oldJSON, _ := json.Marshal(before)
			newJSON, _ := json.Marshal(adminPolicyReceipt{AdminPolicySnapshot: result, RequestHash: hash})
			_, err = tx.ExecContext(txCtx, `INSERT INTO business_data_admin_audits
(operation_id,actor,action,target,redacted_before,redacted_after,outcome)
VALUES ($1,$2,'policy.replace',$3,$4::jsonb,$5::jsonb,'success')`,
				change.OperationID, actor, PGNamespaceDefault, string(oldJSON), string(newJSON))
			if err != nil {
				return codeError(CodeAuditUnavailable)
			}
			return nil
		})
	if err != nil {
		return AdminPolicySnapshot{}, err
	}
	return result, nil
}
