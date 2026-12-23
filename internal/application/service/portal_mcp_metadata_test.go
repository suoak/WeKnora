package service

import (
	"encoding/json"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"

	"github.com/Tencent/WeKnora/internal/application/repository"
	fixture "github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestPortalMetadataUsesAuthoritativeRowsAndReadableCounts(t *testing.T) {
	f := fixture.New(t)
	ctx := fixture.Key("A", 1, 1, true)
	require.NoError(t, f.DB.Exec("UPDATE users SET username='Creator "+
		"badge',email='PRIVATE_EMAIL@example.invalid' WHERE id='A'").Error)
	require.NoError(t, f.DB.Exec("UPDATE knowledge_bases SET description='KB "+
		"description',creator_id='A',created_at='2026-01-02 "+
		"03:04:05',updated_at='2026-02-03 04:05:06' WHERE id='public-kb'").Error)
	resolver := f.Portal(t)
	s := &PortalMCPKnowledge{Resolver: resolver, Knowledge: repository.NewKnowledgeRepository(f.DB)}
	targets, err := s.Resolve(ctx, nil)
	require.NoError(t, err)
	rows, err := s.KnowledgeBaseMetadata(ctx, targets)
	require.NoError(t, err)
	require.Len(t, rows, 3)
	require.NotContains(t, rows, "unknown-kb")
	require.Equal(t, "KB description", rows["public-kb"].Description)
	require.Equal(t, "Creator badge", rows["public-kb"].CreatorName)
	require.Equal(t, "2026-01-02T03:04:05Z", rows["public-kb"].CreatedAt.Format("2006-01-02T15:04:05Z07:00"))
	for _, target := range targets {
		documents, err := s.ListDocuments(ctx, target.Descriptor().ID)
		require.NoError(t, err)
		require.Equal(t, len(documents), rows[target.Descriptor().ID].DocumentCount)
		page, err := s.ListDocumentsPage(ctx, []*access.PortalKBTarget{target}, "", 1, 20)
		require.NoError(t, err)
		require.Equal(t, len(documents), page.Total)
		require.Len(t, page.Documents, len(documents))
		for i, document := range documents {
			require.Equal(t, document, page.Documents[i].PortalMCPHit)
		}
	}
	encoded, err := json.Marshal(rows)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "PRIVATE_EMAIL")
	// Legacy and deleted creators do not fall back to private email addresses.
	require.NoError(t, f.DB.Exec("UPDATE users SET username='' WHERE id='A'").Error)
	rows, err = s.KnowledgeBaseMetadata(ctx, targets)
	require.NoError(t, err)
	require.Empty(t, rows["public-kb"].CreatorName)
	require.NoError(t, f.DB.Exec("UPDATE users SET username='Deleted "+
		"badge',deleted_at=CURRENT_TIMESTAMP WHERE id='A'").Error)
	rows, err = f.Store.LoadPortalMCPMetadata(ctx, targets)
	require.NoError(t, err)
	require.Empty(t, rows["public-kb"].CreatorName)
}

func TestPortalHitCarriesContextHeaderAndCustomMetadata(t *testing.T) {
	f := fixture.New(t)
	ctx := fixture.Key("A", 1, 1, true)
	targets, err := f.Portal(t).Resolve(ctx, []string{"public-kb"})
	require.NoError(t, err)
	row := &types.Knowledge{
		ID:    "rfc-doc",
		Title: "RFC 9110",
		CustomMetadata: types.JSON(`{"rfc_id":"rfc:9110",` +
			`"official_url":"https://www.rfc-editor.org/rfc/rfc9110.html#section-9.3.1",` +
			`"evil":"https://files.invalid/?token=SECRET"}`),
	}
	chunk := &types.Chunk{
		ID:            "c-1",
		Content:       "GET semantics",
		ChunkType:     types.ChunkTypeText,
		ContextHeader: "# RFC 9110\n## 9.3.1. GET",
	}
	hit, err := portalHit(targets[0], row, chunk)
	require.NoError(t, err)
	require.Equal(t, "# RFC 9110\n## 9.3.1. GET", hit.ContextHeader)
	require.Equal(t, "rfc:9110", hit.CustomMetadata["rfc_id"])
	require.Equal(t, "https://www.rfc-editor.org/rfc/rfc9110.html#section-9.3.1", hit.CustomMetadata["official_url"])
	require.Equal(t, "[link omitted]", hit.CustomMetadata["evil"])

	cloned := clonePortalHits([]PortalMCPHit{hit})
	cloned[0].CustomMetadata["rfc_id"] = "mutated"
	require.Equal(t, "rfc:9110", hit.CustomMetadata["rfc_id"], "clonePortalHits must isolate CustomMetadata map")

	// Empty metadata and header remain nil/empty (omitempty compatibility).
	plain, err := portalHit(targets[0], &types.Knowledge{ID: "plain"}, nil)
	require.NoError(t, err)
	require.Empty(t, plain.ContextHeader)
	require.Nil(t, plain.CustomMetadata)

	// A ContextHeader rejected by the output policy fails the whole hit closed.
	unsafe, err := portalHit(targets[0], row, &types.Chunk{
		ID:            "c-unsafe",
		Content:       "GET semantics",
		ChunkType:     types.ChunkTypeText,
		ContextHeader: "![unfinished",
	})
	require.Error(t, err)
	require.Empty(t, unsafe.ContextHeader)
}

func TestPortalListDocumentsPageCarriesCustomMetadata(t *testing.T) {
	f := fixture.New(t)
	f.PreparePublished(t)
	ctx := types.WithLocalSourceContentRead(fixture.Key("A", 1, 1, true))
	require.NoError(t, f.DB.Exec(
		`UPDATE knowledges SET custom_metadata='{"rfc_id":"rfc:9110",`+
			`"official_url":"https://www.rfc-editor.org/rfc/rfc9110.html"}' WHERE id='public-doc'`,
	).Error)
	s := publishedServiceM7(t, f)
	targets, err := s.Resolve(ctx, []string{"public-kb"})
	require.NoError(t, err)
	require.Len(t, targets, 1)
	page, err := s.ListDocumentsPage(ctx, targets, "", 1, 20)
	require.NoError(t, err)
	for _, doc := range page.Documents {
		if doc.DocumentID != "public-doc" {
			continue
		}
		require.Equal(t, "rfc:9110", doc.CustomMetadata["rfc_id"])
		require.Equal(t, "https://www.rfc-editor.org/rfc/rfc9110.html", doc.CustomMetadata["official_url"])
		return
	}
	t.Fatal("public-doc missing from ListDocumentsPage")
}
