//go:build prb_manifest_postgres

package repository

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"os"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/testutil/prbmanifest"
	_ "github.com/jackc/pgx/v5/stdlib"
)

// An opt-in resource gate, not a substitute for the differential/HTTP gates.
// Missing or unsafe configuration is a hard failure, never a successful skip.
func TestPRBManifestPostgresResourceContract(t *testing.T) {
	dsn := os.Getenv(prbmanifest.PostgresDSNEnv)
	if err := prbmanifest.ValidateDSN(dsn); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal("isolated PostgreSQL driver could not open")
	}
	defer db.Close()
	db.SetMaxOpenConns(3)
	db.SetMaxIdleConns(2)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		t.Fatal("isolated PostgreSQL is unavailable")
	}
	one, err := db.Conn(ctx)
	if err != nil {
		t.Fatal("first isolated connection unavailable")
	}
	defer one.Close()
	two, err := db.Conn(ctx)
	if err != nil {
		t.Fatal("second isolated connection unavailable")
	}
	defer two.Close()
	var first, second, version int
	if one.QueryRowContext(ctx, "SELECT pg_backend_pid(),current_setting('server_version_num')::int").Scan(&first, &version) != nil || two.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&second) != nil {
		t.Fatal("isolated PostgreSQL resource probe failed")
	}
	if first == second || version < 170000 || version >= 180000 {
		t.Fatal("PR-B requires two simultaneous connections to PostgreSQL 17")
	}
	var random [12]byte
	if _, err := rand.Read(random[:]); err != nil {
		t.Fatal("schema entropy unavailable")
	}
	schema := "prb_manifest_" + hex.EncodeToString(random[:])
	if _, err := one.ExecContext(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal("fixture role requires CREATE schema in its isolated test database")
	}
	defer func() {
		cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		if _, err := one.ExecContext(cleanup, "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Error("owned isolated fixture schema cleanup failed")
		}
	}()
	tx, err := two.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		t.Fatal("read-only repeatable-read transaction unavailable")
	}
	defer tx.Rollback()
	var isolation, readonly string
	if tx.QueryRowContext(ctx, "SELECT current_setting('transaction_isolation'),current_setting('transaction_read_only')").Scan(&isolation, &readonly) != nil || isolation != "repeatable read" || readonly != "on" {
		t.Fatal("isolated transaction contract failed")
	}
}
