package database

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestKnowledgeIngestionHistoricalMigrationPreservesOriginalRows(t *testing.T) {
	for _, dialect := range []string{"sqlite", "versioned"} {
		t.Run(dialect, func(t *testing.T) {
			var db *sql.DB
			if dialect == "sqlite" {
				var err error
				db, err = sql.Open("sqlite3", filepath.Join(t.TempDir(), "history.db"))
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, db.Close()) })
			} else {
				if os.Getenv("WEKNORA_MIGRATION_TEST_POSTGRES_DSN") == "" {
					t.Skip("isolated PostgreSQL DSN not configured")
				}
				db, _ = actorWidthPostgresFixture(t, false)
			}
			_, err := db.Exec(`CREATE TABLE knowledges(id TEXT PRIMARY KEY,metadata TEXT,body TEXT,proof TEXT);
 INSERT INTO knowledges VALUES('old','original metadata','original body','original proof')`)
			require.NoError(t, err)
			columnsBefore, err := db.Query(`SELECT * FROM knowledges LIMIT 0`)
			require.NoError(t, err)
			originalColumns, err := columnsBefore.Columns()
			require.NoError(t, err)
			require.NoError(t, columnsBefore.Close())
			for _, direction := range []string{"up", "down", "up"} {
				body, err := os.ReadFile(filepath.Join(sqliteRepoRoot(t), "migrations", dialect,
					"003066_knowledge_historical_attribution."+direction+".sql"))
				require.NoError(t, err)
				_, err = db.Exec(string(body))
				require.NoError(t, err)
				rows, err := db.Query(`SELECT * FROM knowledges`)
				require.NoError(t, err)
				columns, err := rows.Columns()
				require.NoError(t, err)
				require.Equal(t, originalColumns, columns, "publication hashes include every column")
				require.True(t, rows.Next())
				var id, metadata, content, proof string
				require.NoError(t, rows.Scan(&id, &metadata, &content, &proof))
				require.Equal(t, []string{"old", "original metadata", "original body", "original proof"},
					[]string{id, metadata, content, proof})
				require.NoError(t, rows.Close())
			}
		})
	}
}
