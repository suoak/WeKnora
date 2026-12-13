package database

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestKnowledgeIngestionMigrationRoundTrip(t *testing.T) {
	for _, dialect := range []string{"sqlite", "versioned"} {
		t.Run(dialect, func(t *testing.T) {
			var db *sql.DB
			if dialect == "sqlite" {
				var err error
				db, err = sql.Open("sqlite3", filepath.Join(t.TempDir(), "ingestion.db"))
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, db.Close()) })
			} else {
				if os.Getenv("WEKNORA_MIGRATION_TEST_POSTGRES_DSN") == "" {
					t.Skip("isolated PostgreSQL DSN not configured")
				}
				db, _ = actorWidthPostgresFixture(t, false)
			}
			for _, stmt := range []string{
				`CREATE TABLE knowledges(id TEXT PRIMARY KEY,metadata TEXT,body TEXT,proof TEXT)`,
				`CREATE TABLE data_sources(id TEXT PRIMARY KEY)`, `CREATE TABLE sync_logs(id TEXT PRIMARY KEY)`,
				`INSERT INTO knowledges
 VALUES('old','{"submitter":{"user_id":"original"}}','original body','original publication proof')`,
			} {
				_, err := db.Exec(stmt)
				require.NoError(t, err)
			}
			for _, direction := range []string{"up", "down", "up"} {
				body, err := os.ReadFile(
					filepath.Join(
						sqliteRepoRoot(t),
						"migrations",
						dialect,
						"003065_knowledge_ingestion."+direction+".sql",
					),
				)
				require.NoError(t, err)
				_, err = db.Exec(string(body))
				require.NoError(t, err)
				var metadata, content, proof string
				require.NoError(
					t,
					db.QueryRow(`SELECT metadata,body,proof FROM knowledges WHERE id='old'`).
						Scan(&metadata, &content, &proof),
				)
				require.Equal(t, `{"submitter":{"user_id":"original"}}`, metadata)
				require.Equal(t, "original body", content)
				require.Equal(t, "original publication proof", proof)
			}
			var unknown sql.NullString
			require.NoError(t, db.QueryRow(`SELECT ingestion_record FROM knowledges WHERE id='old'`).Scan(&unknown))
			require.False(t, unknown.Valid, "migration must not invent provenance for old documents")
		})
	}
}
