package service

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// failureTerminalBackends runs the same failure-terminal contract against
// SQLite locally and a disposable PostgreSQL schema when the CI DSN is set.
func failureTerminalBackends(t *testing.T, fn func(*testing.T, *gorm.DB)) {
	t.Helper()
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			var db *gorm.DB
			var err error
			cfg := &gorm.Config{DisableForeignKeyConstraintWhenMigrating: true}
			if backend == "sqlite" {
				dsn := filepath.Join(t.TempDir(), "failure-terminal.db") + "?_busy_timeout=5000"
				db, err = gorm.Open(sqlite.Open(dsn), cfg)
			} else {
				dsn := os.Getenv("WEKNORA_REPOSITORY_TEST_POSTGRES_DSN")
				if dsn == "" {
					t.Skip("set WEKNORA_REPOSITORY_TEST_POSTGRES_DSN for PostgreSQL failure terminal tests")
				}
				adminDB, openErr := gorm.Open(postgres.Open(dsn), cfg)
				require.NoError(t, openErr)
				adminSQL, openErr := adminDB.DB()
				require.NoError(t, openErr)
				schema := "failure_terminal_" + strings.ReplaceAll(uuid.NewString(), "-", "")
				require.NoError(t, adminDB.Exec("CREATE SCHEMA "+schema).Error)
				t.Cleanup(func() {
					require.NoError(t, adminDB.Exec("DROP SCHEMA "+schema+" CASCADE").Error)
					require.NoError(t, adminSQL.Close())
				})
				separator := " "
				if strings.Contains(dsn, "://") {
					separator = "?"
					if strings.Contains(dsn, "?") {
						separator = "&"
					}
				}
				db, err = gorm.Open(postgres.Open(dsn+separator+"search_path="+schema), cfg)
			}
			require.NoError(t, err)
			sqlDB, err := db.DB()
			require.NoError(t, err)
			sqlDB.SetMaxOpenConns(4)
			t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
			fn(t, db)
		})
	}
}
