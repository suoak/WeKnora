package wikiref

import (
	"encoding/json"
	"net/url"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestWikiSourceSQLMatchesCanonicalParser(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			var dialect gorm.Dialector = sqlite.Open(":memory:")
			if backend == "postgres" {
				dsn := os.Getenv("KNOWHUB_ASSET_JOURNAL_TEST_DSN")
				if dsn == "" {
					t.Skip("requires disposable asset_journal_test PostgreSQL")
				}
				u, err := url.Parse(dsn)
				require.NoError(t, err)
				require.Equal(t, "/asset_journal_test", u.Path)
				dialect = postgres.Open(dsn)
			}
			db, err := gorm.Open(dialect, &gorm.Config{})
			require.NoError(t, err)
			connection, err := db.DB()
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, connection.Close()) })
			expression, err := KnowledgeIDSQL(backend, "source")
			require.NoError(t, err)
			for _, ref := range []string{
				"doc", "doc|title", " doc |title|more", "\t\r\ndoc\n\v\f|title",
				"\u0085\u00a0\u1680\u2000\u200a\u2028\u2029\u202f\u205f\u3000doc\u3000|title",
				"", " |title", "  ", "quote'|title",
			} {
				encoded, err := json.Marshal([]string{ref})
				require.NoError(t, err)
				expand := "json_each(?) source"
				if backend == "postgres" {
					expand = "jsonb_array_elements_text(?::jsonb) source(id)"
				}
				var actual string
				require.NoError(t, db.Raw("SELECT "+expression+" FROM "+expand, string(encoded)).Scan(&actual).Error)
				expected, _ := Parse(ref)
				require.Equal(t, expected, actual, "%q", ref)
			}
		})
	}
}

func TestWikiSourceSQLRejectsExpressionsAndUnknownDialect(t *testing.T) {
	for _, alias := range []string{"", "source.value", "x;DROP TABLE knowledges", "\"source\""} {
		_, err := KnowledgeIDSQL("postgres", alias)
		require.Error(t, err)
	}
	_, err := KnowledgeIDSQL("unknown", "source")
	require.Error(t, err)
}
