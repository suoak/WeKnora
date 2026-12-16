package types

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// This SQL differential fixture uses a structurally present legacy seal with
// synthetic hashes. It does NOT prove a production-valid old seal/current
// source closure or execute reconstruction. That repository/service integration
// is a separate mandatory test before any acceptance claim.
func TestWikiAssetMetadataPostgresSettledLegacyBeforeCountAndLimit(t *testing.T) {
	db := wikiMetadataTupleDB(t)
	require.NoError(t, db.AutoMigrate(&WikiFolder{}))
	require.NoError(t, db.Exec(`CREATE TABLE document_access_epochs(
 knowledge_id TEXT PRIMARY KEY,generation BIGINT,incarnation TEXT)`).Error)
	require.NoError(t, db.Exec(`INSERT INTO document_access_epochs VALUES('live',1,?)`, strings.Repeat("b", 32)).Error)
	require.NoError(t, db.Exec(`CREATE TABLE wiki_mcp_provenance(page_id TEXT PRIMARY KEY,
 tenant_id BIGINT,knowledge_base_id TEXT,page_sha256 TEXT,dependency_sha256 TEXT,source_versions TEXT)`).Error)
	wikiMetadataTupleSeed(t, db)
	require.NoError(t, db.Exec(`UPDATE wiki_pages SET version=2,aliases='["A_REVOKED_ALIAS"]'::jsonb`).Error)
	require.NoError(t, db.Exec(`INSERT INTO knowledge_asset_wiki_holds
 (tenant_id,page_id,trash_record_id,knowledge_id,page_version,resolved_at)
 VALUES(1,'row','trash-receipt','trash',1,now())`).Error)
	h := strings.Repeat("a", 64)
	versions, err := json.Marshal(map[string]string{"live": h})
	require.NoError(t, err)
	require.NoError(t, db.Exec(`INSERT INTO wiki_mcp_provenance VALUES('row',1,'kb',?,?,?)`, h, h, string(versions)).Error)
	require.NoError(t, db.Create(&WikiPage{
		ID: "healthy", TenantID: 1, KnowledgeBaseID: "kb",
		Slug: "concept/healthy", Title: "Healthy B", Content: "B", Status: "published", Version: 1,
		SourceRefs: StringArray{"live"},
	}).Error)

	read := func(db *gorm.DB, expected int64) {
		t.Helper()
		var count int64
		require.NoError(t, db.Model(&WikiPage{}).Where("knowledge_base_id=?", "kb").Count(&count).Error)
		require.Equal(t, expected, count, "the additional fence must precede COUNT")
		var ids []string
		require.NoError(t, db.Model(&WikiPage{}).Where("knowledge_base_id=?", "kb").
			Order("id DESC").Limit(1).Pluck("id", &ids).Error)
		if expected == 1 {
			require.Equal(t, []string{"healthy"}, ids, "unsafe settled row must not consume the limit")
		} else {
			require.Equal(t, []string{"row"}, ids)
		}
	}
	read(db, 1) // Legacy seal presence is insufficient fresh-metadata evidence.

	// Fixture-only private receipt permits precise SQL/row differential cases.
	// A production receipt may only originate from the opaque parsed issuer.
	var page WikiPage
	require.NoError(t, db.Raw("SELECT * FROM wiki_pages WHERE id='row'").Scan(&page).Error)
	receipt := testWikiMetadataReceipt()
	receipt.Page, receipt.Version = page.ID, page.Version
	receipt.SourceVersions = map[string]string{"live": h}
	receipt.SourceEpochs = map[string][4]string{"live": {"1", "kb", "1", strings.Repeat("b", 32)}}
	receipt.RowSHA256 = wikiMetadataTupleHash(t, db, "wiki_pages WHERE id='row'")
	receipt.GoSHA256, err = WikiAssetMetadataGoDigest(&page)
	require.NoError(t, err)
	expression, err := WikiAssetMetadataImmutableDigestSQL("wiki_pages")
	require.NoError(t, err)
	require.NoError(t, db.Raw("SELECT "+expression+" FROM wiki_pages WHERE id='row'").Row().Scan(&receipt.ImmutableSHA256))
	encoded, err := json.Marshal(receipt)
	require.NoError(t, err)
	canonical, key, err := CanonicalWikiAssetMetadataPayload(db, encoded)
	require.NoError(t, err)
	op := TaskPendingOp{
		TenantID: 1, Scope: WikiAssetMetadataAttestationScope, ScopeID: "kb",
		TaskType: "wiki:metadata_attestation", Op: "attested", DedupKey: key, Payload: []byte(canonical),
	}
	require.NoError(t, db.Create(&op).Error)
	read(db, 2)
	for _, mutation := range []struct{ field, sql string }{
		{"title", `UPDATE wiki_pages SET title='CHANGED' WHERE id='row'`},
		{"alias", `UPDATE wiki_pages SET aliases='["CHANGED"]'::jsonb WHERE id='row'`},
		{"epoch", `UPDATE document_access_epochs SET generation=2 WHERE knowledge_id='live'`},
		{"incarnation", `UPDATE document_access_epochs SET incarnation=repeat('c',32) WHERE knowledge_id='live'`},
		{"receipt_key", `UPDATE task_pending_ops SET dedup_key=repeat('c',64) WHERE scope='wiki_asset_metadata_attest'`},
		{"copied_page", `UPDATE task_pending_ops SET payload=jsonb_set(payload::jsonb,'{page_id}','"healthy"')
 WHERE scope='wiki_asset_metadata_attest'`},
		{"missing_history", `UPDATE task_pending_ops SET payload=jsonb_set(payload::jsonb,'{transfer_depth}','1')
 WHERE scope='wiki_asset_metadata_attest'`},
	} {
		t.Run(mutation.field, func(t *testing.T) {
			// Rollback preserves the exact original physical tuple between
			// cases; no test rewrites a receipt to fit observed drift.
			rollback := errors.New("negative fixture rollback")
			err := db.Transaction(func(tx *gorm.DB) error {
				require.NoError(t, tx.Exec(mutation.sql).Error)
				read(tx, 1)
				return rollback
			})
			require.ErrorIs(t, err, rollback)
		})
	}
}
