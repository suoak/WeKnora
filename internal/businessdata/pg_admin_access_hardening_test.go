package businessdata

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestAdminAccessGrantAggregateRequiresExplicitProject(t *testing.T) {
	for _, op := range []string{AggCount, AggMin, AggMax} {
		for _, project := range []bool{false, true} {
			change := testAccessChange()
			change.Grant.Fields[0].Aggregate = []string{op}
			change.Grant.Fields[0].Project = project
			_, err := validateAccessChange(change)
			wantDenied := op != AggCount && !project
			if wantDenied != (CodeOf(err) == CodeInvalidArguments) {
				t.Fatalf("op=%s project=%v code=%s", op, project, CodeOf(err))
			}
			if change.Grant.Fields[0].Project != project {
				t.Fatal("validation implicitly widened project permission")
			}
		}
	}
}

// Exercise the real Put transaction without a database connection. Denial must
// happen before any grant write; successful revocation must still require its
// audit insert and roll back when that insert fails.
func TestAdminAccessGrantInactiveSubjectAndAtomicRevoke(t *testing.T) {
	for _, guarded := range []bool{false, true} {
		for _, tc := range []struct {
			name                         string
			active, deleted, deny, fault bool
			want                         Code
		}{
			{"inactive_allow", false, false, false, false, CodePermissionDenied},
			{"deleted_allow", true, true, false, false, CodePermissionDenied},
			{"active_allow", true, false, false, false, ""},
			{"inactive_revoke", false, false, true, false, ""},
			{"deleted_revoke", false, true, true, false, ""},
			{"revoke_audit_failure", false, false, true, true, CodeAuditUnavailable},
		} {
			if guarded && !tc.deny {
				continue
			}
			t.Run(tc.name+map[bool]string{false: "/generic", true: "/unbound-runtime"}[guarded], func(t *testing.T) {
				db, mock, err := sqlmock.New()
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = db.Close() }()
				pools := &PGPools{business: db, bizSlots: make(chan struct{}, 4), now: time.Now}
				if guarded {
					pools.sourceBoundary = &sourceBoundary{}
				}
				change := testAccessChange()
				change.ExpectedVersion = 0
				if tc.deny {
					change.Grant.Denied = true
					change.Grant.Actions = AccessGrantActions{}
					change.Grant.Fields = nil
				}
				mock.ExpectBegin()
				mock.ExpectExec("SET LOCAL lock_timeout").WillReturnResult(sqlmock.NewResult(0, 0))
				mock.ExpectExec("SET LOCAL statement_timeout").WillReturnResult(sqlmock.NewResult(0, 0))
				mock.ExpectQuery("SELECT is_active, is_system_admin, deleted_at FROM users").
					WithArgs("synthetic-actor").
					WillReturnRows(sqlmock.NewRows([]string{"active", "admin", "deleted"}).AddRow(true, true, nil))
				var deleted any
				if tc.deleted {
					deleted = time.Now()
				}
				mock.ExpectQuery("SELECT is_active, is_system_admin, deleted_at FROM users").
					WithArgs(change.Grant.Scope.UserID).
					WillReturnRows(sqlmock.NewRows([]string{"active", "admin", "deleted"}).
						AddRow(tc.active, false, deleted))
				mock.ExpectExec("SELECT pg_advisory_xact_lock").WillReturnResult(sqlmock.NewResult(0, 0))
				mock.ExpectQuery("SELECT actor,action,target,redacted_after::text").
					WillReturnRows(sqlmock.NewRows([]string{"actor", "action", "target", "after"}))
				if tc.want == CodePermissionDenied {
					mock.ExpectRollback()
				} else {
					mock.ExpectQuery("SELECT source_id, enabled, tombstone_at").WillReturnRows(sqlmock.NewRows(
						[]string{
							"id", "enabled", "tombstone", "host", "port", "database", "tls",
							"config", "catalog", "key", "key_version", "uuid",
						}).
						AddRow(change.Grant.Scope.SourceID, true, nil, "127.0.0.1", 3306,
							"synthetic_test", "false", 1, 1, "key", 1, "synthetic-server"))
					mock.ExpectQuery("SELECT semantics_state FROM business_data_tables").
						WillReturnRows(sqlmock.NewRows([]string{"state"}).AddRow("verified"))
					mock.ExpectQuery("SELECT grant_id::text,version,actions::text,row_policy_id::text").
						WillReturnRows(sqlmock.NewRows([]string{
							"id", "version", "actions", "policy", "before", "expires", "revoked",
						}))
					mock.ExpectExec("INSERT INTO business_data_grants").WillReturnResult(sqlmock.NewResult(0, 1))
					mock.ExpectExec("DELETE FROM business_data_field_grants").WillReturnResult(sqlmock.NewResult(0, 1))
					if !tc.deny {
						mock.ExpectExec("INSERT INTO business_data_field_grants").
							WillReturnResult(sqlmock.NewResult(0, 1))
					}
					if tc.fault {
						mock.ExpectExec("INSERT INTO business_data_admin_audits").
							WillReturnError(errors.New("synthetic audit fault"))
						mock.ExpectRollback()
					} else {
						mock.ExpectExec("INSERT INTO business_data_admin_audits").
							WillReturnResult(sqlmock.NewResult(0, 1))
						mock.ExpectCommit()
					}
				}
				result, err := NewPGAdminAccess(pools).Put(context.Background(),
					AccessAdminPrincipal{UserID: "synthetic-actor", Kind: "jwt"}, change)
				if CodeOf(err) != tc.want {
					t.Fatalf("code=%s want=%s", CodeOf(err), tc.want)
				}
				if err == nil && (result.Version != 1 || result.Denied != tc.deny || result.SubjectLiveSystemAdmin) {
					t.Fatal("unexpected receipt or implicit subject role elevation")
				}
				if err := mock.ExpectationsWereMet(); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}
