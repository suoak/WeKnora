package businessdata

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

func reviewPools(t *testing.T) (*PGPools, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		mock.ExpectClose()
		if err := db.Close(); err != nil {
			t.Errorf("close mock database: %v", err)
		}
	})
	return &PGPools{business: db, maintenance: db, bizSlots: make(chan struct{}, 4), now: time.Now}, mock
}

func reviewTx(mock sqlmock.Sqlmock) {
	mock.ExpectBegin()
	mock.ExpectExec("SET LOCAL lock_timeout").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec("SET LOCAL statement_timeout").WillReturnResult(sqlmock.NewResult(0, 0))
}

func reviewSource(mock sqlmock.Sqlmock, row pgSourceRow) {
	mock.ExpectQuery("SELECT source_id, enabled, tombstone_at").
		WithArgs(row.SourceID).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "enabled", "tombstone",
			"host", "port", "database", "tls", "config", "catalog",
			"key", "version", "uuid",
		}).AddRow(row.SourceID, row.Enabled,
			row.Tombstone, row.Host, row.Port, row.Database, row.TLSMode,
			row.ConfigVersion, row.CatalogVersion, row.CredentialKeyID,
			row.CredentialVersion, row.ServerUUID))
}

func TestTrustedSourceScopeDirectResolverBindingAndDrift(t *testing.T) {
	for _, name := range []string{
		"approved", "host", "port", "database",
		"tls", "config", "catalog", "key", "credential", "uuid",
	} {
		t.Run(name, func(t *testing.T) {
			scope, row, _ := syntheticSourceScope(t)
			pools, mock := reviewPools(t)
			pools.sourceBoundary = &sourceBoundary{scope: scope}
			control, err := NewPGBeginAdmission(pools, "synthetic", nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			resolver, err := NewAESGCMCredentialResolver(NewPGSourceConfigs(control), testCredentialKey())
			if err != nil {
				t.Fatal(err)
			}
			envelope, err := resolver.SealCredential(
				row.SourceID,
				row.CredentialKeyID,
				1,
				"synthetic-user",
				"synthetic-password",
			)
			if err != nil {
				t.Fatal(err)
			}
			switch name {
			case "host":
				row.Host = "other.invalid"
			case "port":
				row.Port++
			case "database":
				row.Database = "other_synthetic"
			case "tls":
				row.TLSMode = "true"
			case "config":
				row.ConfigVersion++
			case "catalog":
				row.CatalogVersion++
			case "key":
				row.CredentialKeyID = "other-key"
			case "credential":
				row.CredentialVersion++
			case "uuid":
				row.ServerUUID = "other-synthetic-server"
			}
			reviewTx(mock)
			reviewSource(mock, row)
			if name == "approved" {
				mock.ExpectQuery("SELECT enabled, tombstone_at, config_version, catalog_version").
					WillReturnRows(sqlmock.NewRows([]string{
						"enabled",
						"tombstone", "config", "catalog", "key", "version",
						"cipher",
					}).AddRow(true, nil, 1, 1, row.CredentialKeyID,
						1, envelope))
				mock.ExpectCommit()
			} else {
				mock.ExpectRollback()
			}
			material, err := resolver.ResolveCredential(
				context.Background(),
				scope.binding.SourceID,
				scope.binding.CredentialKeyID,
				1,
			)
			if name == "approved" {
				if err != nil || material.Username != "synthetic-user" || material.Generation != 1 {
					t.Fatal("approved resolver failed")
				}
			} else if CodeOf(err) != CodeSourceUnavailable || material.Username != "" || material.Password != "" {
				t.Fatal("drift returned credential material")
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestTrustedSourceScopeServerUUIDBindingAndDrift(t *testing.T) {
	for _, name := range []string{"approved", "drift", "disabled", "tombstone"} {
		t.Run(name, func(t *testing.T) {
			drift := name == "drift"
			scope, row, _ := syntheticSourceScope(t)
			pools, mock := reviewPools(t)
			pools.sourceBoundary = &sourceBoundary{scope: scope}
			if drift {
				row.ServerUUID = "other-synthetic-server"
			}
			if name == "disabled" {
				row.Enabled = false
			}
			if name == "tombstone" {
				row.Tombstone = sql.NullTime{Time: time.Now(), Valid: true}
			}
			reviewTx(mock)
			reviewSource(mock, row)
			if drift {
				mock.ExpectRollback()
			} else {
				mock.ExpectCommit()
			}
			executor := &PGExecutor{Control: &PGBeginAdmission{pools: pools, now: time.Now}}
			got := executor.serverUUIDFor(context.Background(), row.SourceID)
			if (!drift && got != scope.binding.ServerUUID) || (drift && got != "") {
				t.Fatal("server UUID approval mismatch")
			}
			if name == "disabled" || name == "tombstone" {
				reviewTx(mock)
				reviewSource(mock, row)
				mock.ExpectCommit()
				endpoint, err := NewPGSourceConfigs(executor.Control).ApprovedSource(context.Background(), row.SourceID)
				if CodeOf(err) != CodeSourceUnavailable || endpoint.SourceID != "" {
					t.Fatal("revocation identity read authorized business access")
				}
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
