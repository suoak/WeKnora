package pgfixtureguard

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

const syntheticDSN = "postgres://postgres:synthetic-only@127.0.0.1:5432/synthetic_business_data_test?sslmode=disable"

func TestPhase1FixtureGuardRefusesUnsafeTargetsBeforeConnection(t *testing.T) {
	for name, dsn := range map[string]string{
		"production_database": strings.Replace(syntheticDSN, Database, "knowhub", 1),
		"other_test_database": strings.Replace(syntheticDSN, Database, "operator_test", 1),
		"remote":              strings.Replace(syntheticDSN, "127.0.0.1", "172.30.232.42", 1),
		"dns":                 strings.Replace(syntheticDSN, "127.0.0.1", "localhost", 1),
		"socket":              "host=/tmp dbname=synthetic_business_data_test user=postgres",
		"wrong_port":          strings.Replace(syntheticDSN, ":5432", ":5433", 1),
		"missing_port":        strings.Replace(syntheticDSN, ":5432", "", 1),
		"wrong_login":         strings.Replace(syntheticDSN, "postgres:synthetic-only@", "operator:synthetic-only@", 1),
		"missing_password":    strings.Replace(syntheticDSN, ":synthetic-only@", "@", 1),
		"options_override":    syntheticDSN + "&options=-csearch_path%3Dpublic",
		"host_override":       syntheticDSN + "&host=172.30.232.42",
		"service_override":    syntheticDSN + "&service=operator",
		"repeated_ssl":        syntheticDSN + "&sslmode=disable",
	} {
		t.Run(name, func(t *testing.T) {
			cfg, err := Parse(dsn, "1", nil)
			if cfg != nil || !errors.Is(err, ErrUnsafe) {
				t.Fatal("unsafe fixture target accepted")
			}
		})
	}
	if cfg, err := Parse(syntheticDSN, "", nil); cfg != nil || !errors.Is(err, ErrUnsafe) {
		t.Fatal("DSN alone must never opt into fixture mutation")
	}
	for _, name := range OperatorVariables {
		cfg, err := Parse(syntheticDSN, "1", map[string]string{name: "conflicting-config"})
		if cfg != nil || !errors.Is(err, ErrUnsafe) {
			t.Fatalf("operator override %s accepted", name)
		}
	}
	for _, dsn := range []string{syntheticDSN, strings.Replace(syntheticDSN, "127.0.0.1", "[::1]", 1)} {
		cfg, err := Parse(dsn, "1", nil)
		if err != nil || cfg == nil || cfg.Database != Database {
			t.Fatal("controlled fixture refused")
		}
	}
}

func TestPhase1FixtureGuardVerifiesDatabaseAndAuthenticatedLogin(t *testing.T) {
	for _, tc := range []struct {
		name, database, user, session string
		tcp                           bool
		allowed                       bool
	}{
		{"expected", Database, "postgres", "postgres", true, true},
		{"server_wrong_database", "knowhub", "postgres", "postgres", true, false},
		{"server_wrong_user", Database, "operator", "operator", true, false},
		{"set_role", Database, "postgres", "operator", true, false},
		{"unix_socket", Database, "postgres", "postgres", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = db.Close() }()
			mock.ExpectQuery("SELECT current_database").WillReturnRows(sqlmock.NewRows(
				[]string{"database", "user", "session", "tcp"}).AddRow(tc.database, tc.user, tc.session, tc.tcp))
			err = VerifyConnection(context.Background(), db)
			if tc.allowed && err != nil || !tc.allowed && !errors.Is(err, ErrUnsafe) {
				t.Fatal("identity guard mismatch")
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
