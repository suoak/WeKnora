package types

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func wikiMetadataTupleDB(t *testing.T) *gorm.DB {
	t.Helper()
	db := assetReadFixtureBackend(t, "postgres")
	require.NoError(t, db.AutoMigrate(&TaskPendingOp{}))
	for _, column := range wikiPublishedJSONColumns {
		require.NoError(t, db.Exec(`ALTER TABLE wiki_pages ALTER COLUMN "`+column+`" TYPE jsonb USING "`+
			column+`"::jsonb`).Error)
	}
	ready, err := WikiAssetMetadataSQLReady(db)
	require.NoError(t, err)
	require.True(t, ready)
	return db
}

func TestWikiAssetMetadataDeferredPredicateDependencyAndCancellationPostgres(t *testing.T) {
	db := wikiMetadataTupleDB(t)
	failure := errors.New("synthetic metadata catalog dependency failure")
	require.NoError(t, db.Callback().Row().Before("gorm:row").Register("test:metadata_catalog_failure", func(tx *gorm.DB) {
		if strings.Contains(tx.Statement.SQL.String(), "to_regprocedure") {
			_ = tx.AddError(failure)
		}
	}))
	visible, err := WikiPageReadPredicate(db, "p")
	require.NoError(t, err, "construction must not run a catalog query")
	var count int64
	err = db.Table("(SELECT * FROM wiki_pages) AS p").Where(visible).Count(&count).Error
	require.ErrorIs(t, err, failure, "execution must propagate dependency error, never silently hide every row")
	require.NoError(t, db.Callback().Row().Remove("test:metadata_catalog_failure"))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	visible, err = WikiPageReadPredicate(db.WithContext(ctx), "p")
	require.NoError(t, err)
	err = db.WithContext(ctx).Table("(SELECT * FROM wiki_pages) AS p").Where(visible).Count(&count).Error
	require.ErrorIs(t, err, context.Canceled)
}

func wikiMetadataTupleSeed(t *testing.T, db *gorm.DB) {
	t.Helper()
	require.NoError(t, db.Exec("DELETE FROM task_pending_ops").Error)
	require.NoError(t, db.Exec("DELETE FROM wiki_pages").Error)
	require.NoError(t, db.Create(&WikiPage{
		ID: "row", TenantID: 1, KnowledgeBaseID: "kb", Slug: "concept/current",
		Title: "é当前🙂", Content: "Current B", Summary: "B", PageType: "concept", Status: "published", Version: 1,
		SourceRefs: StringArray{"live"}, Aliases: StringArray{"B"}, CategoryPath: StringArray{},
		ChunkRefs: StringArray{"live"}, InLinks: StringArray{}, OutLinks: StringArray{}, PageMetadata: JSON(`{"x":null}`),
		CreatedAt: time.Unix(1700000000, 123456000).UTC(), UpdatedAt: time.Unix(1700000001, 654321000).UTC(),
	}).Error)
}

func wikiMetadataTupleHash(t *testing.T, db *gorm.DB, table string, args ...any) string {
	t.Helper()
	expression, err := WikiAssetMetadataRowDigestSQL("wiki_pages")
	require.NoError(t, err)
	var hash string
	require.NoError(t, db.Raw("SELECT "+expression+" FROM "+table, args...).Row().Scan(&hash))
	return hash
}

func wikiMetadataImmutableHash(t *testing.T, db *gorm.DB) string {
	t.Helper()
	expression, err := WikiAssetMetadataImmutableDigestSQL("wiki_pages")
	require.NoError(t, err)
	var hash string
	require.NoError(t, db.Raw("SELECT "+expression+" FROM wiki_pages").Row().Scan(&hash))
	return hash
}

func wikiMetadataRetainTuple(t *testing.T, db *gorm.DB) []byte {
	t.Helper()
	nulls, err := WikiPublishedNullMetadataSQL("p")
	require.NoError(t, err)
	var payload []byte
	require.NoError(t, db.Raw(`SELECT jsonb_build_object('page',to_jsonb(p),'row_digest',md5(to_jsonb(p)::text),
 'null_metadata',`+nulls+`,'null_metadata_digest',encode(pg_catalog.sha256(convert_to(jsonb_build_array(
 to_jsonb(p),`+nulls+`)::text,'UTF8')),'hex')) FROM wiki_pages p`).Row().Scan(&payload))
	require.NoError(t, db.Create(&TaskPendingOp{
		TenantID: 1, Scope: "wiki_published_snapshot", ScopeID: "kb",
		TaskType: "wiki:published_snapshot", DedupKey: "row", Op: "retained", Payload: payload,
	}).Error)
	require.NoError(t, db.Exec("UPDATE wiki_pages SET status='draft',version=2,content='NEW_PENDING_DRAFT'").Error)
	return payload
}

func TestWikiAssetMetadataPostgresEveryPersistedFieldBinds(t *testing.T) {
	db := wikiMetadataTupleDB(t)
	changes := map[string]any{
		"id": "other", "tenant_id": uint64(2), "knowledge_base_id": "other-kb", "slug": "concept/other",
		"title": "e\u0301当前🙂", "page_type": "entity", "status": "draft", "content": "Other", "summary": "Other",
		"aliases": `["other"]`, "parent_slug": "concept/parent", "folder_id": "folder", "category_path": `["Other"]`,
		"wiki_path": "concept/Other", "depth": 2, "sort_order": 9, "source_refs": `["other"]`, "chunk_refs": `["other"]`,
		"in_links": `["concept/in"]`, "out_links": `["concept/out"]`, "page_metadata": `{"x":null,"y":1}`,
		"version": 2, "last_edit_source": "user", "last_editor_id": "actor",
		"created_at": time.Unix(1700000000, 123457000).UTC(), "updated_at": time.Unix(1700000001, 654322000).UTC(),
		"deleted_at": time.Unix(1700000002, 0).UTC(),
	}
	require.Len(t, changes, len(wikiAssetMetadataColumns))
	for _, column := range wikiAssetMetadataColumns {
		t.Run(column, func(t *testing.T) {
			wikiMetadataTupleSeed(t, db)
			before := wikiMetadataTupleHash(t, db, "wiki_pages")
			immutable := wikiMetadataImmutableHash(t, db)
			require.NoError(t, db.Exec(`UPDATE wiki_pages SET "`+column+`"=?`, changes[column]).Error)
			require.NotEqual(t, before, wikiMetadataTupleHash(t, db, "wiki_pages"))
			if column == "in_links" || column == "out_links" || column == "updated_at" || column == "status" {
				require.Equal(t, immutable, wikiMetadataImmutableHash(t, db), column)
			} else {
				require.NotEqual(t, immutable, wikiMetadataImmutableHash(t, db), column)
			}
		})
	}
	wikiMetadataTupleSeed(t, db)
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		before := wikiMetadataTupleHash(t, tx, "wiki_pages")
		if err := tx.Exec("SET LOCAL TIME ZONE 'Pacific/Auckland'").Error; err != nil {
			return err
		}
		require.Equal(t, before, wikiMetadataTupleHash(t, tx, "wiki_pages"))
		require.Equal(t, before, wikiMetadataTupleHash(t, tx, "(SELECT p.*,999 AS match_rank FROM wiki_pages p) AS wiki_pages"))
		return nil
	}))
}

func TestWikiAssetMetadataPostgresSnapshotNullRoundTrip(t *testing.T) {
	db := wikiMetadataTupleDB(t)
	for _, column := range wikiPublishedJSONColumns {
		for _, value := range []string{
			"NULL", `'null'::jsonb`, `'[]'::jsonb`, `'{}'::jsonb`,
			`'["当前","当前","é"]'::jsonb`, `'{"x":null,"é":"🙂"}'::jsonb`,
		} {
			t.Run(column+"/"+value, func(t *testing.T) {
				wikiMetadataTupleSeed(t, db)
				require.NoError(t, db.Exec(`UPDATE wiki_pages SET "`+column+`"=`+value).Error)
				before := wikiMetadataTupleHash(t, db, "wiki_pages")
				wikiMetadataRetainTuple(t, db)
				require.Equal(t, before, wikiMetadataTupleHash(t, db, WikiCanonicalPublishedRowsSQL(), 1))
			})
		}
	}
	wikiMetadataTupleSeed(t, db)
	for i, column := range wikiPublishedJSONColumns {
		value := "NULL"
		if i%2 == 0 {
			value = `'null'::jsonb`
		}
		require.NoError(t, db.Exec(`UPDATE wiki_pages SET "`+column+`"=`+value).Error)
	}
	before := wikiMetadataTupleHash(t, db, "wiki_pages")
	payload := wikiMetadataRetainTuple(t, db)
	require.Equal(t, before, wikiMetadataTupleHash(t, db, WikiCanonicalPublishedRowsSQL(), 1))
	var object map[string]any
	require.NoError(t, json.Unmarshal(payload, &object))
	for _, mode := range []string{"missing", "unknown", "wrong_protocol", "short", "duplicate_position", "wrong_type", "contradiction"} {
		t.Run(mode, func(t *testing.T) {
			var copy map[string]any
			require.NoError(t, json.Unmarshal(payload, &copy))
			metadata := copy["null_metadata"].(map[string]any)
			flags := metadata["sql_nulls"].([]any)
			switch mode {
			case "missing":
				delete(copy, "null_metadata")
			case "unknown":
				metadata["unknown"] = false
			case "wrong_protocol":
				metadata["protocol"] = "unknown"
			case "short":
				metadata["sql_nulls"] = flags[:6]
			case "duplicate_position":
				metadata["sql_nulls"] = append(flags, false)
			case "wrong_type":
				flags[0] = "false"
			case "contradiction":
				copy["page"].(map[string]any)["aliases"] = []string{"B"}
				flags[0] = true
			}
			encoded, err := json.Marshal(copy)
			require.NoError(t, err)
			// Recompute the locator too: malformed shape must fail independently
			// of a conveniently stale integrity hash.
			var tampered []byte
			require.NoError(t, db.Raw(`SELECT jsonb_set(?::jsonb,'{null_metadata_digest}',to_jsonb(encode(
 pg_catalog.sha256(convert_to(jsonb_build_array(?::jsonb->'page',?::jsonb->'null_metadata')::text,'UTF8')),'hex')))`,
				string(encoded), string(encoded), string(encoded)).Row().Scan(&tampered))
			var valid bool
			require.NoError(t, db.Raw("SELECT "+wikiPublishedNullMetadataValidSQL("p.payload")+
				" FROM (SELECT ?::jsonb AS payload) p", string(tampered)).Row().Scan(&valid))
			require.False(t, valid)
		})
	}
}

func TestWikiPublishedNullExtractionOperandPostgres(t *testing.T) {
	db := wikiMetadataTupleDB(t)
	// Fixed synthetic input: demonstrate the unparenthesized extracted-key
	// subtraction is invalid independently of any page/source authorization.
	var raw string
	err := db.Raw(`SELECT ('{"null_metadata":{"protocol":"p","sql_nulls":[]}}'::jsonb
 ->'null_metadata'-ARRAY['protocol','sql_nulls'])::text`).Row().Scan(&raw)
	require.Error(t, err, "legacy extracted-key/subtraction expression must not be regenerated")
	require.NoError(t, db.Raw(`SELECT (('{"null_metadata":{"protocol":"p","sql_nulls":[]}}'::jsonb
 ->'null_metadata')-ARRAY['protocol','sql_nulls'])::text`).Row().Scan(&raw))
	require.JSONEq(t, `{}`, raw)
	wikiMetadataTupleSeed(t, db)
	payload := wikiMetadataRetainTuple(t, db)
	var valid bool
	require.NoError(t, db.Raw("SELECT "+wikiPublishedNullMetadataValidSQL("p.payload")+
		" FROM (SELECT ?::jsonb AS payload) p", string(payload)).Row().Scan(&valid))
	require.True(t, valid, "the actual fixed factory must accept the server-captured seven flags")
}
