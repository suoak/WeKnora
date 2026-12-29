package service

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	fixture "github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// f08 retains the failed cost assumptions. Compare reads after explicit warmup;
// assert body and permission behavior without assuming monotonic SQL cost.
func TestWebDocumentPreviewProofCostProbe(t *testing.T) {
	for _, count := range []int{1, 40} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			f, a, _ := newWebClockFixture(t)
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
			ctx := fixture.Web("B", 99)
			warm, err := a.previewDocument(ctx, "public-doc", "")
			require.NoError(t, err)
			require.Len(t, warm.Chunks, count)
			var queries atomic.Int64
			observe := func(*gorm.DB) { queries.Add(1) }
			require.NoError(t, f.DB.Callback().Query().After("gorm:query").Register("web_perf_count", observe))
			require.NoError(t, f.DB.Callback().Row().After("gorm:row").Register("web_perf_count", observe))
			t.Cleanup(func() {
				_ = f.DB.Callback().Query().Remove("web_perf_count")
				_ = f.DB.Callback().Row().Remove("web_perf_count")
			})
			for repetition := 0; repetition < 2; repetition++ {
				queries.Store(0)
				started := time.Now()
				preview, err := a.previewDocument(ctx, "public-doc", "")
				elapsed := time.Since(started)
				require.NoError(t, err)
				require.Len(t, preview.Chunks, count)
				for i := range preview.Chunks {
					require.Equal(t, warm.Chunks[i].DocumentID, preview.Chunks[i].DocumentID)
					require.Equal(t, warm.Chunks[i].ChunkID, preview.Chunks[i].ChunkID)
					require.Equal(t, warm.Chunks[i].Snippet, preview.Chunks[i].Snippet)
				}
				t.Logf("chunks=%d repetition=%d sql_callbacks=%d preview_elapsed=%s",
					count, repetition, queries.Load(), elapsed)
			}
			require.NoError(t, f.DB.Exec("UPDATE users SET is_active=false WHERE id='B'").Error)
			denied, err := a.previewDocument(ctx, "public-doc", "")
			require.Error(t, err)
			require.Nil(t, denied, "warm reads cannot retain revoked authority")
		})
	}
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
