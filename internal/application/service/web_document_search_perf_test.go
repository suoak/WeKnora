package service

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	fixture "github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestWebDocumentPreviewProofCostBounded(t *testing.T) {
	// Hide the optional Web page method to measure the unchanged general reader.
	type legacyChunks struct{ interfaces.ChunkRepository }
	measurements := map[bool]map[int]int64{false: {}, true: {}}
	for _, legacy := range []bool{true, false} {
		for _, count := range []int{1, 40} {
			t.Run(fmt.Sprintf("legacy=%t/chunks=%d", legacy, count), func(t *testing.T) {
				f, a, _ := newWebClockFixture(t)
				if legacy {
					a.chunks = legacyChunks{a.chunks}
				}
				for n := 1; n < count; n++ {
					require.NoError(t, f.DB.Exec(`INSERT INTO chunks
(id,chunk_index,tenant_id,knowledge_base_id,knowledge_id,content,source_content,content_revision,index_status,
last_editor_id,context_header,is_enabled,start_at,end_at,pre_chunk_id,next_chunk_id,chunk_type,
parent_chunk_id,image_info,video_info,relation_chunks,indirect_relation_chunks,metadata,tag_id,status,
content_hash,flags,created_at,updated_at,deleted_at)
SELECT ?,?,tenant_id,knowledge_base_id,knowledge_id,content,source_content,content_revision,index_status,
last_editor_id,context_header,is_enabled,start_at,end_at,pre_chunk_id,next_chunk_id,chunk_type,
parent_chunk_id,image_info,video_info,relation_chunks,indirect_relation_chunks,metadata,tag_id,status,
content_hash,flags,created_at,updated_at,deleted_at
FROM chunks WHERE id='public-doc-chunk'`, fmt.Sprintf("perf-chunk-%d", n), n).Error)
				}
				var queries atomic.Int64
				observe := func(*gorm.DB) { queries.Add(1) }
				require.NoError(t, f.DB.Callback().Query().After("gorm:query").Register("web_perf_count", observe))
				require.NoError(t, f.DB.Callback().Row().After("gorm:row").Register("web_perf_count", observe))
				t.Cleanup(func() {
					_ = f.DB.Callback().Query().Remove("web_perf_count")
					_ = f.DB.Callback().Row().Remove("web_perf_count")
				})
				preview, err := a.previewDocument(fixture.Web("B", 99), "public-doc", "")
				require.NoError(t, err)
				require.Len(t, preview.Chunks, count)
				measurements[legacy][count] = queries.Load()
				t.Logf("legacy=%t chunks=%d sql_operations=%d", legacy, count, queries.Load())
			})
		}
	}
	require.Greater(t, measurements[true][40], measurements[true][1], "the old row hook repeats source proof per chunk")
	require.Equal(t, measurements[false][1], measurements[false][40], "bounded Web page proof is independent of chunk count")
	require.Less(t, measurements[false][40], measurements[true][40])
}

type webPerfCatalog struct {
	interfaces.KnowledgeBaseRepository
	calls int
}

func (r *webPerfCatalog) ListKnowledgeBasesByTenantID(context.Context, uint64) ([]*types.KnowledgeBase, error) {
	r.calls++
	return nil, fmt.Errorf("a single-KB request must not load sibling KBs")
}

func TestWebDocumentCurrentKBDoesNotHydrateSiblingCatalog(t *testing.T) {
	_, a, _ := newWebClockFixture(t)
	catalog := &webPerfCatalog{}
	a.kbs = webDocIntegrationKBs{repo: catalog}
	targets, _, err := a.resolve(fixture.Web("B", 99), WebDocumentSearchRequest{
		Scope: "current_kb", KBID: "public-kb",
	})
	require.NoError(t, err)
	require.Zero(t, catalog.calls)
	require.NotEmpty(t, targets)
	for _, target := range targets {
		require.Equal(t, "public-kb", target.grant.Descriptor().ID)
	}
}

type webTextPage interface {
	ListWebDocumentTextPage(context.Context, uint64, string, string, int) ([]*types.Chunk, int64, error)
}

func TestWebDocumentTextPageKeepsOpaqueBindingAndLiveUserChecks(t *testing.T) {
	f, a, _ := newWebClockFixture(t)
	ctx := fixture.Web("B", 99)
	pager := a.chunks.(webTextPage)
	_, _, err := pager.ListWebDocumentTextPage(ctx, 99, "public-doc", "public-kb", 100)
	require.ErrorIs(t, err, access.ErrForbidden, "ordinary context is not a sealed parsed grant")
	targets, _, err := a.resolve(ctx, WebDocumentSearchRequest{Scope: "current_kb", KBID: "public-kb"})
	require.NoError(t, err)
	read, err := a.readContext(ctx, targets[0].grant, "public-doc")
	require.NoError(t, err)
	for _, bad := range []struct {
		tenant  uint64
		doc, kb string
		limit   int
	}{
		{1, "public-doc", "public-kb", 100}, {99, "public-two-doc", "public-kb", 100},
		{99, "public-doc", "other", 100}, {99, "public-doc", "public-kb", 101},
	} {
		rows, _, err := pager.ListWebDocumentTextPage(read, bad.tenant, bad.doc, bad.kb, bad.limit)
		require.Error(t, err)
		require.Nil(t, rows)
	}
	rows, _, err := pager.ListWebDocumentTextPage(read, 99, "public-doc", "public-kb", 100)
	require.NoError(t, err)
	require.NotEmpty(t, rows)
	require.NoError(t, f.DB.Exec("UPDATE users SET is_active=false WHERE id='B'").Error)
	rows, _, err = pager.ListWebDocumentTextPage(read, 99, "public-doc", "public-kb", 100)
	require.Error(t, err)
	require.Nil(t, rows, "a retained parsed binding never caches user authority across reads")
}

type webAdmissionTimeoutRows struct{ interfaces.KnowledgeRepository }

func (webAdmissionTimeoutRows) GetKnowledgeByID(context.Context, uint64, string) (*types.Knowledge, error) {
	return nil, context.DeadlineExceeded
}

func TestWebDocumentPreviewPreservesAdmissionTimeoutClass(t *testing.T) {
	_, a, _ := newWebClockFixture(t)
	a.rows = webAdmissionTimeoutRows{a.rows}
	preview, err := a.previewDocument(fixture.Web("B", 99), "public-doc", "")
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Nil(t, preview)
}
