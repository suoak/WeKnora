//go:build prb_manifest_postgres

package repository_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	pgdriver "github.com/Tencent/WeKnora/internal/application/repository/retriever/postgres"
	fixture "github.com/Tencent/WeKnora/internal/testutil/prbmanifest"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func manifestRequest(kb string) types.PortalManifestRequest {
	return types.PortalManifestRequest{UserID: "alice", KeyID: 1, TenantID: 99, CallerTenantID: 1, KBID: kb, MaxDocuments: 9886}
}
func manifestRepo(t *testing.T, f *fixture.PostgresFixture) *repository.PortalPublishedManifestRepository {
	t.Helper()
	store, err := repository.NewPortalPublishedManifestRepository(f.DB)
	require.NoError(t, err)
	return store
}

func manifestGrant(t *testing.T, f *fixture.PostgresFixture, store types.PortalPublishedManifestStore) *access.PortalManifestGrant {
	t.Helper()
	r := &access.PortalManifestReader{Enabled: true, PublishedDefaults: true, MaxDocuments: 9886, Store: store, Employees: &repository.KnowHubPersonalUserVerifier{DB: f.DB}}
	base, err := access.NewPortalManifestDocumentBase(r, manifestFixtureMembers{f}, repository.NewTenantAPIKeyRepository(f.DB).(access.DocumentKeyScopeLookup), repository.NewKnowledgeBaseRepository(f.DB))
	require.NoError(t, err)
	r.Base = base
	g, err := r.Authorize(f.Context(), 99, "kb")
	require.NoError(t, err)
	return g
}

func TestPRBManifestPostgresExtensionCapabilities(t *testing.T) {
	f := fixture.Open(t)
	f.SeedKB(t, "kb", 1)
	f.Exec(t, `INSERT INTO chunks(id,tenant_id,knowledge_base_id,knowledge_id,content,chunk_index)
 VALUES ('positive',99,'kb',?,'我爱北京天安门',1),('negative',99,'kb',?,'上海外滩',2)`, fixture.Doc("kb", 1), fixture.Doc("kb", 1))
	f.Index(t)
	t.Run("halfvec", func(t *testing.T) {
		var distance float64
		require.NoError(t, f.DB.WithContext(t.Context()).Raw(`SELECT embedding <=> '[0,1,0]'::halfvec(3)
 FROM embeddings WHERE source_id='positive' AND vector_dims(embedding)=3`).Row().Scan(&distance))
		require.InDelta(t, 1, distance, 1e-6)
	})
	t.Run("bm25", func(t *testing.T) {
		var indexOK bool
		require.NoError(t, f.DB.WithContext(t.Context()).Raw(`SELECT i.indisvalid AND am.amname='bm25'
 FROM pg_index i JOIN pg_class c ON c.oid=i.indexrelid JOIN pg_am am ON am.oid=c.relam
 WHERE i.indexrelid='fixture_bm25'::regclass AND i.indrelid='embeddings'::regclass`).Row().Scan(&indexOK))
		require.True(t, indexOK)
	})
	t.Run("chinese_lindera", func(t *testing.T) {
		// Match a word inside an unspaced sentence, with an unrelated control.
		var hits []struct {
			SourceID string
			Score    float64
		}
		require.NoError(t, f.DB.WithContext(t.Context()).Raw(`SELECT source_id,paradedb.score(id) AS score
 FROM embeddings WHERE content ||| '北京' ORDER BY score DESC`).Scan(&hits).Error)
		require.Len(t, hits, 1)
		require.Equal(t, "positive", hits[0].SourceID)
		require.Positive(t, hits[0].Score)
	})
}

func TestPRBManifestPostgresOrdinaryPreTopK(t *testing.T) {
	f := fixture.Open(t)
	f.SeedKB(t, "kb", 2049)
	doc := fixture.Doc("kb", 1)
	f.Exec(t, "INSERT INTO chunks(id,tenant_id,knowledge_base_id,knowledge_id,content) VALUES('valid-chunk',99,'kb',?,'ordinary permitted')", doc)
	f.Exec(t, `INSERT INTO chunks(id,tenant_id,knowledge_base_id,knowledge_id,content,chunk_index)
 SELECT 'stale-'||n,99,'kb',?,'current canonical body',n FROM generate_series(1,300)n`, doc)
	f.Index(t)
	// More stale nearest neighbours than the old candidate pool; all have
	// plausible IDs but a noncanonical body. They must not consume final TopK.
	f.Exec(t, `UPDATE embeddings SET embedding='[0.9,0.1,0]'::halfvec WHERE source_id='valid-chunk'`)
	f.Exec(t, `UPDATE embeddings SET content='ordinary FORBIDDEN_CANARY' WHERE source_id LIKE 'stale-%'`)
	grant := manifestGrant(t, f, manifestRepo(t, f))
	engine := pgdriver.NewPostgresRetrieveEngineRepository(f.DB).(access.DocumentRetriever)
	for _, kind := range []types.RetrieverType{types.KeywordsRetrieverType, types.VectorRetrieverType} {
		t.Run(string(kind), func(t *testing.T) {
			groups, err := grant.Retrieve(f.Context(), engine, types.RetrieveParams{Query: "ordinary", Embedding: []float32{1, 0, 0}, RetrieverType: kind, TopK: 1, Threshold: -1})
			require.NoError(t, err)
			require.Len(t, groups, 1)
			require.Len(t, groups[0].Results, 1)
			require.Equal(t, "ordinary permitted", groups[0].Results[0].Content)
		})
	}
	_, err := grant.Retrieve(f.Context(), engine, types.RetrieveParams{Query: "ordinary", RetrieverType: types.KeywordsRetrieverType, KnowledgeIDs: []string{doc, "foreign"}, TopK: 1})
	require.Error(t, err)
	f.Exec(t, "UPDATE knowledges SET enable_status='disabled' WHERE id=?", doc)
	_, err = grant.Retrieve(f.Context(), engine, types.RetrieveParams{Query: "ordinary", RetrieverType: types.KeywordsRetrieverType, TopK: 1})
	require.Error(t, err)
}

func TestPRBManifestPostgresBoundaryDifferential(t *testing.T) {
	for _, n := range []int{0, 1, 256, 2048, 2049, 9886} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			f := fixture.Open(t)
			f.SeedKB(t, "kb", n)
			store := manifestRepo(t, f)
			req := manifestRequest("kb")
			ctx := f.Context()
			// The sealed stream retains ordered run/pass/fail events but no raw
			// errors. Check the deadline separately from other failure classes.
			stage := func(name string, verify func(*testing.T)) {
				t.Helper()
				if n != 9886 {
					verify(t)
					return
				}
				if !t.Run(name, verify) {
					t.FailNow()
				}
			}
			m, err := store.LoadPortalPublishedManifest(ctx, req)
			stage("load_deadline", func(t *testing.T) {
				require.False(t, errors.Is(err, context.DeadlineExceeded))
			})
			stage("load", func(t *testing.T) {
				require.NoError(t, err)
				require.NotNil(t, m)
			})
			stage("counts", func(t *testing.T) {
				require.EqualValues(t, n, m.LiveDocCount)
				require.EqualValues(t, n, m.ReadableDocCount)
			})
			stage("probe", func(t *testing.T) {
				probe, err := store.ProbePortalManifestSize(ctx, req)
				require.NoError(t, err)
				require.EqualValues(t, min(n, 2049), probe)
			})
			// Independent row oracle, not the manifest's count or list implementation.
			var oracle []string
			stage("oracle", func(t *testing.T) {
				require.NoError(t, f.DB.Raw(`SELECT id FROM knowledges
 WHERE knowledge_base_id='kb' AND tenant_id=99 AND deleted_at IS NULL AND type IN ('file','manual')
 AND parse_status='completed' AND enable_status='enabled' ORDER BY id`).Scan(&oracle).Error)
				require.Len(t, oracle, n)
			})
			for start := 0; start < len(oracle); start += 256 {
				ids := oracle[start:min(start+256, len(oracle))]
				checked, err := store.CheckPortalManifestDocuments(ctx, req, ids)
				stage("batch_deadline", func(t *testing.T) {
					require.False(t, errors.Is(err, context.DeadlineExceeded))
				})
				stage("batch", func(t *testing.T) {
					require.NoError(t, err)
					require.Equal(t, ids, checked.MatchedIDs)
				})
			}
			if n <= 2048 {
				old := repository.NewEnterpriseAccessRepository(f.DB)
				reader := access.NewEnterprisePublicReader(access.EnterprisePublicOptions{Enabled: true, PortalPublishedDefault: true}, old, &repository.KnowHubPersonalUserVerifier{DB: f.DB}, repository.NewChunkRepository(f.DB))
				grant, err := reader.Authorize(ctx, "kb")
				require.NoError(t, err)
				if n == 0 {
					require.Empty(t, grant.KnowledgeIDs())
				} else {
					require.Equal(t, oracle, grant.KnowledgeIDs())
				}
			} else if n == 2049 {
				_, err := repository.NewEnterpriseAccessRepository(f.DB).LoadPublishedDocumentReadSnapshot(ctx, "alice", 1, "kb")
				require.ErrorIs(t, err, types.ErrDocumentSnapshotBudgetExceeded)
			}
		})
	}
}

func TestPRBManifestPostgresPagingAndMatches(t *testing.T) {
	f := fixture.Open(t)
	f.SeedKB(t, "kb", 2049)
	store := manifestRepo(t, f)
	req := manifestRequest("kb")
	ctx := f.Context()
	seen := map[string]bool{}
	ids := []string{}
	for offset := 0; offset < 2100; offset += 100 {
		page, err := store.ReadPortalManifestMetadata(ctx, req, types.PortalManifestMetadataQuery{Kind: types.PortalManifestMetadataList, Offset: offset, Limit: 100})
		require.NoError(t, err)
		require.EqualValues(t, 2049, page.Total)
		for _, row := range page.Documents {
			require.False(t, seen[row.ID])
			seen[row.ID] = true
			ids = append(ids, row.ID)
		}
	}
	var oracle []string
	require.NoError(t, f.DB.Raw("SELECT id FROM knowledges WHERE knowledge_base_id='kb' ORDER BY id").Scan(&oracle).Error)
	require.Equal(t, oracle, ids)
	empty, err := store.ReadPortalManifestMetadata(ctx, req, types.PortalManifestMetadataQuery{Kind: types.PortalManifestMetadataList, Offset: 3000, Limit: 100})
	require.NoError(t, err)
	require.EqualValues(t, 2049, empty.Total)
	require.Empty(t, empty.Documents)
	doc := fixture.Doc("kb", 1)
	f.Exec(t, `INSERT INTO chunks(id,tenant_id,knowledge_base_id,knowledge_id,chunk_index,content) SELECT 'c-'||n,99,'kb',?,n,CASE WHEN n IN(2,4) THEN 'Needle ordinary' ELSE 'adjacent ordinary' END FROM generate_series(0,6)n`, doc)
	content, err := store.ReadPortalManifestContent(ctx, req, types.PortalManifestContentQuery{Kind: types.PortalManifestContentMatches, DocumentID: doc, Query: "needle", Limit: 100})
	require.NoError(t, err)
	require.EqualValues(t, 5, content.Total)
	got := []string{}
	for _, c := range content.Chunks {
		got = append(got, c.ID)
	}
	require.Equal(t, []string{"c-1", "c-2", "c-3", "c-4", "c-5"}, got)
	old := repository.NewChunkRepository(f.DB).(interface {
		ListReadableTextMatches(context.Context, uint64, string, string, string, int, int) ([]*types.Chunk, int64, error)
	})
	previous, total, err := old.ListReadableTextMatches(ctx, 99, doc, "kb", "needle", 0, 100)
	require.NoError(t, err)
	require.Equal(t, total, content.Total)
	oldIDs := []string{}
	for _, c := range previous {
		oldIDs = append(oldIDs, c.ID)
	}
	require.Equal(t, oldIDs, got)
}

func TestPRBManifestPostgresGuardedDifferential(t *testing.T) {
	f := fixture.Open(t)
	f.SeedKB(t, "kb", 4)
	ctx, req := f.Context(), manifestRequest("kb")
	old := repository.NewEnterpriseAccessRepository(f.DB)
	reader := access.NewEnterprisePublicReader(access.EnterprisePublicOptions{Enabled: true, PortalPublishedDefault: true}, old, &repository.KnowHubPersonalUserVerifier{DB: f.DB}, repository.NewChunkRepository(f.DB))
	store := manifestRepo(t, f)
	f.Exec(t, "UPDATE knowledges SET enable_status='disabled' WHERE id=?", fixture.Doc("kb", 2))
	f.Exec(t, "UPDATE knowledges SET parse_status='failed' WHERE id=?", fixture.Doc("kb", 3))
	f.Exec(t, "INSERT INTO knowledge_asset_lifecycles(tenant_id,knowledge_id,state) VALUES(99,?,'archived')", fixture.Doc("kb", 4))
	before, err := reader.Authorize(ctx, "kb")
	require.NoError(t, err)
	// Legacy public IDs also require the existing source and asset checks.
	var visible []string
	for _, id := range before.KnowledgeIDs() {
		if types.CheckAssetDocumentRead(f.DB.WithContext(ctx), id, "kb") == nil && types.CheckKnowledgeSourceAuthority(f.DB.WithContext(ctx), id, "kb") == nil {
			visible = append(visible, id)
		}
	}
	require.Equal(t, []string{fixture.Doc("kb", 1)}, visible)
	checked, err := store.CheckPortalManifestDocuments(ctx, req, visible)
	require.NoError(t, err)
	require.EqualValues(t, 4, checked.Manifest.LiveDocCount)
	require.EqualValues(t, len(visible), checked.Manifest.ReadableDocCount)
	require.Equal(t, visible, checked.MatchedIDs)
	for n := 2; n <= 4; n++ {
		partial, err := store.CheckPortalManifestDocuments(ctx, req, []string{visible[0], fixture.Doc("kb", n)})
		require.ErrorIs(t, err, access.ErrForbidden)
		require.Nil(t, partial)
	}
	f.Exec(t, "INSERT INTO knowledge_access_policies(knowledge_id,policy) VALUES(?,'deny')", fixture.Doc("kb", 2))
	_, err = reader.Authorize(ctx, "kb")
	require.ErrorIs(t, err, access.ErrForbidden)
	_, err = store.LoadPortalPublishedManifest(ctx, req)
	require.ErrorIs(t, err, access.ErrForbidden)
	f.Exec(t, "DELETE FROM knowledge_access_policies")
	f.Exec(t, `UPDATE knowledges SET metadata='{"datasource_id":"source"}' WHERE id=?`, visible[0])
	f.Exec(t, "INSERT INTO data_sources(id,tenant_id,knowledge_base_id,legacy_access_state) VALUES('source',99,'kb','revoked')")
	require.ErrorIs(t, types.CheckKnowledgeSourceAuthority(f.DB.WithContext(ctx), visible[0], "kb"), types.ErrLegacySourceRestricted)
	_, err = store.CheckPortalManifestDocuments(ctx, req, visible)
	require.ErrorIs(t, err, access.ErrForbidden)
}

func TestPRBManifestPostgresIntegrityAndOrdinaryNegatives(t *testing.T) {
	for _, scenario := range []string{"missing_epoch", "bad_epoch", "tenant", "chunk_owner", "disabled_deny", "failed_deny", "nonordinary_deny", "archived", "source_revoked", "private", "evaluation", "exact_without_receipt", "mixed_ids", "empty_ids"} {
		t.Run(scenario, func(t *testing.T) {
			f := fixture.Open(t)
			f.SeedKB(t, "kb", 2049)
			doc := fixture.Doc("kb", 1)
			store := manifestRepo(t, f)
			req := manifestRequest("kb")
			ctx := f.Context()
			switch scenario {
			case "missing_epoch":
				f.Exec(t, "DELETE FROM document_access_epochs WHERE knowledge_id=?", doc)
			case "bad_epoch":
				f.Exec(t, "UPDATE document_access_epochs SET incarnation='bad',generation=0 WHERE knowledge_id=?", doc)
			case "tenant":
				f.Exec(t, "UPDATE knowledges SET tenant_id=100 WHERE id=?", doc)
			case "chunk_owner":
				f.Exec(t, "INSERT INTO chunks(id,tenant_id,knowledge_base_id,knowledge_id) VALUES('foreign',100,'kb',?)", doc)
			case "disabled_deny", "failed_deny", "nonordinary_deny":
				column, value := "enable_status", "disabled"
				if scenario == "failed_deny" {
					column, value = "parse_status", "failed"
				}
				if scenario == "nonordinary_deny" {
					column, value = "type", "url"
				}
				f.Exec(t, "UPDATE knowledges SET "+column+"=? WHERE id=?", value, doc)
				f.Exec(t, "INSERT INTO knowledge_access_policies(knowledge_id,policy) VALUES(?,'deny')", doc)
			case "archived":
				f.Exec(t, "INSERT INTO knowledge_asset_lifecycles(tenant_id,knowledge_id,state) VALUES(99,?,'archived')", doc)
			case "source_revoked":
				f.Exec(t, "INSERT INTO data_sources(id,tenant_id,knowledge_base_id,legacy_access_state) VALUES('source',99,'kb','revoked')")
			case "private":
				f.Exec(t, "INSERT INTO feishu_private_kbs VALUES('kb','alice',99)")
			case "evaluation":
				f.Exec(t, "INSERT INTO evaluation_runs VALUES('evaluation',99,'kb')")
			case "exact_without_receipt":
				f.Exec(t, "INSERT INTO task_pending_ops(scope,scope_id) VALUES('personal_exact_receipt_v1',?)", doc)
			}
			ids := []string{fixture.Doc("kb", 2049), doc}
			if scenario == "mixed_ids" {
				ids = append(ids, "foreign")
			}
			if scenario == "empty_ids" {
				ids = nil
			}
			checked, err := store.CheckPortalManifestDocuments(ctx, req, ids)
			require.ErrorIs(t, err, access.ErrForbidden)
			require.Nil(t, checked)
		})
	}
}

type manifestFinalBarrier struct {
	*repository.PortalPublishedManifestRepository
	read, committed chan struct{}
}

func (s *manifestFinalBarrier) ReadPortalManifestContent(ctx context.Context, r types.PortalManifestRequest, q types.PortalManifestContentQuery) (*types.PortalManifestContentPageResult, error) {
	p, err := s.PortalPublishedManifestRepository.ReadPortalManifestContent(ctx, r, q)
	if err == nil {
		close(s.read)
		select {
		case <-s.committed:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return p, err
}

type manifestFixtureMembers struct{ f *fixture.PostgresFixture }

func (m manifestFixtureMembers) GetMembership(ctx context.Context, user string, tenant uint64) (*types.TenantMember, error) {
	return repository.NewTenantMemberRepository(m.f.DB).Get(ctx, user, tenant)
}

func TestPRBManifestPostgresFreshFinalCommitBarrier(t *testing.T) {
	for _, tc := range []struct{ name, change string }{
		{"touch", "UPDATE tenant_api_keys SET last_used_at=now(),updated_at=now(),name='renamed' WHERE id=1"},
		{"maintenance", "UPDATE tenant_members SET updated_at=now(); UPDATE users SET updated_at=now(); UPDATE api_key_tenant_scopes SET kb_scope_mode=kb_scope_mode"},
		{"rotate", "UPDATE tenant_api_keys SET key_hash=repeat('b',64) WHERE id=1"},
		{"revoke", "UPDATE tenant_api_keys SET revoked_at=now() WHERE id=1"},
		{"expire", "UPDATE tenant_api_keys SET expires_at=now()-interval '1 second' WHERE id=1"},
		{"permissions", `UPDATE tenant_api_keys SET capabilities='["retrieve"]' WHERE id=1`},
		{"scope", "UPDATE api_key_tenant_scopes SET kb_scope_mode='selected' WHERE api_key_id=1"},
		{"mode", "UPDATE tenant_api_keys SET personal_scope_mode='fixed' WHERE id=1"},
		{"member", "DELETE FROM tenant_members WHERE user_id='alice'"},
		{"unpublish", "UPDATE tenant_portal_configs SET status='draft' WHERE tenant_id=99"},
		{"source", "INSERT INTO data_sources(id,tenant_id,knowledge_base_id,legacy_access_state) VALUES('s',99,'kb','revoked')"},
		{"archive", "INSERT INTO knowledge_asset_lifecycles(tenant_id,knowledge_id,state) VALUES(99,'kb-d-00001','archived')"},
		{"policy", "INSERT INTO knowledge_access_policies(knowledge_id,policy) VALUES('kb-d-00001','deny')"},
		{"epoch", "UPDATE document_access_epochs SET generation=generation+1"},
		{"replace", "DELETE FROM knowledges WHERE id='kb-d-00002'; INSERT INTO knowledges(id,tenant_id,knowledge_base_id) VALUES('new',99,'kb')"},
		{"recreate", "CREATE TEMP TABLE saved AS SELECT * FROM knowledges WHERE id='kb-d-00002'; DELETE FROM knowledges WHERE id='kb-d-00002'; INSERT INTO knowledges SELECT * FROM saved; DROP TABLE saved"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testManifestFinalCommit(t, tc.change, tc.name == "touch" || tc.name == "maintenance")
		})
	}
}

func testManifestFinalCommit(t *testing.T, change string, benign bool) {
	f := fixture.Open(t)
	f.SeedKB(t, "kb", 2)
	doc := fixture.Doc("kb", 1)
	f.Exec(t, "INSERT INTO chunks(id,tenant_id,knowledge_base_id,knowledge_id) VALUES('chunk',99,'kb',?)", doc)
	store := &manifestFinalBarrier{PortalPublishedManifestRepository: manifestRepo(t, f), read: make(chan struct{}), committed: make(chan struct{})}
	reader := &access.PortalManifestReader{Enabled: true, PublishedDefaults: true, MaxDocuments: 9886, Store: store, Employees: &repository.KnowHubPersonalUserVerifier{DB: f.DB}}
	keys := repository.NewTenantAPIKeyRepository(f.DB).(access.DocumentKeyScopeLookup)
	base, err := access.NewPortalManifestDocumentBase(reader, manifestFixtureMembers{f}, keys, repository.NewKnowledgeBaseRepository(f.DB))
	require.NoError(t, err)
	reader.Base = base
	grant, err := reader.Authorize(f.Context(), 99, "kb")
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(f.Context(), 10*time.Second)
	defer cancel()
	pool, err := f.DB.DB()
	require.NoError(t, err)
	writer, err := pool.Conn(ctx)
	require.NoError(t, err)
	defer writer.Close()
	type result struct {
		page *types.PortalManifestContentPageResult
		err  error
	}
	done := make(chan result, 1)
	go func() { page, err := grant.ReadDocumentPage(ctx, doc, 0, 20); done <- result{page, err} }()
	select {
	case <-store.read:
	case got := <-done:
		t.Fatalf("content read failed before commit barrier: %T", got.err)
	case <-ctx.Done():
		t.Fatal("content read barrier timed out")
	}
	// The reserved connection cannot also have served the content transaction.
	// Commit the change before allowing the final transaction to start.
	_, err = writer.ExecContext(ctx, change)
	close(store.committed)
	require.NoError(t, err)
	got := <-done
	require.NoError(t, ctx.Err())
	if benign {
		require.NoError(t, got.err)
		require.Len(t, got.page.Chunks, 1)
		require.NoError(t, grant.Revalidate(ctx))
		require.NoError(t, grant.MatchesDocuments(ctx, []string{doc}))
	} else {
		require.Error(t, got.err)
		require.Nil(t, got.page)
		require.Error(t, grant.Revalidate(ctx))
		require.Error(t, grant.MatchesDocuments(ctx, []string{doc}))
	}
}

func TestPRBManifestPostgresCancellationReleasesConnection(t *testing.T) {
	f := fixture.Open(t)
	f.SeedKB(t, "kb", 1)
	store := manifestRepo(t, f)
	pool, err := f.DB.DB()
	require.NoError(t, err)
	ctx, stop := context.WithTimeout(f.Context(), 5*time.Second)
	defer stop()
	tx, err := pool.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, "LOCK TABLE tenant_api_keys IN ACCESS EXCLUSIVE MODE")
	require.NoError(t, err)
	read, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := store.LoadPortalPublishedManifest(read, manifestRequest("kb")); done <- err }()
	// Wait for the actual blocked statement, never a guessed sleep.
	require.Eventually(t, func() bool {
		var blocked bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_locks WHERE relation='tenant_api_keys'::regclass AND NOT granted)`).Scan(&blocked)
		return err == nil && blocked
	}, 800*time.Millisecond, 5*time.Millisecond)
	cancel()
	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(500 * time.Millisecond):
		t.Fatal("canceled query did not return")
	}
	require.Eventually(t, func() bool { return pool.Stats().InUse == 1 }, time.Second, 5*time.Millisecond)
	require.NoError(t, tx.Rollback())
	_, err = store.LoadPortalPublishedManifest(ctx, manifestRequest("kb"))
	require.NoError(t, err)
}
