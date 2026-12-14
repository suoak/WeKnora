package types

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type sourceAuthorityQueryLog struct {
	logger.Interface
	queries []string
}

func (l *sourceAuthorityQueryLog) Trace(_ context.Context, _ time.Time, sql func() (string, int64), _ error) {
	query, _ := sql()
	l.queries = append(l.queries, query)
}

// Exercise the actual authorization boundary repeatedly with the same context:
// fewer round trips must not cache a permission that survives a source change.
func TestAssetSourceAuthorityQueriesRemainCurrent(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			db := assetReadFixtureBackend(t, backend)
			for _, statement := range []string{
				`CREATE TABLE tenants(id BIGINT,status TEXT,deleted_at TIMESTAMP)`,
				`INSERT INTO tenants(id,status) VALUES(1,'active')`,
				`CREATE TABLE data_sources(id TEXT,knowledge_base_id TEXT,type TEXT,
legacy_access_state TEXT,deleted_at TIMESTAMP)`,
				`CREATE TABLE feishu_legacy_resources(knowledge_id TEXT,knowledge_base_id TEXT,state TEXT)`,
				`CREATE TABLE task_pending_ops(scope TEXT,scope_id TEXT)`,
				`UPDATE knowledges SET channel='web' WHERE id='live'`,
			} {
				require.NoError(t, db.Exec(statement).Error)
			}
			db = EnableLegacyReadGuards(db)
			log := &sourceAuthorityQueryLog{Interface: logger.Default}
			current := db.Session(&gorm.Session{Logger: log}).WithContext(context.Background())
			require.NoError(t, CheckKnowledgeSourceAuthority(current, "live", "kb"))
			// One revocation check plus one classification snapshot, independent
			// of how many candidates are hydrated by the caller.
			require.Len(t, log.queries, 2)
			require.True(t, strings.Contains(log.queries[1], "AS personal"))
			require.NoError(t, db.Exec(`INSERT INTO task_pending_ops VALUES(?,?)`,
				PersonalExactReceiptScope, "live").Error)
			require.ErrorIs(t, CheckKnowledgeSourceAuthority(current, "live", "kb"), ErrLegacySourceRestricted,
				"a pending exact receipt cannot serve document content")
			require.NoError(t, db.Exec(`DELETE FROM task_pending_ops WHERE scope_id='live'`).Error)
			require.NoError(t, CheckKnowledgeSourceAuthority(current, "live", "kb"))
			require.NoError(t, db.Exec(`INSERT INTO data_sources VALUES('source','kb','feishu','active',NULL)`).Error)
			require.NoError(t, db.Exec(`UPDATE knowledges SET metadata=? WHERE id='live'`,
				`{"datasource_id":"source"}`).Error)
			require.NoError(t, CheckKnowledgeSourceAuthority(current, "live", "kb"))
			require.NoError(t, db.Exec(`UPDATE data_sources SET legacy_access_state='revoked'`).Error)
			require.ErrorIs(t, CheckKnowledgeSourceAuthority(current, "live", "kb"), ErrLegacySourceRestricted)
			require.NoError(t, db.Exec(`UPDATE data_sources SET legacy_access_state='active'`).Error)
			require.NoError(t, CheckKnowledgeSourceAuthority(current, "live", "kb"))
			require.NoError(t, db.Exec(`INSERT INTO feishu_legacy_resources VALUES('live','kb','revoked')`).Error)
			require.ErrorIs(t, CheckKnowledgeSourceAuthority(current, "live", "kb"), ErrLegacySourceRestricted)
			require.NoError(t, db.Exec(`DELETE FROM feishu_legacy_resources WHERE knowledge_id='live'`).Error)
			require.NoError(t, db.Exec(`UPDATE knowledges SET channel='feishu_personal' WHERE id='live'`).Error)
			require.ErrorIs(t, CheckKnowledgeSourceAuthority(current, "live", "kb"), ErrLegacySourceRestricted,
				"personal content still requires a current serving proof")
			require.NoError(t, db.Exec(`UPDATE knowledges SET channel='web' WHERE id='live'`).Error)
			require.NoError(t, CheckKnowledgeSourceAuthority(current, "live", "kb"))
			require.NoError(t, db.Exec(`DROP TABLE task_pending_ops`).Error)
			require.Error(t, CheckKnowledgeSourceAuthority(current, "live", "kb"),
				"missing policy storage must fail closed")
		})
	}
}
