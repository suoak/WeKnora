package types

import (
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/assetlifecycle"
	"github.com/Tencent/WeKnora/internal/assetlifecycle/journal"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func assetReadFixture(t *testing.T) *gorm.DB {
	return assetReadFixtureBackend(t, "sqlite")
}

func assetReadFixtureBackend(t *testing.T, backend string) *gorm.DB {
	t.Helper()
	dialect := sqlite.Open(filepath.Join(t.TempDir(), "asset-reads.db"))
	if backend == "postgres" {
		dsn := os.Getenv("KNOWHUB_ASSET_JOURNAL_TEST_DSN")
		if dsn == "" {
			t.Skip("requires disposable asset_journal_test PostgreSQL")
		}
		parsed, err := url.Parse(dsn)
		require.NoError(t, err)
		require.Equal(t, "/asset_journal_test", parsed.Path)
		admin, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
		require.NoError(t, err)
		connection, err := admin.DB()
		require.NoError(t, err)
		schema := "asset_read_" + strings.ReplaceAll(uuid.NewString(), "-", "")
		require.NoError(t, admin.Exec("CREATE SCHEMA "+schema).Error)
		t.Cleanup(func() {
			require.NoError(t, admin.Exec("DROP SCHEMA "+schema+" CASCADE").Error)
			require.NoError(t, connection.Close())
		})
		query := parsed.Query()
		query.Set("search_path", schema)
		parsed.RawQuery = query.Encode()
		dialect = postgres.Open(parsed.String())
	}
	db, err := gorm.Open(dialect, &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	require.NoError(t, db.AutoMigrate(&Knowledge{}, &Chunk{}, &WikiPage{}, &WikiPageRevision{}, &journal.Record{}))
	timeType := "DATETIME"
	if backend == "postgres" {
		timeType = "TIMESTAMPTZ"
	}
	require.NoError(t, db.Exec(`CREATE TABLE knowledge_bases(id TEXT,tenant_id BIGINT,deleted_at `+timeType+`)`).Error)
	require.NoError(t, db.Exec(`INSERT INTO knowledge_bases(id,tenant_id) VALUES('kb',1)`).Error)
	require.NoError(t, db.Exec(`CREATE TABLE knowledge_asset_wiki_holds(
tenant_id BIGINT,page_id TEXT,trash_record_id TEXT,knowledge_id TEXT,
page_version INTEGER,resolved_at `+timeType+`)`).Error)
	for _, id := range []string{"live", "trash"} {
		require.NoError(t, db.Exec(`INSERT INTO knowledges
(id,tenant_id,knowledge_base_id,type,title,parse_status,enable_status,metadata,custom_metadata)
VALUES(?,1,'kb','file',?,'completed','enabled','{}','{}')`, id, id).Error)
		require.NoError(t, db.Create(&Chunk{
			ID: id, KnowledgeID: id, TenantID: 1,
			KnowledgeBaseID: "kb", Content: id + " body", SeqID: map[string]int64{"live": 1, "trash": 2}[id],
		}).Error)
	}
	db, err = EnableAssetLifecycleGuards(db)
	require.NoError(t, err)
	return db
}

func TestAssetReadGuardsFilterKnowledgeAndChunksBeforeLimit(t *testing.T) {
	db := assetReadFixture(t)
	require.NoError(t, db.Create(&journal.Record{
		TenantID: 1, KnowledgeID: "trash",
		State: assetlifecycle.Trashed, Version: 1,
	}).Error)
	var knowledge []*Knowledge
	require.NoError(t, db.Order("id DESC").Limit(1).Find(&knowledge).Error)
	require.Len(t, knowledge, 1)
	require.Equal(t, "live", knowledge[0].ID)
	var chunks []*Chunk
	require.NoError(t, db.Order("id DESC").Limit(1).Find(&chunks).Error)
	require.Len(t, chunks, 1)
	require.Equal(t, "live", chunks[0].KnowledgeID)
	var row Chunk
	require.ErrorIs(t, db.Unscoped().First(&row, "id='trash'").Error, gorm.ErrRecordNotFound)
}

func TestAssetReadAliasesFilterBeforeLimitAndCount(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) { testAssetReadAliases(t, backend) })
	}
}

func testAssetReadAliases(t *testing.T, backend string) {
	t.Helper()
	for _, table := range []string{"knowledges", "chunks"} {
		expressions := []string{table + " AS k", table + " k", `"` + table + `" AS "k"`}
		if backend == "sqlite" {
			expressions = append(expressions, "`"+table+"` AS `k`")
		}
		for _, expression := range expressions {
			t.Run(expression, func(t *testing.T) {
				db := assetReadFixtureBackend(t, backend)
				require.NoError(t, db.Create(&journal.Record{
					TenantID: 1, KnowledgeID: "trash", State: assetlifecycle.Archived, Version: 1,
				}).Error)
				var rows []struct{ ID string }
				require.NoError(t, db.Table(expression).Select("k.id").Order("k.id DESC").Limit(1).Scan(&rows).Error)
				require.Len(t, rows, 1)
				require.Equal(t, "live", rows[0].ID, "lifecycle filtering must precede LIMIT")
				var count int64
				require.NoError(t, db.Table(expression).Count(&count).Error)
				require.EqualValues(t, 1, count, "statistics cannot count hidden assets")
			})
		}
	}
}

func TestAssetWikiAliasRejectsStaleMixedBodyBeforeLimit(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) { testAssetWikiAlias(t, backend) })
	}
}

func testAssetWikiAlias(t *testing.T, backend string) {
	t.Helper()
	db := assetReadFixtureBackend(t, backend)
	for _, page := range []*WikiPage{
		{ID: "z-stale", TenantID: 1, KnowledgeBaseID: "kb", Slug: "mixed", SourceRefs: StringArray{"live", "trash"}},
		{ID: "a-live", TenantID: 1, KnowledgeBaseID: "kb", Slug: "valid", SourceRefs: StringArray{"live"}},
	} {
		require.NoError(t, db.Create(page).Error)
	}
	require.NoError(t, db.Create(&journal.Record{
		TenantID: 1, KnowledgeID: "trash", State: assetlifecycle.Revoked, Version: 1,
	}).Error)
	var pages []*WikiPage
	require.NoError(t, db.Table("wiki_pages AS p").Order("p.id DESC").Limit(1).Find(&pages).Error)
	require.Len(t, pages, 1)
	require.Equal(t, "a-live", pages[0].ID)
}

func TestAssetReadSchemaQualifiedAlias(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			db := assetReadFixtureBackend(t, backend)
			schema := "main"
			if backend == "postgres" {
				require.NoError(t, db.Raw("SELECT current_schema()").Scan(&schema).Error)
			}
			require.NoError(t, db.Create(&journal.Record{
				TenantID: 1, KnowledgeID: "trash", State: assetlifecycle.Trashed, Version: 1,
			}).Error)
			var rows []struct{ ID string }
			expression := `"` + schema + `"."knowledges" AS "k"`
			require.NoError(t, db.Table(expression).Select("k.id").Order("k.id DESC").Limit(1).Scan(&rows).Error)
			require.Len(t, rows, 1)
			require.Equal(t, "live", rows[0].ID)
		})
	}
}

func TestAssetReadAliasesDoNotShadowPredicateAliases(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			db := assetReadFixtureBackend(t, backend)
			for _, id := range []string{"live", "trash"} {
				require.NoError(t, db.Create(&WikiPage{
					ID: id, TenantID: 1, KnowledgeBaseID: "kb", Slug: id, SourceRefs: StringArray{id},
				}).Error)
			}
			require.NoError(t, db.Create(&journal.Record{
				TenantID: 1, KnowledgeID: "trash", State: assetlifecycle.Trashed, Version: 1,
			}).Error)
			for _, table := range []string{"knowledges", "chunks", "wiki_pages"} {
				for _, alias := range []string{"a", "ak", "h", "k", "kb", "ref", "__kh0a", "__KH0a"} {
					var rows []struct{ ID string }
					quoted := `"` + alias + `"`
					err := db.Table(table + " AS " + quoted).Select(quoted + ".id").
						Order(quoted + ".id DESC").Limit(1).Scan(&rows).Error
					require.NoError(t, err, "%s AS %s", table, alias)
					require.Len(t, rows, 1, "%s AS %s", table, alias)
					require.Equal(t, "live", rows[0].ID, "%s AS %s", table, alias)
				}
			}
		})
	}
}

func TestAssetReadHidesHistoricalSoftDeletedRowsWithoutLifecycle(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			db := assetReadFixtureBackend(t, backend)
			require.NoError(t, db.Exec("UPDATE knowledges SET deleted_at=CURRENT_TIMESTAMP WHERE id='trash'").Error)
			var rows []*Knowledge
			require.NoError(t, db.Unscoped().Find(&rows).Error)
			require.Len(t, rows, 1)
			require.Equal(t, "live", rows[0].ID)
		})
	}
}

func TestAssetWikiRejectsMissingHistoricalAndDeletedKBContributions(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		for _, invalid := range []string{"missing", "soft_deleted", "deleted_kb", "foreign_tenant"} {
			t.Run(backend+"/"+invalid, func(t *testing.T) {
				db := assetReadFixtureBackend(t, backend)
				mixed := &WikiPage{
					ID: "z-stale", TenantID: 1, KnowledgeBaseID: "kb",
					Slug: "mixed", SourceRefs: StringArray{"live", "trash"},
				}
				require.NoError(t, db.Create(mixed).Error)
				require.NoError(t, db.Create(&WikiPage{
					ID: "a-live", TenantID: 1, KnowledgeBaseID: "kb",
					Slug: "valid", SourceRefs: StringArray{"live"},
				}).Error)
				switch invalid {
				case "missing":
					require.NoError(t, db.Exec("DELETE FROM knowledges WHERE id='trash'").Error)
				case "soft_deleted":
					require.NoError(t,
						db.Exec("UPDATE knowledges SET deleted_at=CURRENT_TIMESTAMP WHERE id='trash'").Error)
				case "deleted_kb":
					require.NoError(t, db.Exec(`INSERT INTO knowledge_bases(id,tenant_id,deleted_at)
VALUES('deleted',1,CURRENT_TIMESTAMP)`).Error)
					require.NoError(t,
						db.Exec("UPDATE knowledges SET knowledge_base_id='deleted' WHERE id='trash'").Error)
				case "foreign_tenant":
					require.NoError(t, db.Exec("UPDATE knowledges SET tenant_id=2 WHERE id='trash'").Error)
				}
				var pages []*WikiPage
				require.NoError(t, db.Table("wiki_pages AS p").Order("p.id DESC").Limit(1).Find(&pages).Error)
				require.Len(t, pages, 1)
				require.Equal(t, "a-live", pages[0].ID)
				require.ErrorIs(t, CheckAssetWikiPageRead(db, mixed), ErrAssetNotVisible)
				var retained int64
				require.NoError(t, db.Raw("SELECT COUNT(*) FROM wiki_pages").Scan(&retained).Error)
				require.EqualValues(t, 2, retained, "visibility checks cannot delete a multi-source Wiki page")
			})
		}
	}
}

func TestAssetWikiLegacySourceRefsKeepValidPagesAndRejectInactiveSources(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			db := assetReadFixtureBackend(t, backend)
			mixed := &WikiPage{
				ID: "z-mixed", TenantID: 1, KnowledgeBaseID: "kb", Slug: "mixed",
				SourceRefs: StringArray{"live|visible", "\u3000trash \t|private title|suffix"},
			}
			require.NoError(t, db.Create(mixed).Error)
			require.NoError(t, CheckAssetWikiPageRead(db, mixed), "valid legacy references remain readable")
			require.NoError(t, db.Create(&WikiPage{
				ID: "a-live", TenantID: 1, KnowledgeBaseID: "kb", Slug: "live",
				SourceRefs: StringArray{"live|title one", "live|title two"},
			}).Error)
			require.NoError(t, db.Create(&journal.Record{
				TenantID: 1, KnowledgeID: "trash", State: assetlifecycle.Trashed, Version: 1,
			}).Error)
			var pages []*WikiPage
			require.NoError(t, db.Table("wiki_pages AS p").Order("p.id DESC").Limit(1).Find(&pages).Error)
			require.Len(t, pages, 1)
			require.Equal(t, "a-live", pages[0].ID)
			require.ErrorIs(t, CheckAssetWikiPageRead(db, mixed), ErrAssetNotVisible)
		})
	}
}

func TestAssetWikiSourcePrivatePermissionFiltersBeforeLimit(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			db := assetReadFixtureBackend(t, backend)
			require.NoError(t, db.Exec("INSERT INTO knowledge_bases(id,tenant_id) VALUES('private',1)").Error)
			require.NoError(t, db.Exec("CREATE TABLE feishu_private_kbs(kb_id TEXT PRIMARY KEY,owner_id TEXT)").Error)
			require.NoError(t, db.Exec("INSERT INTO feishu_private_kbs VALUES('private','A')").Error)
			require.NoError(t, db.Exec("UPDATE knowledges SET knowledge_base_id='private' WHERE id='trash'").Error)
			for _, page := range []*WikiPage{
				{
					ID: "z-mixed", TenantID: 1, KnowledgeBaseID: "kb", Slug: "mixed",
					SourceRefs: StringArray{"live", "trash"},
				},
				{ID: "a-live", TenantID: 1, KnowledgeBaseID: "kb", Slug: "valid", SourceRefs: StringArray{"live"}},
			} {
				require.NoError(t, db.Create(page).Error)
			}
			db = EnablePrivateKBGuards(db)
			for _, user := range []string{"A", "B"} {
				ctx := context.WithValue(context.Background(), UserIDContextKey, user)
				ctx = WithCaller(ctx, Caller{UserID: user, TenantID: 1, Role: TenantRoleAdmin})
				ctx = WithPrincipal(ctx, Principal{Type: PrincipalWebUser, ID: user})
				var pages []*WikiPage
				require.NoError(t, db.WithContext(ctx).Table("wiki_pages AS p").
					Order("p.id DESC").Limit(1).Find(&pages).Error)
				require.Len(t, pages, 1)
				var count int64
				require.NoError(t, db.WithContext(ctx).Table("wiki_pages AS p").Count(&count).Error)
				if user == "A" {
					require.Equal(t, "z-mixed", pages[0].ID)
					require.EqualValues(t, 2, count)
				} else {
					require.Equal(t, "a-live", pages[0].ID, "space admin cannot read another owner's source")
					require.EqualValues(t, 1, count)
				}
			}
		})
	}
}

func TestAssetOldTaskCannotWriteThroughAliases(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			db := assetReadFixtureBackend(t, backend)
			require.NoError(t, db.Exec(`CREATE TABLE embeddings_asset_test(id TEXT,content TEXT)`).Error)
			require.NoError(t, db.Exec(`INSERT INTO embeddings_asset_test VALUES('live','original')`).Error)
			require.NoError(t, db.Create(&journal.Record{
				TenantID: 1, KnowledgeID: "live", State: assetlifecycle.Active, Version: 3,
			}).Error)
			old := WithAssetTaskFence(context.Background(), "live", 0)
			current := WithAssetTaskFence(context.Background(), "live", 3)
			for _, expression := range []string{"chunks AS c", "embeddings_asset_test", "embeddings_asset_test AS c"} {
				query := func(ctx context.Context) *gorm.DB {
					return db.WithContext(ctx).Table(expression).Where("id=?", "live")
				}
				require.ErrorIs(t, query(old).Update("content", "stale worker").Error, ErrAssetTaskSuperseded)
				require.NoError(t, query(current).Update("content", "current worker").Error)
			}
		})
	}
}

func TestAssetFinalOutputGuardRejectsDeletionAfterRead(t *testing.T) {
	db := assetReadFixture(t)
	ctx := WithLegacyReadScope(context.Background())
	var row Knowledge
	require.NoError(t, db.WithContext(ctx).First(&row, "id='live'").Error)
	require.NoError(t, db.Create(&journal.Record{
		TenantID: 1, KnowledgeID: "live",
		State: assetlifecycle.Trashed, Version: 1,
	}).Error)
	err := CheckLegacyReadScope(db.WithContext(ctx))
	require.True(t, errors.Is(err, ErrAssetNotVisible) || errors.Is(err, ErrAssetTaskSuperseded), "%v", err)
}

func TestAssetWikiReadHidesMixedStaleBodyButRetainsOtherPages(t *testing.T) {
	db := assetReadFixture(t)
	for _, page := range []*WikiPage{
		{ID: "mixed", TenantID: 1, KnowledgeBaseID: "kb", Slug: "mixed", SourceRefs: StringArray{"live", "trash"}},
		{ID: "valid", TenantID: 1, KnowledgeBaseID: "kb", Slug: "valid", SourceRefs: StringArray{"live"}},
	} {
		require.NoError(t, db.Create(page).Error)
	}
	require.NoError(t, db.Create(&journal.Record{
		TenantID: 1, KnowledgeID: "trash",
		State: assetlifecycle.Trashed, Version: 1,
	}).Error)
	var pages []*WikiPage
	require.NoError(t, db.Find(&pages).Error)
	require.Len(t, pages, 1)
	require.Equal(t, "valid", pages[0].ID)
	var retained int64
	require.NoError(t, db.Raw("SELECT count(*) FROM wiki_pages").Scan(&retained).Error)
	require.EqualValues(t, 2, retained)
}

func TestAssetOldTaskCannotWriteAfterRestore(t *testing.T) {
	db := assetReadFixture(t)
	old := WithAssetTaskFence(context.Background(), "live", 0)
	require.NoError(t, db.Create(&journal.Record{
		TenantID: 1, KnowledgeID: "live",
		State: assetlifecycle.Active, Version: 3,
	}).Error)
	err := db.WithContext(old).Model(&Chunk{}).Where("id='live'").Update("content", "stale worker").Error
	require.ErrorIs(t, err, ErrAssetTaskSuperseded)
	current := WithAssetTaskFence(context.Background(), "live", 3)
	require.NoError(t, db.WithContext(current).Model(&Chunk{}).
		Where("id='live'").Update("content", "current worker").Error)
	payload := &QuestionGenerationPayload{KnowledgeID: "live"}
	StampAssetTask(current, payload)
	require.EqualValues(t, 3, payload.LifecycleVersion)
	var saved Chunk
	require.NoError(t, db.First(&saved, "id='live'").Error)
	require.Equal(t, "current worker", saved.Content)
}

func TestAssetWikiRestoreDoesNotResolveContributionHolds(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			db := assetReadFixtureBackend(t, backend)
			page := &WikiPage{
				ID: "held", TenantID: 1, KnowledgeBaseID: "kb", Slug: "held",
				Version: 4, SourceRefs: StringArray{"live"}, Content: "unverified prior contribution",
			}
			require.NoError(t, db.Create(page).Error)
			require.NoError(t, db.Create(&WikiPage{
				ID: "safe", TenantID: 1,
				KnowledgeBaseID: "kb", Slug: "safe", SourceRefs: StringArray{"trash"},
			}).Error)
			for _, version := range []int{3, 4, 5} {
				require.NoError(t, db.Create(&WikiPageRevision{
					ID: uuid.NewString(), TenantID: 1, KnowledgeBaseID: "kb", PageID: page.ID,
					Version: version, Content: "historical contribution without per-version proof",
				}).Error)
			}
			require.NoError(t, db.Create(&journal.Record{
				TenantID: 1, KnowledgeID: "live", State: assetlifecycle.Active, Version: 3,
			}).Error)
			require.NoError(t, db.Exec(`INSERT INTO knowledge_asset_wiki_holds
(tenant_id,page_id,trash_record_id,knowledge_id,page_version) VALUES(1,'held','record','live',4)`).Error)
			var pages []*WikiPage
			require.NoError(t, db.Table("wiki_pages AS p").Order("p.id").Limit(1).Find(&pages).Error)
			require.Len(t, pages, 1)
			require.Equal(t, "safe", pages[0].ID, "document restore cannot release a Wiki hold")
			require.ErrorIs(t, CheckAssetWikiPageRead(db, page), ErrAssetNotVisible)
			withoutRefs := *page
			withoutRefs.SourceRefs = nil
			require.ErrorIs(t, CheckAssetWikiPageRead(db, &withoutRefs), ErrAssetNotVisible)
			var revisions []*WikiPageRevision
			require.NoError(t, db.Table("wiki_page_revisions AS r").Find(&revisions).Error)
			require.Empty(t, revisions, "missing revision provenance cannot be inferred from a restored document")
			var retained int64
			require.NoError(t, db.Raw("SELECT COUNT(*) FROM wiki_page_revisions").Scan(&retained).Error)
			require.EqualValues(t, 3, retained, "deny visibility without destroying retained history")
		})
	}
}

func TestAssetWikiFinalResponseRejectsTrashRestoreCycle(t *testing.T) {
	db := assetReadFixture(t)
	ctx := WithAssetReadScope(context.Background())
	page := &WikiPage{ID: "wiki", TenantID: 1, KnowledgeBaseID: "kb", SourceRefs: StringArray{"live"}}
	require.NoError(t, CheckAssetWikiPageRead(db.WithContext(ctx), page))
	require.NoError(t, db.Create(&journal.Record{
		TenantID: 1, KnowledgeID: "live", State: assetlifecycle.Active, Version: 3,
	}).Error)
	require.ErrorIs(t, CheckLegacyReadScope(db.WithContext(ctx)), ErrAssetTaskSuperseded)
}

func TestAssetWikiSourceShapesPreserveLegacyNullAndDenyInvalidProofs(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			db := assetReadFixtureBackend(t, backend)
			require.NoError(t, db.Exec(`INSERT INTO knowledges
(id,tenant_id,knowledge_base_id,type,title,parse_status,enable_status,metadata,custom_metadata)
VALUES('1',1,'kb','manual','numeric ID','completed','enabled','{}','{}')`).Error)
			cases := []struct {
				id      string
				refs    any
				visible bool
			}{
				{"sql-null", nil, true},
				{"json-null", "null", true},
				{"empty", "[]", true},
				{"valid", `["live"]`, true},
				{"z-object", `{}`, false},
				{"z-string", `"live"`, false},
				{"z-number", `1`, false},
				{"z-null-element", `["live",null]`, false},
				{"z-object-element", `["live",{}]`, false},
				{"z-number-element", `[1]`, false},
			}
			if backend == "sqlite" {
				cases = append(cases, struct {
					id      string
					refs    any
					visible bool
				}{"z-malformed", "[", false})
			}
			var expected []string
			for _, c := range cases {
				require.NoError(t, db.Exec(`INSERT INTO wiki_pages(id,tenant_id,knowledge_base_id,slug,source_refs)
VALUES(?,1,'kb',?,?)`, c.id, c.id, c.refs).Error)
				if c.visible {
					expected = append(expected, c.id)
				}
			}
			for _, alias := range []string{"p", "__wiki_source", "__wiki_sourcex"} {
				var ids []string
				require.NoError(t, db.Table("wiki_pages AS "+alias).Select(alias+".id").Scan(&ids).Error)
				require.ElementsMatch(t, expected, ids)
			}
			var count int64
			require.NoError(t, db.Table("wiki_pages AS p").Count(&count).Error)
			require.EqualValues(t, len(expected), count)
			var page WikiPage
			require.NoError(t, db.First(&page, "id='json-null'").Error)
			require.Empty(t, page.SourceRefs, "legacy null references remain an empty source set")
		})
	}
}

func TestAssetResponseScopeMergePreservesObservedVersions(t *testing.T) {
	for _, conflict := range []bool{false, true} {
		t.Run(map[bool]string{false: "changed_after_merge", true: "conflicting_observations"}[conflict],
			func(t *testing.T) {
				db := assetReadFixture(t)
				destination := WithAssetReadScope(context.Background())
				source := WithAssetReadScope(context.Background())
				require.NoError(t, CheckAssetDocumentRead(db.WithContext(source), "live", "kb"))
				require.NoError(t, db.Create(&journal.Record{
					TenantID: 1, KnowledgeID: "live", State: assetlifecycle.Active, Version: 3,
				}).Error)
				if conflict {
					require.NoError(t, CheckAssetDocumentRead(db.WithContext(destination), "live", "kb"))
				}
				MergeLegacyReadScope(destination, source)
				require.ErrorIs(t, CheckLegacyReadScope(db.WithContext(destination)), ErrAssetTaskSuperseded)
				// Retrying a completely discarded response may obtain fresh evidence.
				DiscardLegacyReadAttempt(destination)
				require.NoError(t, CheckAssetDocumentRead(db.WithContext(destination), "live", "kb"))
				require.NoError(t, CheckLegacyReadScope(db.WithContext(destination)))
			})
	}
}

func TestAssetReadVersionIsBoundToPersistedOwnership(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			db := assetReadFixtureBackend(t, backend)
			// A historical tenant's lifecycle row is not the current resource.
			require.NoError(t, db.Create(&journal.Record{
				TenantID: 2, KnowledgeID: "live", State: assetlifecycle.Archived, Version: 99,
			}).Error)
			ctx := WithAssetReadScope(WithAssetTaskFence(context.Background(), "live", 0))
			require.NoError(t, CheckAssetDocumentRead(db.WithContext(ctx), "live", "kb"))
			require.NoError(t, CheckLegacyReadScope(db.WithContext(ctx)))
			payload := &QuestionGenerationPayload{KnowledgeID: "live"}
			StampAssetTask(ctx, payload)
			require.Zero(t, payload.LifecycleVersion, "old tenant versions cannot stamp a current task")
		})
	}
}

func TestAssetFinalResponseRejectsMovedKnowledgeWithSameLifecycleVersion(t *testing.T) {
	for _, tenant := range []int{1, 2} {
		t.Run(map[int]string{1: "knowledge_base", 2: "space"}[tenant], func(t *testing.T) {
			db := assetReadFixture(t)
			ctx := WithAssetReadScope(context.Background())
			require.NoError(t, CheckAssetDocumentRead(db.WithContext(ctx), "live", "kb"))
			require.NoError(t, db.Exec("INSERT INTO knowledge_bases(id,tenant_id) VALUES('destination',?)", tenant).Error)
			require.NoError(t, db.Exec("UPDATE knowledges SET tenant_id=?,knowledge_base_id='destination' WHERE id='live'",
				tenant).Error)
			require.ErrorIs(t, CheckAssetDocumentRead(db, "live", "kb"), ErrAssetNotVisible)
			require.ErrorIs(t, CheckLegacyReadScope(db.WithContext(ctx)), ErrAssetTaskSuperseded)
		})
	}
}
