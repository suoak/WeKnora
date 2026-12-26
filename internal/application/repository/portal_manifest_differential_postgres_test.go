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
			m, err := store.LoadPortalPublishedManifest(ctx, req)
			require.NoError(t, err)
			require.EqualValues(t, n, m.LiveDocCount)
			require.EqualValues(t, n, m.ReadableDocCount)
			probe, err := store.ProbePortalManifestSize(ctx, req)
			require.NoError(t, err)
			require.EqualValues(t, min(n, 2049), probe)
			// Independent row oracle, not the manifest's count or list implementation.
			var oracle []string
			require.NoError(t, f.DB.Raw(`SELECT id FROM knowledges WHERE knowledge_base_id='kb' AND tenant_id=99 AND deleted_at IS NULL AND type IN ('file','manual') AND parse_status='completed' AND enable_status='enabled' ORDER BY id`).Scan(&oracle).Error)
			require.Len(t, oracle, n)
			for start := 0; start < len(oracle); start += 256 {
				ids := oracle[start:min(start+256, len(oracle))]
				checked, err := store.CheckPortalManifestDocuments(ctx, req, ids)
				require.NoError(t, err)
				require.Equal(t, ids, checked.MatchedIDs)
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

func TestPRBManifestPostgresIntegrityAndOrdinaryNegatives(t *testing.T) {
	for _, scenario := range []string{"missing_epoch", "bad_epoch", "tenant", "chunk_owner", "disabled_deny", "failed_deny", "nonordinary_deny", "archived", "source_revoked", "private", "evaluation", "exact_without_receipt", "mixed_ids", "empty_ids"} {
		t.Run(scenario, func(t *testing.T) {
			f := fixture.Open(t)
			f.SeedKB(t, "kb", 1)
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
			ids := []string{doc}
			if scenario == "mixed_ids" {
				ids = append(ids, "foreign")
			}
			if scenario == "empty_ids" {
				ids = nil
			}
			checked, err := store.CheckPortalManifestDocuments(ctx, req, ids)
			require.Error(t, err)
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
	f := fixture.Open(t)
	f.SeedKB(t, "kb", 1)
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
	done := make(chan error, 1)
	go func() { _, err := grant.ReadDocumentPage(ctx, doc, 0, 20); done <- err }()
	select {
	case <-store.read:
	case err := <-done:
		t.Fatalf("content read failed before commit barrier: %T", err)
	case <-ctx.Done():
		t.Fatal("content read barrier timed out")
	}
	// The content transaction is already closed. A second pooled connection
	// commits revocation before the grant's new final transaction can start.
	_, err = writer.ExecContext(ctx, "INSERT INTO knowledge_access_policies(knowledge_id,policy) VALUES($1,'deny')", doc)
	require.NoError(t, err)
	close(store.committed)
	err = <-done
	require.Error(t, err)
	require.True(t, errors.Is(err, access.ErrForbidden))
}
