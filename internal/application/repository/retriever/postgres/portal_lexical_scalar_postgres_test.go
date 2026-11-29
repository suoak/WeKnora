package postgres

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/testutil/feishulegacy"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	pgdriver "gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func lexicalScalarNativeFixture(t *testing.T) (*gorm.DB, *pgRepository) {
	t.Helper()
	db, err := gorm.Open(pgdriver.Open(feishulegacy.PrivateDSN(t)), &gorm.Config{Logger: logger.Discard})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pool.Close()) })
	require.NoError(
		t,
		db.Exec(`CREATE TABLE knowledge_bases(id text PRIMARY KEY,tenant_id bigint,deleted_at timestamptz);
CREATE TABLE feishu_private_kbs(kb_id text PRIMARY KEY,owner_id text);
CREATE TABLE embeddings(id bigint PRIMARY KEY,knowledge_base_id text,knowledge_id text);
INSERT INTO knowledge_bases VALUES('public',1,NULL),('private-a',1,NULL),('private-b',1,NULL),('foreign',2,NULL);
INSERT INTO feishu_private_kbs VALUES('private-a','owner-a'),('private-b','other-owner');
INSERT INTO embeddings VALUES(-9223372036854775808,'public','doc'),(-10,'public','doc'),(-2,'public','doc'),
 (0,'public','doc'),(2,'public','doc'),(10,'public','doc'),(9223372036854775807,'public','doc'),
 (3,'public','other-doc'),(42,'private-a','private-doc'),
 (77,'private-b','other-private'),(99,'foreign','foreign-doc');`).Error,
	)
	db = types.EnablePrivateKBGuards(types.EnableLegacyReadGuards(db))
	return db, &pgRepository{db: db}
}

func lexicalScalarNativeCompare(t *testing.T, r *pgRepository, ctx context.Context, tenant uint64,
	params types.RetrieveParams, observer *PortalLexicalScalarObserver,
) (string, []interface{}) {
	t.Helper()
	where := "content ||| $1"
	vars := []interface{}{"synthetic-query"}
	oldWhere, oldVars, err := r.portalLexicalSearchScope(ctx, tenant, where, vars, params)
	require.NoError(t, err)
	newWhere, newVars, err := r.portalLexicalSearchScope(
		WithPortalLexicalScalarTransport(ctx, observer),
		tenant,
		where,
		vars,
		params,
	)
	require.NoError(t, err)
	require.Equal(t, oldWhere, newWhere, "same final scope/ranking filter text")
	require.Equal(t, oldVars, newVars, "same complete numerically sorted scalar set and bind order")
	return newWhere, newVars
}

func TestPortalLexicalScalarNativeSignedIDsAndActualPrivateGuards(t *testing.T) {
	_, r := lexicalScalarNativeFixture(t)
	const extremes = "{-9223372036854775808,-10,-2,0,2,10,9223372036854775807}"
	for _, tc := range []struct {
		name, user string
		tenant     uint64
		kbs, docs  []string
		want       string
		count      int
	}{
		{"public", "", 1, []string{"public"}, []string{"doc"}, extremes, 7},
		{"owner-private", "owner-a", 1, []string{"private-a"}, nil, "{42}", 1},
		{"other-private", "other-owner", 1, []string{"private-a"}, nil, "", 0},
		{"public-no-owner", "", 1, []string{"private-a"}, nil, "", 0},
		{"tenant-isolation", "owner-a", 2, []string{"public"}, nil, "", 0},
		{"doc-isolation", "owner-a", 1, []string{"public"}, []string{"other-doc"}, "{3}", 1},
		{"literal-doc-bind", "owner-a", 1, []string{"public"}, []string{"doc' OR 1=1 --"}, "", 0},
		{
			name: "mixed-group", user: "owner-a", tenant: 1,
			kbs:  []string{"public", "private-a", "private-b", "foreign"},
			docs: []string{"other-doc", "private-doc", "other-private", "foreign-doc"},
			want: "{3,42}", count: 2,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			observer := NewPortalLexicalScalarObserver()
			where, vars := lexicalScalarNativeCompare(t, r, lexicalScalarTestContext(tc.user), tc.tenant,
				types.RetrieveParams{KnowledgeBaseIDs: tc.kbs, KnowledgeIDs: tc.docs}, observer)
			if tc.count == 0 {
				require.Contains(t, where, "AND FALSE")
				require.Len(t, vars, 1)
			} else {
				require.Equal(t, tc.want, vars[1])
			}
			value := observer.Snapshot()
			require.EqualValues(t, 1, value.Successes)
			require.EqualValues(t, tc.count, value.MaterializedIDs)
			require.EqualValues(t, len(tc.want), value.ScalarBytes)
		})
	}
}

func TestPortalLexicalScalarNativeExactCapAndOverflowRetainWholeScope(t *testing.T) {
	db, r := lexicalScalarNativeFixture(t)
	require.NoError(t, db.Exec("TRUNCATE embeddings").Error)
	require.NoError(
		t,
		db.Exec(
			"INSERT INTO embeddings SELECT n,'public','doc' FROM generate_series(1,?)n",
			maxPortalLexicalCandidateIDs,
		).Error,
	)
	params := types.RetrieveParams{KnowledgeBaseIDs: []string{"public"}, KnowledgeIDs: []string{"doc"}}
	observer := NewPortalLexicalScalarObserver()
	where, _ := lexicalScalarNativeCompare(t, r, context.Background(), 1, params, observer)
	require.Contains(t, where, "term_set")
	require.EqualValues(t, maxPortalLexicalCandidateIDs, observer.Snapshot().MaterializedIDs)
	require.Zero(t, observer.Snapshot().Overflows)
	require.NoError(t, db.Exec("INSERT INTO embeddings VALUES(?,'public','doc'),(?,'public','doc')",
		maxPortalLexicalCandidateIDs+1, maxPortalLexicalCandidateIDs+2).Error)
	observer = NewPortalLexicalScalarObserver()
	where, vars := lexicalScalarNativeCompare(t, r, context.Background(), 1, params, observer)
	require.NotContains(t, where, "term_set", "overflow cannot sample or truncate the original corpus")
	require.Contains(t, where, "knowledge_base_id IN")
	require.Contains(t, where, "knowledge_id IN")
	require.Equal(t, []interface{}{"synthetic-query", "public", "doc"}, vars)
	require.EqualValues(t, maxPortalLexicalCandidateIDs+1, observer.Snapshot().MaterializedIDs,
		"counter reports bounded materialization, not the larger full corpus cardinality")
	require.EqualValues(t, 1, observer.Snapshot().Overflows)
	require.Zero(t, observer.Snapshot().ScalarBytes)
}

func TestPortalLexicalScalarNativeNextCallSeesCommittedChangesWithoutCache(t *testing.T) {
	db, r := lexicalScalarNativeFixture(t)
	params := types.RetrieveParams{KnowledgeBaseIDs: []string{"private-a"}}
	observer := NewPortalLexicalScalarObserver()
	ctx := WithPortalLexicalScalarTransport(lexicalScalarTestContext("owner-a"), observer)
	_, vars, err := r.portalLexicalSearchScope(ctx, 1, "needle", nil, params)
	require.NoError(t, err)
	require.Equal(t, "{42}", vars[0])
	committed := make(chan error, 1)
	go func() { committed <- db.Exec("INSERT INTO embeddings VALUES(43,'private-a','private-doc')").Error }()
	require.NoError(t, <-committed)
	_, vars, err = r.portalLexicalSearchScope(ctx, 1, "needle", nil, params)
	require.NoError(t, err)
	require.Equal(t, "{42,43}", vars[0], "a repeated context does not carry a cached ID set")
	require.NoError(t, db.Exec("UPDATE feishu_private_kbs SET owner_id='other-owner' WHERE kb_id='private-a'").Error)
	where, vars, err := r.portalLexicalSearchScope(ctx, 1, "needle", nil, params)
	require.NoError(t, err)
	require.Contains(t, where, "AND FALSE", "the next statement re-evaluates the actual private-owner predicate")
	require.Empty(t, vars)
	require.EqualValues(t, 3, observer.Snapshot().Successes)
	require.EqualValues(t, 3, observer.Snapshot().MaterializedIDs)
}
