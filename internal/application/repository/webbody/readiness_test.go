package webbody

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/testutil/feishulegacy"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestPendingWikiBodyReadiness(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "body.db")), &gorm.Config{})
	require.NoError(t, err)
	testPendingWikiBodyReadiness(t, db)
}

func TestPendingWikiBodyReadinessPostgres(t *testing.T) {
	db, err := gorm.Open(postgres.Open(feishulegacy.PrivateDSN(t)), &gorm.Config{})
	require.NoError(t, err)
	testPendingWikiBodyReadiness(t, db)
}

func testPendingWikiBodyReadiness(t *testing.T, db *gorm.DB) {
	pool, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = pool.Close() })
	for _, sql := range []string{
		`CREATE TABLE knowledges(id text,tenant_id bigint,knowledge_base_id text,parse_status text,
 pending_subtasks_count int,enable_status text,deleted_at timestamp,type text,channel text,` +
			`summary_status text,title text)`,
		`CREATE TABLE knowledge_access_policies(knowledge_id text)`,
		`CREATE TABLE knowledge_processing_spans(knowledge_id text,attempt int,kind text,name text,` +
			`status text,output jsonb)`,
		`CREATE TABLE task_pending_ops(tenant_id bigint,scope_id text,dedup_key text,scope text,` +
			`task_type text,op text,payload jsonb)`,
		`CREATE TABLE chunks(id text,knowledge_id text,tenant_id bigint,knowledge_base_id text,` +
			`deleted_at timestamp,
 is_enabled bool,chunk_type text,index_status text,content text,context_header text)`,
		`CREATE TABLE embeddings(knowledge_id text,knowledge_base_id text,chunk_id text,source_id ` +
			`text,source_type int,
 is_enabled bool,embedding text,dimension int,content text)`,
		`INSERT INTO knowledges VALUES('doc',7,'kb','finalizing',1,'enabled',NULL,'file','web',` +
			`'completed','Title')`,
		`INSERT INTO knowledge_processing_spans VALUES('doc',1,'root','knowledge_processing','done',` +
			`'{"wiki_slot_owned":true}')`,
		`INSERT INTO task_pending_ops VALUES(7,'kb','doc','knowledge_base','wiki:ingest','ingest',` +
			`'{"knowledge_id":"doc","op":"ingest","attempt":1}')`,
		`INSERT INTO chunks VALUES('chunk','doc',7,'kb',NULL,true,'text','ready','current body','')`,
		`INSERT INTO embeddings VALUES('doc','kb','chunk','chunk',0,true,'vector',3,'current body')`,
	} {
		require.NoError(t, db.Exec(sql).Error)
	}
	for _, stage := range []string{"docreader", "chunking", "embedding", "postprocess"} {
		require.NoError(t, db.Exec(
			`INSERT INTO knowledge_processing_spans VALUES('doc',1,'stage',?,'done','{}')`, stage,
		).Error)
	}
	predicate := PendingWikiPredicate("k")
	if db.Name() == "sqlite" {
		// Execute the same fence, changing only PostgreSQL string/cast syntax.
		predicate = strings.ReplaceAll(predicate, "root.attempt::text", "CAST(root.attempt AS TEXT)")
		predicate = strings.ReplaceAll(predicate, "E'\\n\\n'", "char(10)||char(10)")
		predicate = strings.ReplaceAll(predicate, "E'\\n'", "char(10)")
		predicate = strings.ReplaceAll(predicate, "btrim(", "trim(")
		predicate = strings.ReplaceAll(
			predicate, "root.output->>'wiki_slot_owned'='true'", "root.output->>'wiki_slot_owned'=1",
		)
	}
	probe := func(t *testing.T, expected bool) {
		t.Helper()
		var ready bool
		require.NoError(t, db.Raw("SELECT EXISTS(SELECT 1 FROM knowledges k WHERE "+predicate+")").Scan(&ready).Error)
		require.Equal(t, expected, ready)
	}
	probe(t, true)
	for name, mutation := range map[string]string{
		"old attempt": `UPDATE task_pending_ops SET payload='` +
			`{"knowledge_id":"doc","op":"ingest","attempt":0}'`,
		"new attempt": `INSERT INTO knowledge_processing_spans VALUES('doc',2,'root',` +
			`'knowledge_processing','running','{}')`,
		"unknown attempt": `UPDATE task_pending_ops SET payload='{"knowledge_id":"doc",` +
			`"op":"ingest","attempt":"unknown"}'`,
		"other owner":        `UPDATE task_pending_ops SET tenant_id=8`,
		"other pending":      `UPDATE knowledges SET pending_subtasks_count=2`,
		"unfinished summary": `UPDATE knowledges SET summary_status='processing'`,
		"explicit policy":    `INSERT INTO knowledge_access_policies VALUES('doc')`,
		"superseded": `INSERT INTO task_pending_ops VALUES(7,'kb','doc',` +
			`'wiki_document_skip','wiki:document_skip','skipped','{}')`,
		"parked":          `UPDATE task_pending_ops SET scope='wiki_skipped_ops'`,
		"personal":        `UPDATE knowledges SET channel='feishu_personal'`,
		"unknown channel": `UPDATE knowledges SET channel='unknown'`,
		"disabled":        `UPDATE knowledges SET enable_status='disabled'`,
		"missing stage":   `DELETE FROM knowledge_processing_spans WHERE name='chunking'`,
		"failed stage":    `UPDATE knowledge_processing_spans SET status='failed' WHERE name='embedding'`,
		"unfinished enrichment": `INSERT INTO knowledge_processing_spans VALUES('doc',1,'subspan',` +
			`'postprocess.summary','running','{}')`,
		"stale index":       `UPDATE embeddings SET content='old body'`,
		"wrong source":      `UPDATE embeddings SET source_id='old-chunk'`,
		"not ready":         `UPDATE chunks SET index_status='pending'`,
		"missing index":     `DELETE FROM embeddings`,
		"missing vector":    `UPDATE embeddings SET embedding=NULL`,
		"wrong chunk owner": `UPDATE chunks SET tenant_id=8`,
	} {
		t.Run(name, func(t *testing.T) {
			tx := db.Begin()
			require.NoError(t, tx.Error)
			defer tx.Rollback()
			require.NoError(t, tx.Exec(mutation).Error)
			var ready bool
			require.NoError(t,
				tx.Raw("SELECT EXISTS(SELECT 1 FROM knowledges k WHERE "+predicate+")").Scan(&ready).Error,
			)
			require.False(t, ready)
		})
	}
	// A Wiki worker's progress must not poison independently finished parsing.
	require.NoError(t, db.Exec(`INSERT INTO knowledge_processing_spans VALUES('doc',1,'subspan',`+
		`'postprocess.wiki','running','{}')`).Error)
	probe(t, true)
}
