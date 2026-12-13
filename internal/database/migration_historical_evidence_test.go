package database

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestKnowledgeIngestionHistoricalEvidenceMigrationPreservesAttributionReceipts(t *testing.T) {
	for _, dialect := range []string{"sqlite", "versioned"} {
		t.Run(dialect, func(t *testing.T) {
			var db *sql.DB
			if dialect == "sqlite" {
				var err error
				db, err = sql.Open("sqlite3", filepath.Join(t.TempDir(), "evidence.db"))
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, db.Close()) })
			} else {
				if os.Getenv("WEKNORA_MIGRATION_TEST_POSTGRES_DSN") == "" {
					t.Skip("isolated PostgreSQL DSN not configured")
				}
				db, _ = actorWidthPostgresFixture(t, false)
			}
			_, err := db.Exec(`CREATE TABLE knowledges(id TEXT PRIMARY KEY,body TEXT,proof TEXT);
 INSERT INTO knowledges VALUES('doc','original body','original proof')`)
			require.NoError(t, err)
			up, err := os.ReadFile(filepath.Join(sqliteRepoRoot(t), "migrations", dialect,
				"003066_knowledge_historical_attribution.up.sql"))
			require.NoError(t, err)
			_, err = db.Exec(string(up))
			require.NoError(t, err)
			_, err = db.Exec(`INSERT INTO knowledge_historical_attributions
 (tenant_id,knowledge_id,user_id,role,basis,origin_knowledge_base_id,inferred,batch_id,recorded_at,source_audit_ids)
 VALUES(1,'doc','person','historical_owner','kb_creator_record','original-kb',true,'old-batch','2026-01-01','[]')`)
			require.NoError(t, err)
			original, err := db.Query("SELECT * FROM knowledge_historical_attributions LIMIT 0")
			require.NoError(t, err)
			columns, err := original.Columns()
			require.NoError(t, err)
			require.NoError(t, original.Close())
			for _, direction := range []string{"up", "down", "up"} {
				body, err := os.ReadFile(filepath.Join(sqliteRepoRoot(t), "migrations", dialect,
					"003067_knowledge_historical_person_evidence."+direction+".sql"))
				require.NoError(t, err)
				_, err = db.Exec(string(body))
				require.NoError(t, err)
				rows, err := db.Query("SELECT * FROM knowledge_historical_attributions LIMIT 0")
				require.NoError(t, err)
				after, err := rows.Columns()
				require.NoError(t, err)
				require.Equal(t, columns, after)
				require.NoError(t, rows.Close())
				var storedBody, proof, person string
				require.NoError(t, db.QueryRow("SELECT body,proof FROM knowledges WHERE id='doc'").
					Scan(&storedBody, &proof))
				require.Equal(t, "original body", storedBody)
				require.Equal(t, "original proof", proof)
				require.NoError(t, db.QueryRow("SELECT user_id FROM knowledge_historical_attributions").
					Scan(&person))
				require.Equal(t, "person", person)
			}
		})
	}
}
