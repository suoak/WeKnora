package repository_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/assetlifecycle/recycle"
	"github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// Every page/source seal is produced by the real selected producer entry.
// The unrelated revoked connector is intentionally not bound to B or C.
func wikiSelectedAdmissionFixture(t *testing.T) (*gorm.DB, context.Context, context.Context, *types.WikiPage, *types.WikiPage) {
	return wikiSelectedAdmissionFixtureWithManual(t, false)
}

func wikiSelectedAdmissionFixtureWithManual(t *testing.T, manual bool) (*gorm.DB, context.Context, context.Context, *types.WikiPage, *types.WikiPage) {
	t.Helper()
	f := documentaccess.New(t)
	f.PreparePublished(t)
	require.NoError(t, f.DB.Exec(`INSERT INTO data_sources
 (id,tenant_id,knowledge_base_id,name,type,config,status,legacy_access_state)
 VALUES('phase-b-source',1,'public-two','Synthetic B','feishu_drive','{}','active','unmanaged')`).Error)
	for _, id := range []string{"phase-b", "phase-c"} {
		doc := &types.Knowledge{
			ID: id, TenantID: 1, KnowledgeBaseID: "public-two", Channel: "web", Type: "file",
			Title: id, ParseStatus: "completed", EnableStatus: "enabled",
		}
		if id == "phase-b" {
			doc.Metadata = types.JSON(`{"datasource_id":"phase-b-source","external_id":"synthetic-b"}`)
		}
		require.NoError(t, f.DB.Create(doc).Error)
		require.NoError(t, f.DB.Create(&types.Chunk{
			ID: id + "-chunk", TenantID: 1, KnowledgeBaseID: "public-two", KnowledgeID: id,
			Content: "Current independently verified " + id, ChunkType: "text", IsEnabled: true,
		}).Error)
		f.Approve(t, "knowledge", id, "inherit", "ordinary")
	}
	db, err := types.EnableAssetLifecycleGuards(types.EnablePrivateKBGuards(types.EnableLegacyReadGuards(f.DB)))
	require.NoError(t, err)
	repo := repository.NewWikiPageRepository(db)
	original := types.WithExecutionTenant(context.Background(), 1)
	producer, selection, err := repository.BeginWikiDocumentRefreshGeneration(original, repo, "public-two", "phase-b", "phase-c")
	require.NoError(t, err)
	require.True(t, selection.Eligible["phase-b"])
	require.True(t, selection.Eligible["phase-c"])
	pages := make([]*types.WikiPage, 0, 2)
	for _, id := range []string{"phase-b", "phase-c"} {
		trace, active := repository.StartWikiInputTrace(producer, id)
		require.NotNil(t, active)
		page := &types.WikiPage{
			ID: id + "-page", TenantID: 1, KnowledgeBaseID: "public-two", Slug: "concept/" + id,
			Title: id, PageType: "concept", Status: "published", Version: 2, Content: "CURRENT_" + id,
			SourceRefs: types.StringArray{id}, LastEditSource: types.WikiEditSourcePipeline,
		}
		require.NoError(t, repo.Create(trace, page))
		var seal repository.WikiMCPProvenance
		require.NoError(t, db.Where("page_id=?", page.ID).Take(&seal).Error)
		var closure map[string]string
		require.NoError(t, json.Unmarshal([]byte(seal.SourceVersions), &closure))
		require.Len(t, closure, 1)
		require.NotEmpty(t, closure[id])
		pages = append(pages, page)
	}
	if manual {
		// Actual HTTP authoring carries the author key consumed by the manual
		// issuer as well as its authenticated principal/caller. Web() alone
		// intentionally models read authority, not that authoring identity.
		human := types.WithWikiEditSource(context.WithValue(documentaccess.Web("A", 1), types.UserIDContextKey, "A"), types.WikiEditSourceUser)
		require.NoError(t, repo.Create(human, &types.WikiPage{
			ID: "phase-manual", TenantID: 1, KnowledgeBaseID: "public-two", Slug: "concept/manual",
			Title: "Human authored", Content: "HUMAN_ONLY_TEXT", PageType: "concept", Status: "published", Version: 1,
			LastEditSource: types.WikiEditSourceUser, LastEditorID: "A",
		}))
		var authored repository.WikiMCPProvenance
		require.NoError(t, db.Where("page_id='phase-manual' AND tenant_id=1 AND knowledge_base_id='public-two'").Take(&authored).Error,
			"actual authoring must issue a seal before unrelated source withdrawal")
	}
	require.NoError(t, db.Exec(`INSERT INTO data_sources
 (id,tenant_id,knowledge_base_id,name,type,config,status,legacy_access_state)
 VALUES('phase-unrelated-revoked',1,'public-two','Synthetic unrelated','feishu_drive','{}','active','revoked')`).Error)
	_, err = repo.GetBySlug(original, "public-two", pages[0].Slug)
	require.Error(t, err, "the original unguarded whole-KB fallback remains closed")
	return db, original, producer, pages[0], pages[1]
}

func TestWikiSelectedCurrentPageAdmissionDoesNotAdoptHumanSeal(t *testing.T) {
	db, original, producer, _, _ := wikiSelectedAdmissionFixtureWithManual(t, true)
	var page types.WikiPage
	require.NoError(t, db.Raw("SELECT * FROM wiki_pages WHERE id='phase-manual' AND tenant_id=1").Scan(&page).Error)
	var seal repository.WikiMCPProvenance
	require.NoError(t, db.Where("page_id=?", page.ID).Take(&seal).Error)
	var versions map[string]string
	require.NoError(t, json.Unmarshal([]byte(seal.SourceVersions), &versions))
	require.Len(t, versions, 1)
	require.NotEmpty(t, versions["knowhub:manual-page:v1"], "manual seal must come from actual authenticated authoring")
	phaseSeen := false
	require.NoError(t, db.Callback().Query().After("gorm:query").Register("test:manual_not_selected", func(tx *gorm.DB) {
		if types.WikiVerifiedReadActive(tx.Statement.Context) {
			phaseSeen = true
		}
	}))
	require.Error(t, repository.VerifySelectedWikiCaptureForTest(original, producer, db, &page, nil, nil))
	require.False(t, phaseSeen, "human lineage never enters the selected-source grant phase")
	var unchanged repository.WikiMCPProvenance
	require.NoError(t, db.Where("page_id=?", page.ID).Take(&unchanged).Error)
	require.Equal(t, seal, unchanged)
}

func TestWikiSelectedCurrentPageAdmissionGenuineSourceAndRefusals(t *testing.T) {
	for _, mode := range []string{
		"current", "bad_seal", "duplicate_sources", "missing_seal", "wrong_tenant", "source_revoked",
		"source_trashed", "dependency_error", "changed_page", "changed_source_same_epoch", "changed_seal",
		"end_source_change", "phase_refusals", "cancel", "task_callback_valid", "task_callback_changed",
		"source_tenant", "caller_tenant", "execution_tenant", "panic", "phase_private_changed",
		"exact_valid", "exact_changed", "exact_wrong_source",
	} {
		t.Run(mode, func(t *testing.T) {
			db, original, producer, page, healthyC := wikiSelectedAdmissionFixture(t)
			original, cancel := context.WithCancel(original)
			defer cancel()
			independent := original
			taskAllowed := true
			taskFailure := errors.New("synthetic original task capability revoked")
			if mode == "task_callback_valid" || mode == "task_callback_changed" {
				var err error
				original, err = types.WithOrdinaryTaskDocumentRead(original, 1, "phase-b", "public-two", func(*gorm.DB) error {
					if !taskAllowed {
						return taskFailure
					}
					return nil
				})
				require.NoError(t, err)
			}
			if strings.HasPrefix(mode, "exact_") {
				id := "phase-b"
				if mode == "exact_wrong_source" {
					id = "phase-c"
				}
				var err error
				original, err = types.WithExactDocumentScope(original, types.ExactDocumentScope{
					TenantID: 1, KnowledgeID: id, KBID: "public-two",
					Read: func(context.Context) error {
						if !taskAllowed {
							return taskFailure
						}
						return nil
					},
					Commit: func(*gorm.DB) error { return errors.New("read admission must not invoke a write capability") },
				})
				require.NoError(t, err)
			}
			var epoch struct {
				Generation  int64
				Incarnation string
			}
			require.NoError(t, db.Raw("SELECT generation,incarnation FROM document_access_epochs WHERE knowledge_id='phase-b'").Scan(&epoch).Error)
			changeSource := func(tx *gorm.DB, replay bool) error {
				if err := tx.Exec("UPDATE chunks SET content='SOURCE_BYTES_CHANGED' WHERE id='phase-b-chunk'").Error; err != nil {
					return err
				}
				if replay {
					return tx.Exec("UPDATE document_access_epochs SET generation=?,incarnation=? WHERE knowledge_id='phase-b'", epoch.Generation, epoch.Incarnation).Error
				}
				return nil
			}
			trash := func(id string) string {
				t.Helper()
				var source types.Knowledge
				require.NoError(t, db.Raw("SELECT * FROM knowledges WHERE id=? AND tenant_id=1 AND knowledge_base_id='public-two'", id).Scan(&source).Error)
				records, err := recycle.New(db).Trash(original, recycle.TrashCommand{
					TenantID: 1, KBID: "public-two", ActorID: "A", OperationID: "phase-trash-" + id,
					Items: []recycle.Selection{{ID: id, UpdatedAt: source.UpdatedAt}},
				})
				require.NoError(t, err)
				require.Len(t, records, 1)
				return records[0].ID
			}
			switch mode {
			case "bad_seal":
				require.NoError(t, db.Exec("UPDATE wiki_mcp_provenance SET page_sha256='invalid' WHERE page_id=?", page.ID).Error)
			case "duplicate_sources":
				var seal repository.WikiMCPProvenance
				require.NoError(t, db.Where("page_id=?", page.ID).Take(&seal).Error)
				var versions map[string]string
				require.NoError(t, json.Unmarshal([]byte(seal.SourceVersions), &versions))
				raw := `{"phase-b":"` + versions["phase-b"] + `","phase-b":"` + versions["phase-b"] + `"}`
				require.NoError(t, db.Exec("UPDATE wiki_mcp_provenance SET source_versions=? WHERE page_id=?", raw, page.ID).Error)
			case "missing_seal":
				require.NoError(t, db.Exec("DELETE FROM wiki_mcp_provenance WHERE page_id=?", page.ID).Error)
			case "wrong_tenant":
				page.TenantID = 99
			case "source_tenant":
				require.NoError(t, db.Exec("UPDATE knowledges SET tenant_id=99 WHERE id='phase-b'").Error)
			case "caller_tenant":
				original = types.WithCaller(original, types.Caller{TenantID: 99})
			case "execution_tenant":
				original = types.WithExecutionTenant(original, 99)
			case "source_revoked":
				require.NoError(t, db.Exec(`UPDATE data_sources SET legacy_access_state='revoked' WHERE id='phase-b-source'`).Error)
			case "source_trashed":
				trash("phase-b")
			}
			failure := errors.New("synthetic original source dependency unavailable")
			if mode == "dependency_error" {
				require.NoError(t, db.Callback().Row().Before("gorm:row").Register("test:phase_source_dependency", func(tx *gorm.DB) {
					if strings.Contains(tx.Statement.SQL.String(), "COALESCE(a.state,'active')='active'") {
						_ = tx.AddError(failure)
					}
				}))
			}
			var observed context.Context
			var observedDB *gorm.DB
			phaseSeen := false
			require.NoError(t, db.Callback().Query().After("gorm:query").Register("test:phase_boundary", func(tx *gorm.DB) {
				seal, ok := tx.Statement.Dest.(*repository.WikiMCPProvenance)
				if !ok || seal.PageID != page.ID || !types.WikiVerifiedReadActive(tx.Statement.Context) || phaseSeen {
					return
				}
				phaseSeen, observed = true, tx.Statement.Context
				clean := tx.Session(&gorm.Session{NewDB: true, Context: tx.Statement.Context, Initialized: true}).Session(&gorm.Session{})
				observedDB = clean
				if mode == "phase_refusals" || mode == "task_callback_valid" || mode == "exact_valid" {
					ok, err := types.CheckWikiVerifiedRead(clean, "", "public-two", page)
					require.True(t, ok)
					require.NoError(t, err)
					for _, attempt := range []struct {
						db     *gorm.DB
						id, kb string
						page   *types.WikiPage
					}{
						{clean, "phase-b", "public-two", nil},
						{clean, "", "foreign", page},
						{clean.WithContext(types.WithCaller(observed, types.Caller{TenantID: 99})), "", "public-two", page},
						{db.WithContext(observed), "", "public-two", page},
					} {
						_, err := types.CheckWikiVerifiedRead(attempt.db, attempt.id, attempt.kb, attempt.page)
						require.Error(t, err)
					}
					other := *page
					other.Title = "UNVERIFIED_ROW"
					_, err = types.CheckWikiVerifiedRead(clean, "", "public-two", &other)
					require.Error(t, err)
					var rawDoc types.Knowledge
					require.Error(t, clean.Where("id=?", "phase-b").Take(&rawDoc).Error, "phase must not grant raw source reads")
					var rawChunk types.Chunk
					require.Error(t, clean.Where("id=?", "phase-b-chunk").Take(&rawChunk).Error, "phase must not grant raw chunk reads")
				}
				switch mode {
				case "changed_page":
					_ = tx.AddError(clean.Exec("UPDATE wiki_pages SET title='changed in phase' WHERE id=?", page.ID).Error)
				case "changed_seal":
					_ = tx.AddError(clean.Exec("UPDATE wiki_mcp_provenance SET dependency_sha256=? WHERE page_id=?", strings.Repeat("b", 64), page.ID).Error)
				case "phase_private_changed":
					_ = tx.AddError(clean.Exec("INSERT INTO feishu_private_kbs(kb_id,owner_id) VALUES('public-two','B')").Error)
				case "changed_source_same_epoch":
					_ = tx.AddError(changeSource(clean, true))
				case "cancel":
					cancel()
				case "task_callback_changed", "exact_changed":
					taskAllowed = false
				case "panic":
					panic(failure)
				}
			}))
			var after func(*gorm.DB) error
			if mode == "end_source_change" {
				after = func(tx *gorm.DB) error { return changeSource(tx, false) }
			}
			var err error
			if mode == "panic" {
				require.PanicsWithValue(t, failure, func() { err = repository.VerifySelectedWikiCaptureForTest(original, producer, db, page, nil, after) })
			} else {
				err = repository.VerifySelectedWikiCaptureForTest(original, producer, db, page, nil, after)
			}
			if mode == "current" || mode == "phase_refusals" || mode == "task_callback_valid" || mode == "exact_valid" {
				require.NoError(t, err)
				require.True(t, phaseSeen)
			} else if mode != "panic" {
				require.Error(t, err)
				if mode == "dependency_error" {
					require.ErrorIs(t, err, failure)
				}
				if mode == "cancel" {
					require.ErrorIs(t, err, context.Canceled)
				}
				if mode == "task_callback_changed" || mode == "exact_changed" {
					require.ErrorIs(t, err, taskFailure)
				}
			}
			if observed != nil {
				_, err := types.CheckWikiVerifiedRead(observedDB, "", "public-two", page)
				require.Error(t, err, "phase context cannot authorize a read after return")
			}
			if mode != "cancel" && mode != "dependency_error" {
				require.NoError(t, repository.VerifySelectedWikiCaptureForTest(independent, producer, db, healthyC, nil, nil),
					"unrelated current C is independently admitted, never compared with B's producer closure")
			}
		})
	}
}

func TestWikiSelectedCaptureAffectedSQLiteWithoutSnapshot(t *testing.T) {
	// This fixture performs actual v1 Trash/restore and current B-only
	// reconstruction, retaining the real hold and a genuine current seal.
	db, repo, page, _ := assetWikiRevokedBrowserFixture(t, false)
	var held int64
	require.NoError(t, db.Raw(`SELECT COUNT(*) FROM knowledge_asset_wiki_holds
 WHERE tenant_id=1 AND page_id=? AND page_version<? AND resolved_at IS NOT NULL`, page.ID, page.Version).Scan(&held).Error)
	require.Positive(t, held)
	original := types.WithExecutionTenant(context.Background(), 1)
	producer, _, err := repository.BeginWikiDocumentRefreshGeneration(original, repo, "public-two", "browser-current-b")
	require.NoError(t, err)
	// Negative storage fault only: no fabricated hold, source proof or seal.
	removed := db.Exec(`DELETE FROM task_pending_ops WHERE tenant_id=1 AND scope=? AND scope_id='public-two'`,
		types.WikiAssetMetadataAttestationScope)
	require.NoError(t, removed.Error)
	require.Positive(t, removed.RowsAffected)
	require.NoError(t, repository.CheckOrdinarySourceSealForTest(producer, db, page))
	require.Error(t, repository.VerifySelectedWikiCaptureForTest(original, producer, db, page, nil, nil),
		"selected producer phase cannot supply a missing SQLite metadata operation/receipt")
}
