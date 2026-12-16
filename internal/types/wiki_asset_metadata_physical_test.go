package types

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWikiMetadataCellHashStreamingRetainsExactJSONProtocol(t *testing.T) {
	for _, cells := range [][]wikiSQLiteCell{
		nil,
		{},
		{{"null", ""}},
		{{"text", ""}, {"blob", ""}},
		{{"integer", "31"}, {"real", "312E30"}, {"text", "F09F9982"}},
	} {
		encoded, err := json.Marshal(cells)
		require.NoError(t, err)
		expected := sha256.Sum256(encoded)
		actual, err := wikiSQLiteCellsHash(cells)
		require.NoError(t, err)
		require.Equal(t, hex.EncodeToString(expected[:]), actual)
	}
	for _, bad := range []wikiSQLiteCell{{"unknown", ""}, {"text", "a0"}, {"blob", "0"}, {"text", "ZZ"}} {
		_, err := wikiSQLiteCellsHash([]wikiSQLiteCell{bad})
		require.Error(t, err)
	}
}

func TestWikiMetadataSQLitePhysicalBytesAndTypes(t *testing.T) {
	db := assetReadFixture(t)
	require.NoError(t, db.Exec(`INSERT INTO wiki_pages(id,tenant_id,knowledge_base_id,slug,title,version)
 VALUES('physical',1,'kb','concept/current','Current',2)`).Error)
	// The driver's hydrated JSON/number values are not raw identity evidence.
	// All these values must remain distinct even when a decoder normalizes them.
	seen := map[string]bool{}
	for _, value := range []string{"NULL", "''", "x''", "'null'", "'[]'", "'{}'", "'[1]'", "'[1.0]'", "'1'", "x'31'"} {
		t.Run(value, func(t *testing.T) {
			require.NoError(t, db.Exec("UPDATE wiki_pages SET page_metadata="+value+" WHERE id='physical'").Error)
			digest, err := WikiAssetMetadataPhysicalDigest(db, "page", "physical", 1, "kb")
			require.NoError(t, err)
			require.False(t, seen[digest], "SQL NULL/type/byte distinctions must not collapse")
			seen[digest] = true
		})
	}
	for _, column := range []string{"title", "slug", "content", "in_links", "source_refs", "updated_at"} {
		before, err := WikiAssetMetadataPhysicalDigest(db, "page", "physical", 1, "kb")
		require.NoError(t, err)
		require.NoError(t, db.Exec(`UPDATE wiki_pages SET "`+column+`"='DIFFERENT' WHERE id='physical'`).Error)
		after, err := WikiAssetMetadataPhysicalDigest(db, "page", "physical", 1, "kb")
		require.NoError(t, err)
		require.NotEqual(t, before, after, column)
	}
	_, err := WikiAssetMetadataPhysicalDigest(db, "page", "physical", 2, "kb")
	require.Error(t, err, "tenant must bind before reading the physical row")
	_, err = WikiAssetMetadataPhysicalDigest(db, "page", "physical", 1, "other-kb")
	require.Error(t, err)
	_, err = WikiAssetMetadataPhysicalDigest(db, "page;DROP", "physical", 1, "kb")
	require.ErrorIs(t, err, ErrAssetNotVisible)
}

func TestWikiMetadataBudgetClassificationPreservesOtherFailures(t *testing.T) {
	budget := &WikiMetadataReadBudgetError{}
	require.True(t, WikiMetadataReadBudgetOnly(budget))
	require.True(t, WikiMetadataReadBudgetOnly(fmt.Errorf("bounded proof: %w", budget)))
	require.True(t, WikiMetadataReadBudgetOnly(errors.Join(budget, budget)))
	for _, err := range []error{
		nil, context.Canceled, context.DeadlineExceeded, errors.New("database dependency"),
		errors.Join(budget, context.Canceled), errors.Join(budget, errors.New("database dependency")),
	} {
		require.False(t, WikiMetadataReadBudgetOnly(err))
	}
}
