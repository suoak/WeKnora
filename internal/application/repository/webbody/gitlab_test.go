package webbody

import (
	"testing"

	"github.com/Tencent/WeKnora/internal/testutil/feishulegacy"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// Execute on an explicitly disposable PostgreSQL database. This is a candidate
// prefilter test; a positive row still needs the member issuer's live GitLab
// identity/selected-ref/content-version/config fence before any body output.
func TestGitLabPendingBodyRootlessDispatchPostgres(t *testing.T) {
	db, err := gorm.Open(postgres.Open(feishulegacy.PrivateDSN(t)), &gorm.Config{})
	require.NoError(t, err)
	testPendingWikiBodyReadiness(t, db)
	for _, statement := range []string{
		`ALTER TABLE knowledges ADD COLUMN metadata jsonb`,
		`ALTER TABLE knowledges ADD COLUMN file_hash text`,
		`ALTER TABLE knowledges ADD COLUMN file_path text`,
		`CREATE TABLE data_sources(id text,tenant_id bigint,knowledge_base_id text,type text,status ` +
			`text,legacy_access_state text,deleted_at timestamp,config jsonb)`,
		`CREATE TABLE knowledge_asset_lifecycles(tenant_id bigint,knowledge_id text,state text)`,
		`INSERT INTO data_sources VALUES('source',7,'kb','gitlab','active','active',NULL,'{}')`,
		`UPDATE knowledges SET channel='gitlab',file_hash='source-hash',file_path='stored-source',
 metadata='{"datasource_id":"source","external_id":"ordinary-candidate:doc",` +
			`"sink_external_id":"gitlab:project:main:file","sink_previous_id":"",` +
			`"sink_protocol":"ordinary-v1","gitlab_project_id":"12","gitlab_ref":"main",` +
			`"gitlab_path":"docs/file.md","gitlab_content_sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa` +
			`aaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}'`,
		`DELETE FROM knowledge_processing_spans WHERE kind='root'`,
		`UPDATE knowledge_processing_spans SET output='{"wiki_slot_owned":true}' WHERE ` +
			`name='postprocess'`,
		`INSERT INTO task_pending_ops VALUES(7,'source','receipt','ordinary_sink','source_accept',` +
			`'accepted',
 '{"tenant_id":7,"knowledge_base_id":"kb","datasource_id":"source","knowledge_id":"doc",` +
			`"external_id":"gitlab:project:main:file","previous_id":""}')`,
		`INSERT INTO task_pending_ops VALUES(7,'doc','document-doc','knowledge_dispatch',` +
			`'document:process','completed',
 '{"payload_version":1,"attempt_id":"immutable-dispatch-attempt","source_id":"source",` +
			`"external_id":"ordinary-candidate:doc","revision":"source-hash","task":{"tenant_id":7,` +
			`"knowledge_base_id":"kb","knowledge_id":"doc","file_path":"stored-source",` +
			`"dispatch_id":"document-doc","attempt":1}}')`,
	} {
		require.NoError(t, db.Exec(statement).Error)
	}
	predicate := PendingGitLabWikiPredicate("k")
	var ready bool
	require.NoError(t, db.Raw("SELECT EXISTS(SELECT 1 FROM knowledges k WHERE "+predicate+")").Scan(&ready).Error)
	require.True(t, ready, "native connector dispatch legitimately has completed stages without a root")
	for name, mutation := range map[string]string{
		"source revoked":        `UPDATE data_sources SET legacy_access_state='revoked'`,
		"source isolated":       `UPDATE data_sources SET legacy_access_state='hold'`,
		"source paused":         `UPDATE data_sources SET status='paused'`,
		"source deleted":        `UPDATE data_sources SET deleted_at=now()`,
		"source other tenant":   `UPDATE data_sources SET tenant_id=8`,
		"source other kb":       `UPDATE data_sources SET knowledge_base_id='other'`,
		"source unknown config": `UPDATE data_sources SET config=NULL`,
		"source wrong type":     `UPDATE data_sources SET type='confluence'`,
		"trashed asset":         `INSERT INTO knowledge_asset_lifecycles VALUES(7,'doc','trashed')`,
		"missing dispatch":      `DELETE FROM task_pending_ops WHERE scope='knowledge_dispatch'`,
		"unconfirmed dispatch":  `UPDATE task_pending_ops SET op='attention' WHERE scope='knowledge_dispatch'`,
		"old dispatch version": `UPDATE task_pending_ops SET payload=jsonb_set(payload,` +
			`'{revision}','"old"') WHERE scope='knowledge_dispatch'`,
		"old dispatch attempt": `UPDATE task_pending_ops SET payload=jsonb_set(payload,` +
			`'{task,attempt}','0') WHERE scope='knowledge_dispatch'`,
		"new attempt started": `INSERT INTO knowledge_processing_spans VALUES(` +
			`'doc',2,'stage','docreader','running','{}')`,
		"sink replaced": `UPDATE task_pending_ops SET payload=jsonb_set(payload,` +
			`'{knowledge_id}','"replacement"') WHERE scope='ordinary_sink'`,
		"sink unaccepted":     `UPDATE task_pending_ops SET op='pending' WHERE scope='ordinary_sink'`,
		"wiki slot not owned": `UPDATE knowledge_processing_spans SET output='{}' WHERE name='postprocess'`,
		"unfinished root if present": `INSERT INTO knowledge_processing_spans VALUES('doc',1,` +
			`'root','knowledge_processing','running','{}')`,
		"historical quarantine remains": `INSERT INTO task_pending_ops VALUES(7,'kb','doc',` +
			`'wiki_document_skip','wiki:document_skip','skipped',` +
			`'{"reason":"ordinary_version_superseded"}')`,
		"unknown channel": `UPDATE knowledges SET channel='confluence'`,
		"policy present":  `INSERT INTO knowledge_access_policies VALUES('doc')`,
		"not indexed":     `UPDATE chunks SET index_status='pending'`,
	} {
		t.Run(name, func(t *testing.T) {
			tx := db.Begin()
			require.NoError(t, tx.Error)
			defer tx.Rollback()
			require.NoError(t, tx.Exec(mutation).Error)
			var actual bool
			require.NoError(t,
				tx.Raw("SELECT EXISTS(SELECT 1 FROM knowledges k WHERE "+predicate+")").Scan(&actual).Error,
			)
			require.False(t, actual)
		})
	}
}
