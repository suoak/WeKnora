//go:build portal_gate_replay

package service

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
)

func TestPortalGateReplayMasksInspectOwnedFields(t *testing.T) {
	row := &types.Chunk{
		TenantID: 1, KnowledgeID: "private-document-marker", KnowledgeBaseID: "private-kb-marker",
		IsEnabled: true, ChunkType: types.ChunkTypeText, Content: "private-body-marker",
	}
	if got := portalGateReadChunkMask(row, 1, row.KnowledgeID, row.KnowledgeBaseID); got != 0 {
		t.Fatalf("valid owned identity has mask %d", got)
	}
	if got := portalGateReadChunkMask(nil, 1, "", ""); got != portalGateBitNil {
		t.Fatalf("nil mask %d", got)
	}
	row.IsEnabled = false
	row.ChunkType = "image"
	want := portalGateBitTenant | portalGateBitKB | portalGateBitDocument |
		portalGateBitDisabled | portalGateBitNonText | portalGateBitContent
	if got := portalGateCanonicalChunkMask(row, 2, "different", "different", "different"); got != want {
		t.Fatalf("owned scalar mismatch mask %d; want %d", got, want)
	}
	row.IsEnabled, row.ChunkType = true, types.ChunkTypeText
	if got := portalGateFinalChunkMask(row, 1, row.KnowledgeID, row.KnowledgeBaseID); got != portalGateBitContent {
		t.Fatal("digest-only failed predicate must be inferred without recomputing the digest")
	}
	if portalGateCandidateMask(&types.IndexWithScore{
		KnowledgeBaseID: "kb", SourceType: types.ChunkSourceType,
	}, "kb") != portalGateBitMembership {
		t.Fatal("membership-only failure must be inferred from the already failed original predicate")
	}
}

func TestPortalGateReplayCountersAreRequestBoundedAndPrivate(t *testing.T) {
	observer := NewPortalGateReplayObserver()
	ctx := WithPortalGateReplayObserver(context.Background(), observer)
	const workers = 32
	var group sync.WaitGroup
	for i := range workers {
		group.Add(1)
		go func(length int) {
			defer group.Done()
			portalGateObserve(ctx, portalGateReadFullChunkCap, portalGateBitContent, length, context.Background())
		}(1001 + i)
	}
	group.Wait()
	portalGateObserve(context.Background(), portalGateReadFullChunkCap, 0, 99999, nil)
	portalGateObserve(ctx, portalGateUnknown, 0, 99999, nil)
	portalGateObserve(ctx, portalGateCount, 0, 99999, nil)
	summary := observer.Snapshot()
	row := summary.Gates["read_full_chunk_cap"]
	if row.Calls != workers || row.ReadSamples != workers || row.MaxReadLen == nil ||
		*row.MaxReadLen != 1000+workers || row.SourceContexts != workers || row.HasExactIdentity || row.HasExactPublished {
		t.Fatalf("invalid fixed numeric aggregation: %+v", row)
	}
	if summary.FirstObservedGate != "read_full_chunk_cap" || len(summary.Gates) != 1 {
		t.Fatal("unexpected gate vocabulary or request mixing")
	}
	row.MaxReadLen = nil
	delete(summary.Gates, "read_full_chunk_cap")
	if len(observer.Snapshot().Gates) != 1 || len(NewPortalGateReplayObserver().Snapshot().Gates) != 0 {
		t.Fatal("snapshot mutation or a distinct request changed the original counters")
	}
	encoded, err := json.Marshal(observer.Snapshot())
	if err != nil {
		t.Fatal("numeric snapshot must encode")
	}
	for _, secret := range []string{"private-document-marker", "private-kb-marker", "private-body-marker"} {
		if strings.Contains(string(encoded), secret) {
			t.Fatal("snapshot contains private data")
		}
	}
}
