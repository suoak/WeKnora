package postgres_test

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	pgdriver "github.com/Tencent/WeKnora/internal/application/repository/retriever/postgres"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func exerciseWebEvaluationCandidates(ctx context.Context, t *testing.T, db *gorm.DB,
	ws *access.WebWorkspaceAccess, shared *access.WebTextTarget,
) {
	t.Helper()
	store := repository.NewEnterpriseAccessRepository(db)
	union, err := access.NewWebTextTargetUnion(shared)
	require.NoError(t, err)
	driver := pgdriver.NativeWebCanonicalRepository(pgdriver.NewPostgresRetrieveEngineRepository(db))
	require.NotNil(t, driver)
	params := access.WebDocumentRankParams{Query: "needle", Keyword: true, Limit: 1}
	before, _, err := driver.RankWebDocuments(ctx, union, params)
	require.NoError(t, err)
	require.Len(t, before, 1)
	// Old evaluation libraries can retain type=document. History, rather than
	// the presentation type, must exclude them before the candidate cap.
	require.NoError(t, db.Exec(`INSERT INTO knowledge_bases
(id,name,tenant_id,creator_id,type,embedding_model_id,summary_model_id)
SELECT 'aaa-evaluation-'||n,'synthetic',3,'sharer','document','synthetic','synthetic'
FROM generate_series(1,129) n`).Error)
	require.NoError(t, db.Exec(`INSERT INTO kb_shares(id,knowledge_base_id,organization_id,shared_by_user_id,
source_tenant_id,permission) SELECT id,id,'org','sharer',3,'viewer' FROM knowledge_bases
WHERE id LIKE 'aaa-evaluation-%'`).Error)
	insertRuns := `INSERT INTO evaluation_runs(tenant_id,id,fingerprint,state,control,stage,config_json,
kb_id,total,step_budget,created_at,updated_at)
SELECT tenant_id,'test-evaluation-'||id,'synthetic','completed','run','completed','{}',id,1,2,now(),now()
FROM knowledge_bases WHERE id LIKE 'aaa-evaluation-%' OR id='shared'`
	require.NoError(t, db.Exec(insertRuns).Error)
	rows, more, err := store.ListWebSharedCandidates(ctx, ws, 2, "", 1)
	require.NoError(t, err)
	require.Empty(t, rows)
	require.False(t, more, "isolated evaluation candidates must not consume the catalog cap")
	after, _, _ := driver.RankWebDocuments(ctx, union, params)
	require.Empty(t, after, "retained evaluation history invalidates a previously issued rank target")
	require.NoError(t, db.Exec("DELETE FROM evaluation_runs WHERE id='test-evaluation-shared'").Error)
	rows, more, err = store.ListWebSharedCandidates(ctx, ws, 2, "", 1)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "shared", rows[0].ID)
	require.False(t, more, "129 isolated preceding KBs cannot starve the healthy share")
	restored, _, err := driver.RankWebDocuments(ctx, union, params)
	require.NoError(t, err)
	require.Len(t, restored, 1)
}
