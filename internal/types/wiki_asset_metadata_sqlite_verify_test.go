package types

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// Unit protocol fixture only: this synthetic ledger is NOT production issuer
// evidence or the genuine old-seal lifecycle regression. It isolates exact
// physical identity, transport, dependency and budget checks of the private
// SQLite verifier without granting any public count/list approval.
func wikiSQLiteVerifierFixture(t *testing.T) (*gorm.DB, *WikiPage, WikiAssetMetadataReceipt) {
	t.Helper()
	db := assetReadFixture(t)
	require.NoError(t, db.AutoMigrate(&TaskPendingOp{}))
	require.NoError(t, db.Exec(`CREATE TABLE document_access_epochs(knowledge_id TEXT PRIMARY KEY,
 generation INTEGER,incarnation TEXT)`).Error)
	require.NoError(t, db.Exec(`INSERT INTO document_access_epochs VALUES('live',1,?)`, strings.Repeat("b", 32)).Error)
	require.NoError(t, db.Exec(`CREATE TABLE wiki_mcp_provenance(page_id TEXT,tenant_id INTEGER,
 knowledge_base_id TEXT,page_sha256 TEXT,dependency_sha256 TEXT,source_versions TEXT)`).Error)
	p := &WikiPage{
		ID: "page", TenantID: 1, KnowledgeBaseID: "kb", Slug: "concept/live", Title: "Live",
		Content: "Current source", Version: 2, SourceRefs: StringArray{"live"},
	}
	require.NoError(t, db.Create(p).Error)
	// Read precisely the same hydrated form used by a query after insertion.
	require.NoError(t, db.Raw("SELECT * FROM wiki_pages WHERE id='page'").Scan(p).Error)
	r := testWikiMetadataReceipt()
	r.SourceVersions = map[string]string{"live": strings.Repeat("a", 64)}
	r.SourceEpochs = map[string][4]string{"live": {"1", "kb", "1", strings.Repeat("b", 32)}}
	var err error
	r.RowSHA256, err = WikiAssetMetadataPhysicalDigest(db, "page", p.ID, p.TenantID, p.KnowledgeBaseID)
	require.NoError(t, err)
	r.ImmutableSHA256, err = WikiAssetMetadataImmutablePhysicalDigest(db, p)
	require.NoError(t, err)
	r.GoSHA256, err = WikiAssetMetadataGoDigest(p)
	require.NoError(t, err)
	encoded, err := json.Marshal(r.SourceVersions)
	require.NoError(t, err)
	sum := sha256.Sum256(encoded)
	r.InputSHA256 = hex.EncodeToString(sum[:])
	require.NoError(t, db.Exec(`INSERT INTO wiki_mcp_provenance VALUES('page',1,'kb',?,?,?)`,
		r.SealSHA256, r.DependencySHA256, string(encoded)).Error)
	wikiSQLiteVerifierReceipt(t, db, r)
	return db, p, r
}

func wikiSQLiteVerifierReceipt(t *testing.T, db *gorm.DB, r WikiAssetMetadataReceipt) {
	t.Helper()
	payload, err := json.Marshal(r)
	require.NoError(t, err)
	canonical, key, err := CanonicalWikiAssetMetadataPayload(db, payload)
	require.NoError(t, err)
	require.NoError(t, db.Create(&TaskPendingOp{
		TenantID: 1, Scope: WikiAssetMetadataAttestationScope,
		ScopeID: "kb", TaskType: "wiki:metadata_attestation", Op: "attested", DedupKey: key,
		Payload: []byte(canonical),
	}).Error)
}

func TestWikiSQLitePrivateMetadataVerifierExactRowsAndDependencies(t *testing.T) {
	for _, mode := range []string{
		"valid", "raw_field", "go_field", "tenant", "kb", "version", "seal", "dependency",
		"closure", "malformed_closure", "duplicate_closure", "epoch", "incarnation", "revoked", "navigation",
		"duplicate_receipt", "missing_receipt", "wrong_key", "cancel", "count_budget", "raw_budget", "encoded_budget", "time_budget", "dependency_error",
		"parent_absent", "lineage_valid", "lineage_missing", "lineage_wrong_root", "lineage_conflict", "lineage_cycle",
		"disabled_setting", "legacy_active", "legacy_hold", "legacy_resource_revoked", "legacy_datasource_revoked", "legacy_dependency",
	} {
		t.Run(mode, func(t *testing.T) {
			db, p, r := wikiSQLiteVerifierFixture(t)
			budget := &wikiMetadataProofBudget{}
			failure := errors.New("synthetic source dependency failure")
			switch mode {
			case "raw_field":
				require.NoError(t, db.Exec("UPDATE wiki_pages SET summary='changed' WHERE id='page'").Error)
			case "go_field":
				p.Title = "changed"
			case "tenant":
				p.TenantID = 2
			case "kb":
				p.KnowledgeBaseID = "other"
			case "version":
				p.Version++
			case "seal":
				require.NoError(t, db.Exec("UPDATE wiki_mcp_provenance SET page_sha256=?", strings.Repeat("c", 64)).Error)
			case "dependency":
				require.NoError(t, db.Exec("UPDATE wiki_mcp_provenance SET dependency_sha256=?", strings.Repeat("c", 64)).Error)
			case "closure":
				require.NoError(t, db.Exec("UPDATE wiki_mcp_provenance SET source_versions=?", `{"other":"`+strings.Repeat("a", 64)+`"}`).Error)
			case "malformed_closure":
				require.NoError(t, db.Exec("UPDATE wiki_mcp_provenance SET source_versions='not json'").Error)
			case "duplicate_closure":
				require.NoError(t, db.Exec("UPDATE wiki_mcp_provenance SET source_versions=?", `{"live":"`+strings.Repeat("a", 64)+`","live":"`+strings.Repeat("a", 64)+`"}`).Error)
			case "epoch":
				require.NoError(t, db.Exec("UPDATE document_access_epochs SET generation=2").Error)
			case "incarnation":
				require.NoError(t, db.Exec("UPDATE document_access_epochs SET incarnation=?", strings.Repeat("c", 32)).Error)
			case "revoked":
				require.NoError(t, db.Exec(`INSERT INTO knowledge_asset_lifecycles(tenant_id,knowledge_id,state,version)
 VALUES(1,'live','trashed',1)`).Error)
			case "disabled_setting":
				// Search/ingest enablement is not an authorization revocation.
				require.NoError(t, db.Exec("UPDATE knowledges SET enable_status='disabled' WHERE id='live'").Error)
			case "legacy_active", "legacy_hold", "legacy_resource_revoked", "legacy_datasource_revoked", "legacy_dependency":
				for _, statement := range []string{
					`CREATE TABLE tenants(id INTEGER PRIMARY KEY,status TEXT,deleted_at DATETIME)`,
					`INSERT INTO tenants(id,status) VALUES(1,'active')`,
					`CREATE TABLE data_sources(id TEXT,knowledge_base_id TEXT,type TEXT,legacy_access_state TEXT,deleted_at DATETIME)`,
					`CREATE TABLE feishu_legacy_resources(knowledge_id TEXT,knowledge_base_id TEXT,state TEXT)`,
					`INSERT INTO data_sources VALUES('source','kb','gitlab','active',NULL)`,
					`UPDATE knowledges SET channel='web',metadata='{"datasource_id":"source"}' WHERE id='live'`,
				} {
					require.NoError(t, db.Exec(statement).Error)
				}
				db = EnableLegacyReadGuards(db)
				db = db.WithContext(WithLocalSourceContentRead(context.Background()))
				require.True(t, LegacyReadGuardsEnabled(db))
				switch mode {
				case "legacy_hold":
					require.NoError(t, db.Exec("UPDATE data_sources SET legacy_access_state='hold'").Error)
				case "legacy_resource_revoked":
					require.NoError(t, db.Exec("INSERT INTO feishu_legacy_resources VALUES('live','kb','revoked')").Error)
				case "legacy_datasource_revoked":
					require.NoError(t, db.Exec("UPDATE data_sources SET legacy_access_state='revoked'").Error)
				case "legacy_dependency":
					require.NoError(t, db.Exec("DROP TABLE feishu_legacy_resources").Error)
				}
			case "navigation":
				r.Navigation = []WikiAssetMetadataNavigation{{Kind: "folder", ID: "absent", SHA256: r.RowSHA256}}
				require.NoError(t, db.Exec("DELETE FROM task_pending_ops").Error)
				wikiSQLiteVerifierReceipt(t, db, r)
			case "duplicate_receipt":
				wikiSQLiteVerifierReceipt(t, db, r)
			case "missing_receipt":
				require.NoError(t, db.Exec("DELETE FROM task_pending_ops").Error)
			case "wrong_key":
				require.NoError(t, db.Exec("UPDATE task_pending_ops SET dedup_key=?", strings.Repeat("c", 64)).Error)
			case "cancel":
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				db = db.WithContext(ctx)
			case "count_budget":
				budget.candidates = wikiMetadataCandidateLimit
			case "raw_budget":
				budget.raw = wikiMetadataRawLimit
			case "encoded_budget":
				budget.encoded = wikiMetadataEncodedLimit
			case "time_budget":
				budget.work = wikiMetadataProofDuration
			case "parent_absent":
				r.Navigation = []WikiAssetMetadataNavigation{{Kind: "page", ID: "absent", SHA256: r.RowSHA256}}
				require.NoError(t, db.Exec("DELETE FROM task_pending_ops").Error)
				wikiSQLiteVerifierReceipt(t, db, r)
			case "lineage_valid", "lineage_missing", "lineage_wrong_root", "lineage_conflict", "lineage_cycle":
				var root TaskPendingOp
				require.NoError(t, db.Take(&root).Error)
				require.NoError(t, db.Exec(`UPDATE wiki_pages SET in_links='["concept/live"]' WHERE id='page'`).Error)
				require.NoError(t, db.Raw("SELECT * FROM wiki_pages WHERE id='page'").Scan(p).Error)
				var err error
				r.RowSHA256, err = WikiAssetMetadataPhysicalDigest(db, "page", p.ID, p.TenantID, p.KnowledgeBaseID)
				require.NoError(t, err)
				r.GoSHA256, err = WikiAssetMetadataGoDigest(p)
				require.NoError(t, err)
				r.TransferDepth, r.PreviousReceipt, r.OriginReceipt = 1, root.DedupKey, root.DedupKey
				switch mode {
				case "lineage_missing":
					require.NoError(t, db.Delete(&root).Error)
				case "lineage_wrong_root":
					r.OriginReceipt = strings.Repeat("c", 64)
				case "lineage_conflict":
					root.ID = 0
					require.NoError(t, db.Create(&root).Error)
				case "lineage_cycle":
					// A self-style missing predecessor must refuse, never loop.
					r.PreviousReceipt = strings.Repeat("c", 64)
				}
				wikiSQLiteVerifierReceipt(t, db, r)
			case "dependency_error":
				require.NoError(t, db.Callback().Row().Before("gorm:row").Register("test:sqlite_source_failure", func(tx *gorm.DB) {
					if strings.Contains(tx.Statement.SQL.String(), "FROM knowledges k") {
						_ = tx.AddError(failure)
					}
				}))
			}
			proof, err := wikiSQLiteVerifyMetadata(db, p, budget)
			if mode == "valid" || mode == "lineage_valid" || mode == "disabled_setting" || mode == "legacy_active" || mode == "legacy_hold" {
				require.NoError(t, err)
				require.NotNil(t, proof)
				return
			}
			require.Error(t, err)
			require.Nil(t, proof, "failed proof must never expose an approved prefix")
			if mode == "cancel" {
				require.ErrorIs(t, err, context.Canceled)
			}
			if mode == "dependency_error" {
				require.ErrorIs(t, err, failure)
			}
			if strings.HasSuffix(mode, "budget") {
				require.True(t, WikiMetadataReadBudgetOnly(err))
			}
		})
	}
}
