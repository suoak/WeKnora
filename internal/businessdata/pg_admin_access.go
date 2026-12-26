package businessdata

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"sort"
	"time"

	"github.com/google/uuid"
)

// AccessAdminPrincipal is server-owned attribution from the authenticated JWT
// adapter. API keys are categorically unsupported, including an admin's key.
// This control-plane boundary is not an HTTP authentication mechanism.
type AccessAdminPrincipal struct {
	UserID string
	Kind   string
}

// AccessGrantScope selects one existing-authority user/source/table tuple.
type AccessGrantScope struct {
	UserID   string `json:"user_id"`
	SourceID string `json:"source_id"`
	TableID  string `json:"table_id"`
}

// AccessGrantActions are the existing table actions, never SQL templates.
type AccessGrantActions struct {
	Discover  bool `json:"discover"`
	Schema    bool `json:"schema"`
	Query     bool `json:"query"`
	CountRows bool `json:"count_rows"`
}

// AccessGrantField is a complete replacement of one existing field ACL.
type AccessGrantField struct {
	FieldID   string   `json:"field_id"`
	Discover  bool     `json:"discover"`
	Schema    bool     `json:"schema"`
	Project   bool     `json:"project"`
	Filter    bool     `json:"filter"`
	Order     bool     `json:"order"`
	Group     bool     `json:"group"`
	Join      bool     `json:"join"`
	Aggregate []string `json:"aggregate_ops"`
}

// AccessGrantSpec is the client-configurable subset of an existing grant.
// It contains no role, grant version, row-policy override or effective-access flag.
type AccessGrantSpec struct {
	Scope     AccessGrantScope   `json:"scope"`
	Denied    bool               `json:"denied"`
	Actions   AccessGrantActions `json:"actions"`
	Fields    []AccessGrantField `json:"fields"`
	NotBefore *time.Time         `json:"not_before"`
	ExpiresAt *time.Time         `json:"expires_at"`
}

// AccessGrantSnapshot describes configuration, not an effective-access promise.
// A non-admin subject remains ineligible in phase one even with a stored allow.
// Idempotent replay returns this historical receipt, not fresh authorization.
type AccessGrantSnapshot struct {
	AccessGrantSpec
	Version                int64 `json:"version"`
	SubjectLiveSystemAdmin bool  `json:"subject_live_system_admin"`
	// Existing row-policy references are preserved, never cleared by this API.
	RowPolicyID string `json:"row_policy_id"`
}

// AccessGrantChange replaces one grant with CAS and an audited purpose code.
// Denied revokes that unique tuple and removes all field permissions. A later
// explicit versioned replacement is required to remove the deny. Purpose is
// audit provenance only; it cannot authorize SQL or change phase-one subjects.
type AccessGrantChange struct {
	OperationID     string          `json:"operation_id"`
	ExpectedVersion int64           `json:"expected_version"`
	Purpose         string          `json:"purpose"`
	Grant           AccessGrantSpec `json:"grant"`
}

// AccessGrantConflict is the fixed management CAS/replay-conflict category.
type AccessGrantConflict struct{ CurrentVersion int64 }

// Error returns no storage, source or personnel details.
func (*AccessGrantConflict) Error() string { return "VERSION_CONFLICT" }

// PGAdminAccess configures the existing grant/field/audit tables. It does no IO
// until called, opens no MySQL connection, and never changes a user or source.
type PGAdminAccess struct{ pools *PGPools }

// NewPGAdminAccess reuses the bounded PG control-plane pool without starting work.
func NewPGAdminAccess(pools *PGPools) *PGAdminAccess { return &PGAdminAccess{pools: pools} }

func validateAccessScope(s AccessGrantScope) bool {
	return s.UserID != "" && len(s.UserID) <= 36 && !containsControl(s.UserID) &&
		s.SourceID != "" && len(s.SourceID) <= 128 && !containsControl(s.SourceID) &&
		IsValidIdentifier(s.TableID)
}

func validateAccessChange(change AccessGrantChange) (string, error) {
	id, err := uuid.Parse(change.OperationID)
	g := change.Grant
	if err != nil || id == uuid.Nil || id.String() != change.OperationID ||
		change.ExpectedVersion < 0 || change.ExpectedVersion == math.MaxInt64 ||
		!validateAccessScope(g.Scope) || !IsValidIdentifier(change.Purpose) ||
		len(g.Fields) > 128 {
		return "", codeError(CodeInvalidArguments)
	}
	if g.NotBefore != nil && g.ExpiresAt != nil && !g.NotBefore.Before(*g.ExpiresAt) {
		return "", codeError(CodeInvalidArguments)
	}
	if g.Denied && (g.Actions != (AccessGrantActions{}) || len(g.Fields) != 0) {
		return "", codeError(CodeInvalidArguments)
	}
	seen := map[string]bool{}
	for _, f := range g.Fields {
		if !IsValidIdentifier(f.FieldID) || seen[f.FieldID] || len(f.Aggregate) > 3 {
			return "", codeError(CodeInvalidArguments)
		}
		seen[f.FieldID] = true
		ops := map[string]bool{}
		for _, op := range f.Aggregate {
			if ops[op] || (op != AggCount && op != AggMin && op != AggMax) {
				return "", codeError(CodeInvalidArguments)
			}
			if (op == AggMin || op == AggMax) && !f.Project {
				return "", codeError(CodeInvalidArguments)
			}
			ops[op] = true
		}
	}
	raw, err := json.Marshal(change)
	if err != nil {
		return "", codeError(CodeInvalidArguments)
	}
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:]), nil
}

// DecodeAccessGrantChange rejects unknown/duplicate JSON fields and JSON null
// before a management transaction. The fixed shape avoids silent partial grants.
func DecodeAccessGrantChange(raw []byte) (AccessGrantChange, error) {
	var change AccessGrantChange
	if len(raw) > 64*1024 {
		return change, codeError(CodeInvalidArguments)
	}
	root, err := parseStrictJSON(raw)
	if err != nil || !accessObject(root, "operation_id", "expected_version", "purpose", "grant") {
		return change, codeError(CodeInvalidArguments)
	}
	for _, field := range root.obj {
		if field.Value.kind == kindNull {
			return change, codeError(CodeInvalidArguments)
		}
		if field.Key != "grant" {
			continue
		}
		if !accessObject(field.Value, "scope", "denied", "actions", "fields", "not_before", "expires_at") {
			return change, codeError(CodeInvalidArguments)
		}
		for _, member := range field.Value.obj {
			switch member.Key {
			case "scope":
				if !accessObject(member.Value, "user_id", "source_id", "table_id") {
					return change, codeError(CodeInvalidArguments)
				}
			case "actions":
				if !accessObject(member.Value, "discover", "schema", "query", "count_rows") {
					return change, codeError(CodeInvalidArguments)
				}
			case "fields":
				if member.Value.kind != kindArray && member.Value.kind != kindNull {
					return change, codeError(CodeInvalidArguments)
				}
				for _, entry := range member.Value.arr {
					if !accessObject(entry, "field_id", "discover", "schema", "project", "filter",
						"order", "group", "join", "aggregate_ops") {
						return change, codeError(CodeInvalidArguments)
					}
				}
			}
		}
	}
	if decodeStrictObject(raw, &change) != nil {
		return AccessGrantChange{}, codeError(CodeInvalidArguments)
	}
	if _, err := validateAccessChange(change); err != nil {
		return AccessGrantChange{}, err
	}
	return change, nil
}

func accessObject(node *jsonNode, keys ...string) bool {
	if node == nil || node.kind != kindObject || len(node.obj) != len(keys) {
		return false
	}
	allowed := make(map[string]bool, len(keys))
	for _, key := range keys {
		allowed[key] = true
	}
	for _, member := range node.obj {
		if !allowed[member.Key] {
			return false
		}
	}
	return true
}

func accessAdmin(ctx context.Context, tx *sql.Tx, p AccessAdminPrincipal) error {
	if p.Kind != "jwt" || p.UserID == "" || len(p.UserID) > 36 || containsControl(p.UserID) {
		return codeError(CodePermissionDenied)
	}
	owner, err := lockBusinessOwner(ctx, tx, p.UserID, false)
	if err != nil || !owner.allowed() {
		return codeError(CodePermissionDenied)
	}
	return nil
}

func readAccessGrant(ctx context.Context, tx *sql.Tx, scope AccessGrantScope) (AccessGrantSnapshot, string, error) {
	result := AccessGrantSnapshot{AccessGrantSpec: AccessGrantSpec{
		Scope: scope, Denied: true, Fields: []AccessGrantField{},
	}}
	var grantID, actions string
	var revoked, before, expires sql.NullTime
	var policy sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT grant_id::text,version,actions::text,row_policy_id::text,
not_before,expires_at,revoked_at FROM business_data_grants
WHERE source_id=$1 AND user_id=$2 AND table_id=$3 FOR UPDATE`,
		scope.SourceID, scope.UserID, scope.TableID).
		Scan(&grantID, &result.Version, &actions, &policy, &before, &expires, &revoked)
	if errors.Is(err, sql.ErrNoRows) {
		return result, "", nil
	}
	if err != nil || json.Unmarshal([]byte(actions), &result.Actions) != nil || result.Version < 1 {
		return result, "", codeError(CodeCoordinatorUnavailable)
	}
	result.Denied, result.RowPolicyID = revoked.Valid, policy.String
	if before.Valid {
		v := before.Time
		result.NotBefore = &v
	}
	if expires.Valid {
		v := expires.Time
		result.ExpiresAt = &v
	}
	rows, err := tx.QueryContext(ctx, `SELECT field_id,discover,schema,project,filter,"order","group","join",
aggregate_ops::text FROM business_data_field_grants WHERE grant_id=$1::uuid
ORDER BY field_id LIMIT 129 FOR UPDATE`, grantID)
	if err != nil {
		return result, "", codeError(CodeCoordinatorUnavailable)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var f AccessGrantField
		var ops string
		if err := rows.Scan(&f.FieldID, &f.Discover, &f.Schema, &f.Project, &f.Filter, &f.Order,
			&f.Group, &f.Join, &ops); err != nil || json.Unmarshal([]byte(ops), &f.Aggregate) != nil {
			return result, "", codeError(CodeCoordinatorUnavailable)
		}
		result.Fields = append(result.Fields, f)
	}
	if rows.Err() != nil || len(result.Fields) > 128 {
		return result, "", codeError(CodeCoordinatorUnavailable)
	}
	return result, grantID, nil
}

// Get reads exactly one scope after a fresh live JWT administrator check. It
// never returns effective access or implicitly grants platform roles.
func (a *PGAdminAccess) Get(
	ctx context.Context, actor AccessAdminPrincipal, scope AccessGrantScope,
) (AccessGrantSnapshot, error) {
	var result AccessGrantSnapshot
	if !validateAccessScope(scope) {
		return result, codeError(CodeInvalidArguments)
	}
	if a == nil || a.pools == nil {
		return result, codeError(CodeCoordinatorUnavailable)
	}
	err := a.pools.withBusinessTx(ctx, time.Now().Add(PGTxBudgetCap), "",
		func(txCtx context.Context, tx *sql.Tx, _ pgTxTiming) error {
			if err := accessAdmin(txCtx, tx, actor); err != nil {
				return err
			}
			owner, err := lockBusinessOwner(txCtx, tx, scope.UserID, false)
			if err != nil {
				return codeError(CodePermissionDenied)
			}
			if _, err := readSourceRowTx(managementSourceContext(txCtx), tx, scope.SourceID, true); err != nil {
				return codeError(CodePermissionDenied)
			}
			result, _, err = readAccessGrant(txCtx, tx, scope)
			result.SubjectLiveSystemAdmin = owner.allowed()
			return err
		})
	if err != nil {
		return AccessGrantSnapshot{}, err
	}
	return result, nil
}

type accessGrantReceipt struct {
	Snapshot AccessGrantSnapshot `json:"snapshot"`
	Hash     string              `json:"request_hash"`
	Purpose  string              `json:"purpose"`
}

// Put commits CAS, complete field replacement and redacted management audit in
// one bounded transaction. Revoked tuples are the explicit deny representation;
// their UNIQUE(source,user,table) constraint prevents a parallel allow bypass.
// Runtime still ANDs live SystemAdmin with this existing grant, never its actor.
func (a *PGAdminAccess) Put(
	ctx context.Context, actor AccessAdminPrincipal, change AccessGrantChange,
) (AccessGrantSnapshot, error) {
	hash, err := validateAccessChange(change)
	if err != nil {
		return AccessGrantSnapshot{}, err
	}
	if a == nil || a.pools == nil {
		return AccessGrantSnapshot{}, codeError(CodeCoordinatorUnavailable)
	}
	var result AccessGrantSnapshot
	err = a.pools.withBusinessTx(ctx, time.Now().Add(PGTxBudgetCap), "",
		func(txCtx context.Context, tx *sql.Tx, _ pgTxTiming) error {
			if err := accessAdmin(txCtx, tx, actor); err != nil {
				return err
			}
			// All users-row locks precede the shared management advisory lock,
			// matching policy.Put (actor FOR UPDATE -> advisory). Otherwise a
			// policy editor holding this target row can form an actual cycle.
			owner, ownerErr := lockBusinessOwner(txCtx, tx, change.Grant.Scope.UserID, false)
			// Shared with the reviewed policy writer: global operation UUIDs and
			// missing-row creation are serialized without a new schema/store.
			if _, err := tx.ExecContext(txCtx, "SELECT pg_advisory_xact_lock(734051, 7)"); err != nil {
				return codeError(CodeCoordinatorUnavailable)
			}
			target := change.Grant.Scope.SourceID + "/" + change.Grant.Scope.UserID + "/" + change.Grant.Scope.TableID
			var savedActor, action, savedTarget, raw string
			err := tx.QueryRowContext(txCtx, `SELECT actor,action,target,redacted_after::text
FROM business_data_admin_audits WHERE operation_id=$1`, change.OperationID).
				Scan(&savedActor, &action, &savedTarget, &raw)
			if err == nil {
				var saved accessGrantReceipt
				if savedActor != actor.UserID || action != "grant.replace" || savedTarget != target ||
					json.Unmarshal([]byte(raw), &saved) != nil || saved.Hash != hash || saved.Snapshot.Version < 1 {
					return &AccessGrantConflict{}
				}
				result = saved.Snapshot
				return nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return codeError(CodeAuditUnavailable)
			}
			// Target owner/source locks precede grant locks, matching execution.
			if ownerErr != nil || (!change.Grant.Denied && (!owner.active || owner.deletedAt.Valid)) {
				return codeError(CodePermissionDenied)
			}
			sourceCtx := txCtx
			if change.Grant.Denied {
				sourceCtx = managementSourceContext(txCtx)
			}
			row, sourceErr := readSourceRowTx(sourceCtx, tx, change.Grant.Scope.SourceID, true)
			if sourceErr != nil {
				return codeError(CodePermissionDenied)
			}
			var state string
			if err := tx.QueryRowContext(txCtx, `SELECT semantics_state FROM business_data_tables
WHERE source_id=$1 AND table_id=$2 FOR SHARE`, change.Grant.Scope.SourceID,
				change.Grant.Scope.TableID).Scan(&state); err != nil || (!change.Grant.Denied && state != "verified") {
				return codeError(CodePermissionDenied)
			}
			if !change.Grant.Denied && boundaryFromContext(txCtx) != nil {
				catalog, err := loadCatalogTx(txCtx, tx, row.SourceID, row.CatalogVersion, row.ConfigVersion, false)
				if err != nil {
					return codeError(CodePermissionDenied)
				}
				var target *Table
				for i := range catalog.Tables {
					if catalog.Tables[i].TableID == change.Grant.Scope.TableID {
						target = &catalog.Tables[i]
						break
					}
				}
				if target == nil {
					return codeError(CodePermissionDenied)
				}
				for _, field := range change.Grant.Fields {
					if _, ok := target.Field(field.FieldID); !ok {
						return codeError(CodePermissionDenied)
					}
				}
			}
			before, id, err := readAccessGrant(txCtx, tx, change.Grant.Scope)
			if err != nil {
				return err
			}
			if before.Version != change.ExpectedVersion {
				return &AccessGrantConflict{CurrentVersion: before.Version}
			}
			result = AccessGrantSnapshot{AccessGrantSpec: change.Grant}
			result.Version, result.RowPolicyID = before.Version+1, before.RowPolicyID
			result.SubjectLiveSystemAdmin = owner.allowed()
			if id == "" {
				id = uuid.NewString()
			}
			if err := writeAccessGrant(txCtx, tx, actor.UserID, id, result); err != nil {
				return err
			}
			oldJSON, _ := json.Marshal(before)
			newJSON, _ := json.Marshal(accessGrantReceipt{Snapshot: result, Hash: hash, Purpose: change.Purpose})
			_, err = tx.ExecContext(txCtx, `INSERT INTO business_data_admin_audits
(operation_id,actor,action,target,redacted_before,redacted_after,outcome)
VALUES ($1,$2,'grant.replace',$3,$4::jsonb,$5::jsonb,'success')`,
				change.OperationID, actor.UserID, target, string(oldJSON), string(newJSON))
			if err != nil {
				return codeError(CodeAuditUnavailable)
			}
			return nil
		})
	if err != nil {
		return AccessGrantSnapshot{}, err
	}
	return result, nil
}

func writeAccessGrant(ctx context.Context, tx *sql.Tx, actor, id string, g AccessGrantSnapshot) error {
	var revoked any
	if g.Denied {
		revoked = time.Now().UTC()
	}
	actions, _ := json.Marshal(g.Actions)
	_, err := tx.ExecContext(ctx, `INSERT INTO business_data_grants
(grant_id,source_id,user_id,table_id,actions,not_before,expires_at,revoked_at,version,actor)
VALUES ($1::uuid,$2,$3,$4,$5::jsonb,$6,$7,$8,$9,$10)
ON CONFLICT(source_id,user_id,table_id) DO UPDATE SET actions=EXCLUDED.actions,
not_before=EXCLUDED.not_before,expires_at=EXCLUDED.expires_at,revoked_at=EXCLUDED.revoked_at,
version=EXCLUDED.version,actor=EXCLUDED.actor,updated_at=clock_timestamp()`,
		id, g.Scope.SourceID, g.Scope.UserID, g.Scope.TableID, string(actions),
		g.NotBefore, g.ExpiresAt, revoked, g.Version, actor)
	if err != nil {
		return codeError(CodeCoordinatorUnavailable)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM business_data_field_grants WHERE grant_id=$1::uuid`, id); err != nil {
		return codeError(CodeCoordinatorUnavailable)
	}
	fields := append([]AccessGrantField(nil), g.Fields...)
	sort.Slice(fields, func(i, j int) bool { return fields[i].FieldID < fields[j].FieldID })
	for _, f := range fields {
		ops := f.Aggregate
		if ops == nil {
			ops = []string{}
		}
		encoded, _ := json.Marshal(ops)
		written, err := tx.ExecContext(ctx, `INSERT INTO business_data_field_grants
(grant_id,source_id,table_id,field_id,discover,schema,project,filter,"order","group","join",aggregate_ops)
SELECT $1::uuid,$2,$3::varchar(64),field_id,$5,$6,$7,$8,$9,$10,$11,$12::jsonb FROM business_data_fields
WHERE source_id=$2 AND table_id=$3::varchar(64) AND field_id=$4`, id, g.Scope.SourceID, g.Scope.TableID,
			f.FieldID, f.Discover, f.Schema, f.Project, f.Filter, f.Order, f.Group, f.Join, string(encoded))
		if err != nil {
			return codeError(CodeCoordinatorUnavailable)
		}
		if n, err := written.RowsAffected(); err != nil || n != 1 {
			return codeError(CodePermissionDenied)
		}
	}
	return nil
}
