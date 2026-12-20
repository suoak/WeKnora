package types

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAssetSourceRevocationFiltersAliasedWikiBeforeLimit(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			db := assetReadFixtureBackend(t, backend)
			for _, sql := range []string{
				`CREATE TABLE data_sources(id TEXT,knowledge_base_id TEXT,type TEXT,legacy_access_state TEXT)`,
				`CREATE TABLE feishu_legacy_resources(knowledge_base_id TEXT,knowledge_id TEXT,state TEXT)`,
				`CREATE TABLE wiki_folders(id TEXT,knowledge_base_id TEXT)`,
				`CREATE TABLE wiki_page_issues(id TEXT,knowledge_base_id TEXT)`,
				`INSERT INTO knowledge_bases(id,tenant_id) VALUES('revoked-kb',1)`,
				`INSERT INTO data_sources VALUES('source','revoked-kb','feishu','revoked')`,
			} {
				require.NoError(t, db.Exec(sql).Error)
			}
			for _, table := range []string{"wiki_pages", "wiki_page_revisions", "wiki_folders", "wiki_page_issues"} {
				require.NoError(t, db.Exec("INSERT INTO "+table+
					"(id,knowledge_base_id) VALUES('z-revoked','revoked-kb'),('a-visible','kb')").Error)
			}
			db = EnableLegacyReadGuards(db)
			schema := "main"
			if backend == "postgres" {
				require.NoError(t, db.Raw("SELECT current_schema()").Scan(&schema).Error)
			}
			for _, table := range []string{"wiki_pages", "wiki_page_revisions", "wiki_folders", "wiki_page_issues"} {
				for _, alias := range []string{"p", "lr", "ld", "owner_kb", "__kh0lr"} {
					for _, qualified := range []bool{false, true} {
						t.Run(fmt.Sprintf("%s/%s/schema=%t", table, alias, qualified), func(t *testing.T) {
							expression := table + " AS " + alias
							if qualified {
								expression = `"` + schema + `"."` + table + `" AS "` + alias + `"`
							}
							var rows []struct{ ID string }
							require.NoError(t, db.Table(expression).Select(alias+".id").
								Order(alias+".id DESC").Limit(1).Scan(&rows).Error)
							require.Len(t, rows, 1)
							require.Equal(t, "a-visible", rows[0].ID)
							var count int64
							require.NoError(t, db.Table(expression).Count(&count).Error)
							require.EqualValues(t, 1, count)
						})
					}
				}
			}
		})
	}
}

func TestAssetWikiValidatesSourceRevocationAcrossKnowledgeBases(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			db := assetReadFixtureBackend(t, backend)
			for _, sql := range []string{
				`CREATE TABLE data_sources(id TEXT,knowledge_base_id TEXT,type TEXT,legacy_access_state TEXT)`,
				`CREATE TABLE feishu_legacy_resources(knowledge_base_id TEXT,knowledge_id TEXT,state TEXT)`,
				`INSERT INTO knowledge_bases(id,tenant_id) VALUES('source-kb',1)`,
				`UPDATE knowledges SET knowledge_base_id='source-kb' WHERE id='trash'`,
				`INSERT INTO data_sources VALUES('source','source-kb','feishu','revoked')`,
			} {
				require.NoError(t, db.Exec(sql).Error)
			}
			mixed := &WikiPage{
				ID: "z-mixed", TenantID: 1, KnowledgeBaseID: "kb", Slug: "mixed",
				SourceRefs: StringArray{"live", "trash"},
			}
			require.NoError(t, db.Create(mixed).Error)
			require.NoError(t, db.Create(&WikiPage{
				ID: "a-live", TenantID: 1, KnowledgeBaseID: "kb", Slug: "live",
				SourceRefs: StringArray{"live"},
			}).Error)
			db = EnableLegacyReadGuards(db)
			var rows []struct{ ID string }
			require.NoError(t, db.Table("wiki_pages AS p").Select("p.id").Order("p.id DESC").Limit(1).Scan(&rows).Error)
			require.Len(t, rows, 1)
			require.Equal(t, "a-live", rows[0].ID, "a page KB cannot substitute for its source KB authorization")
			require.ErrorIs(t, CheckAssetWikiPageRead(db, mixed), ErrAssetNotVisible)
		})
	}
}
