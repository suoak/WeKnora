package businessdata

import (
	"context"
	"database/sql"
	"regexp"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestBusinessDataSystemAdminOwnerFreshAndLocked(t *testing.T) {
	for _, exclusive := range []bool{false, true} {
		name := "shared"
		mode := "SHARE"
		if exclusive {
			name, mode = "exclusive", "UPDATE"
		}
		t.Run(name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = db.Close() }()
			mock.ExpectBegin()
			tx, err := db.BeginTx(context.Background(), &sql.TxOptions{Isolation: sql.LevelReadCommitted})
			if err != nil {
				t.Fatal(err)
			}
			query := regexp.QuoteMeta(
				"SELECT is_active, is_system_admin, deleted_at FROM users WHERE id = $1 FOR " + mode)
			for _, admin := range []bool{true, false} {
				mock.ExpectQuery(query).WithArgs("verified-owner").WillReturnRows(
					sqlmock.NewRows([]string{"is_active", "is_system_admin", "deleted_at"}).AddRow(true, admin, nil))
				owner, err := lockBusinessOwner(context.Background(), tx, "verified-owner", exclusive)
				if err != nil || owner.allowed() != admin {
					t.Fatalf("fresh role=%v err=%v", owner.allowed(), err)
				}
			}
			mock.ExpectRollback()
			if err := tx.Rollback(); err != nil {
				t.Fatal(err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestBusinessDataSystemAdminOwnerFailClosed(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		active, admin, deleted bool
	}{
		{"ordinary", true, false, false},
		{"inactive_admin", false, true, false},
		{"deleted_admin", true, true, true},
		{"inactive_ordinary", false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = db.Close() }()
			mock.ExpectBegin()
			tx, err := db.Begin()
			if err != nil {
				t.Fatal(err)
			}
			var deleted any
			if tc.deleted {
				deleted = time.Now().UTC()
			}
			mock.ExpectQuery("SELECT is_active, is_system_admin, deleted_at FROM users").
				WithArgs("owner").WillReturnRows(sqlmock.NewRows(
				[]string{"is_active", "is_system_admin", "deleted_at"}).
				AddRow(tc.active, tc.admin, deleted))
			owner, err := lockBusinessOwner(context.Background(), tx, "owner", false)
			if err != nil || owner.allowed() {
				t.Fatalf("denied owner allowed=%v err=%v", owner.allowed(), err)
			}
			mock.ExpectRollback()
			if err := tx.Rollback(); err != nil {
				t.Fatal(err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestBusinessDataSystemAdminOwnerMissingOrUnknownRole(t *testing.T) {
	for _, missing := range []bool{false, true} {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		mock.ExpectBegin()
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		rows := sqlmock.NewRows([]string{"is_active", "is_system_admin", "deleted_at"})
		if !missing {
			rows.AddRow(true, nil, nil)
		}
		mock.ExpectQuery("SELECT is_active, is_system_admin, deleted_at FROM users").
			WithArgs("owner").WillReturnRows(rows)
		owner, err := lockBusinessOwner(context.Background(), tx, "owner", false)
		if err == nil || owner.allowed() {
			t.Fatalf("unknown owner role accepted: missing=%v", missing)
		}
		mock.ExpectRollback()
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
		_ = db.Close()
	}
}
