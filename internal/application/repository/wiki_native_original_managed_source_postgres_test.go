package repository

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/database"
	"github.com/Tencent/WeKnora/internal/testutil/feishulegacy"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// Source-stage regression only, no policy bridge/final grant. The actual
// FeishuLegacyStore executionFence requires PostgreSQL, so do NOT fabricate a
// SQLite active_attempt or claim the SQLite-only private callback ran here.
// Publication recipe: feishu_legacy_parent_postgres_test.go's Begin/Prepare/
// Publish/Receipt; generation: actual selected producer + trace + repo.Create.
type wikiNativeManagedPGFixture struct {
	db         *gorm.DB
	tenant     uint64
	kb, source string
	resource   *types.FeishuLegacyResource
	root, c    *types.WikiPage
}

func wikiNativeManagedPublicationPG(t *testing.T) *wikiNativeManagedPGFixture {
	t.Helper()
	dsn := feishulegacy.PrivateDSN(t)
	project, err := filepath.Abs("../../..")
	require.NoError(t, err)
	t.Chdir(project)
	require.NoError(t, database.RunMigrations(dsn))
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pool.Close()) })
	require.NoError(t, db.Exec(`CREATE INDEX wiki_native_original_hnsw3 ON embeddings
 USING hnsw ((embedding::halfvec(3)) halfvec_cosine_ops) WHERE dimension=3`).Error)
	tenant := &types.Tenant{ID: 809917, Name: "native-original-source-test", Status: "active"}
	require.NoError(t, db.Create(tenant).Error)
	model := &types.Model{ID: uuid.NewString(), TenantID: tenant.ID, Name: "fixture-embedding", Type: types.ModelTypeEmbedding}
	require.NoError(t, db.Create(model).Error)
	kb := &types.KnowledgeBase{ID: uuid.NewString(), TenantID: tenant.ID, Name: "Original source", Type: "document", EmbeddingModelID: model.ID}
	require.NoError(t, db.Create(kb).Error)
	ds := &types.DataSource{
		ID: uuid.NewString(), TenantID: tenant.ID, KnowledgeBaseID: kb.ID,
		Name: "Actual publication fixture", Type: "feishu", Status: "active", Config: types.JSON(`{}`),
	}
	require.NoError(t, db.Create(ds).Error)
	log := &types.SyncLog{
		ID: uuid.NewString(), DataSourceID: ds.ID, TenantID: tenant.ID,
		Status: types.SyncLogStatusRunning, ExecutionGeneration: 1, ExecutionClaimed: true,
	}
	require.NoError(t, db.Create(log).Error)
	publishCtx := types.WithSyncExecution(context.Background(), types.SyncExecution{
		DataSourceID: ds.ID, SyncLogID: log.ID, TenantID: tenant.ID, Generation: 1,
	})
	store := NewFeishuLegacyStore(db)
	stamp, err := store.ModelStamp(publishCtx, model.ID)
	require.NoError(t, err)
	body := "Managed grandparent managed parent managed root independently supported current source."
	digest := sha256.Sum256([]byte(body)) // source revision input, never a Wiki seal
	resource, attempt, err := store.Begin(publishCtx, ds, &types.FetchedItem{
		ExternalID: "native-original-managed-cloud", UpdatedAt: time.Date(2026, 12, 1, 1, 0, 0, 0, time.UTC),
	}, hex.EncodeToString(digest[:]))
	require.NoError(t, err)
	metadata, err := json.Marshal(map[string]string{"datasource_id": ds.ID, "external_id": resource.ExternalID})
	require.NoError(t, err)
	manifest := types.FeishuLegacyManifest{
		Knowledge: types.Knowledge{
			ID: resource.KnowledgeID, TenantID: tenant.ID, KnowledgeBaseID: kb.ID,
			Title: "Managed source", Type: "file", Channel: "feishu", FileHash: hex.EncodeToString(digest[:]), Metadata: types.JSON(metadata),
		},
		Chunks: []*types.Chunk{{
			ID: uuid.NewString(), TenantID: tenant.ID, KnowledgeBaseID: kb.ID,
			KnowledgeID: resource.KnowledgeID, Content: body, ChunkType: types.ChunkTypeText,
			IsEnabled: true, Metadata: types.JSON(`{}`),
		}},
		EmbeddingModelID: model.ID, KBConfigSHA256: LegacyKBConfigHash(kb), ModelStamp: stamp, Dimension: 3,
	}
	require.Len(t, manifest.Knowledge.FileHash, 64, "knowledges.file_hash is VARCHAR(64); supply the source revision digest")
	require.NoError(t, store.Prepare(publishCtx, ds, attempt, manifest, [][]float32{{1, 0, 0}}))
	receipt, err := store.Publish(publishCtx, ds, attempt)
	require.NoError(t, err)
	require.EqualValues(t, 1, receipt.Chunks)
	require.EqualValues(t, 1, receipt.Vectors)
	_, err = store.Receipt(publishCtx, resource, attempt)
	require.NoError(t, err)
	require.NoError(t, db.Where("id=?", resource.ID).Take(resource).Error)
	require.Equal(t, attempt.ID, resource.ActiveAttempt, "only actual Publish may supply this positive authority")
	require.Equal(t, "active", resource.State)
	var published types.Knowledge
	require.NoError(t, db.Where("id=?", resource.KnowledgeID).Take(&published).Error)
	require.Equal(t, "feishu", published.Channel)
	require.Equal(t, "enabled", published.EnableStatus)
	require.Equal(t, "completed", published.ParseStatus)

	cID := uuid.NewString()
	require.NoError(t, db.Create(&types.Knowledge{
		ID: cID, TenantID: tenant.ID, KnowledgeBaseID: kb.ID,
		Title: "Independent C", Type: "file", Channel: types.ChannelWeb, ParseStatus: "completed", EnableStatus: "enabled",
	}).Error)
	require.NoError(t, db.Create(&types.Chunk{
		ID: uuid.NewString(), TenantID: tenant.ID, KnowledgeBaseID: kb.ID,
		KnowledgeID: cID, Content: "Independent healthy C sibling source", ChunkType: types.ChunkTypeText, IsEnabled: true,
	}).Error)
	db = types.EnableLegacyReadGuards(db)
	db, err = types.EnableAssetLifecycleGuards(db)
	require.NoError(t, err)
	t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION", "true")
	t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION_KBS", kb.ID)
	t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION_ACTIVE_FILE", "")
	repo := NewWikiPageRepository(db)
	producer, _, err := BeginWikiDocumentRefreshGeneration(types.WithExecutionTenant(context.Background(), tenant.ID), repo, kb.ID, resource.KnowledgeID, cID)
	require.NoError(t, err)
	makePage := func(slug, title, parent, source string) *types.WikiPage {
		traced, trace := StartWikiInputTrace(producer, source)
		require.NotNil(t, trace, "the actual selected producer must narrow the genuine output closure")
		page := &types.WikiPage{
			ID: uuid.NewString(), TenantID: tenant.ID, KnowledgeBaseID: kb.ID,
			Slug: slug, Title: title, ParentSlug: parent, Content: title + " source-supported body", PageType: "concept",
			Status: "published", Version: 1, SourceRefs: types.StringArray{source}, LastEditSource: types.WikiEditSourcePipeline,
		}
		require.NoError(t, repo.Create(traced, page))
		var seal WikiMCPProvenance
		require.NoError(t, db.Where("page_id=?", page.ID).Take(&seal).Error)
		ids, err := wikiSelectedSealSources(seal.SourceVersions)
		require.NoError(t, err)
		require.Equal(t, map[string]bool{source: true}, ids, "do not fabricate or repair a positive seal in this test")
		return page
	}
	grand := makePage("concept/managed-grandparent", "Managed grandparent", "", resource.KnowledgeID)
	parent := makePage("concept/managed-parent", "Managed parent", grand.Slug, resource.KnowledgeID)
	root := makePage("concept/managed-root", "Managed root", parent.Slug, resource.KnowledgeID)
	c := makePage("concept/healthy-c", "Independent healthy C", "", cID)
	return &wikiNativeManagedPGFixture{db: db, tenant: tenant.ID, kb: kb.ID, source: ds.ID, resource: resource, root: root, c: c}
}

// Traversal is test orchestration, not a new source authority callback. Each
// node ALWAYS calls actual CheckLegacySourceRead, wikiPageReadProof (selected
// channel/dependency verifier, no prior proof), and verifyWikiSourceProof. This
// stage retains per-document lifecycle checks in CheckLegacySourceRead and the
// real row-bound SHA-256 seal, but deliberately does NOT claim the ordinary full-row
// CheckAssetWikiPageRead bridge: on an original unguarded Web context that path
// adds the separate KB-wide source projection. A real source-scope issuance
// site and complete ordinary row bridge remain pending V10 review. No body is
// returned here. The optional
// transition is solely an adversarial DB mutation before a parent, never a grant.
func (f *wikiNativeManagedPGFixture) originalSourceTree(ctx context.Context, target *types.WikiPage, transition func(*gorm.DB, int) error) (int, error) {
	verified := 0
	err := f.db.WithContext(types.WithAssetReadScope(ctx)).Transaction(func(tx *gorm.DB) error {
		path := map[string]bool{}
		var walk func(*types.WikiPage, int) error
		walk = func(page *types.WikiPage, depth int) error {
			if depth >= 64 || path[page.ID] {
				return ErrWikiMCPUnverified
			}
			path[page.ID] = true
			if transition != nil {
				if err := transition(tx, depth); err != nil {
					return err
				}
			}
			if types.LocalSourceContentRead(tx.Statement.Context) || types.WikiVerifiedReadActive(tx.Statement.Context) {
				return ErrWikiMCPUnverified
			}
			var seal WikiMCPProvenance
			if err := tx.Where("page_id=? AND tenant_id=? AND knowledge_base_id=?", page.ID, f.tenant, f.kb).Take(&seal).Error; err != nil {
				return err
			}
			ids, err := wikiSelectedSealSources(seal.SourceVersions)
			if err != nil {
				return err
			}
			for _, id := range wikiSelectionIDs(ids) {
				if err := types.CheckLegacySourceRead(tx, id, f.kb); err != nil {
					return err
				}
			}
			proof, err := wikiPageReadProof(tx, f.kb, page)
			if err != nil {
				return err
			}
			if err := verifyWikiSourceProof(tx, page, proof, true, ids); err != nil {
				return err
			}
			verified++
			if page.ParentSlug == "" {
				return nil
			}
			var parents []*types.WikiPage
			if err := tx.Raw("SELECT * FROM wiki_pages WHERE tenant_id=? AND knowledge_base_id=? AND slug=? AND deleted_at IS NULL LIMIT 2", f.tenant, f.kb, page.ParentSlug).Scan(&parents).Error; err != nil {
				return err
			}
			if len(parents) != 1 {
				return ErrWikiMCPUnverified
			}
			return walk(parents[0], depth+1)
		}
		return walk(target, 0)
	})
	return verified, err
}

func (f *wikiNativeManagedPGFixture) change(tx *gorm.DB, mode string) error {
	if strings.HasPrefix(mode, "resource_") {
		return tx.Exec("UPDATE feishu_legacy_resources SET state=? WHERE id=? AND tenant_id=? AND knowledge_base_id=?", strings.TrimPrefix(mode, "resource_"), f.resource.ID, f.tenant, f.kb).Error
	}
	return tx.Exec("UPDATE data_sources SET legacy_access_state=? WHERE id=? AND tenant_id=? AND knowledge_base_id=?", strings.TrimPrefix(mode, "datasource_"), f.source, f.tenant, f.kb).Error
}

func wikiNativeManagedRestrictionError(mode string) error {
	// Explicit revocation is denied by CheckAssetDocumentRead before the
	// legacy source/channel check. Temporary holds retain that distinct path.
	switch mode {
	case "resource_revoked", "datasource_revoked":
		return types.ErrAssetNotVisible
	case "resource_hold", "datasource_hold":
		return types.ErrLegacySourceRestricted
	default:
		panic("unknown managed-source test mode")
	}
}

func TestWikiOriginalManagedSourcePostgres(t *testing.T) {
	f := wikiNativeManagedPublicationPG(t)
	// Same ordinary Web actor construction as documentaccess.Web. Importing
	// that fixture here would cycle back through this internal repository test.
	web := func() context.Context {
		ctx := types.WithCaller(context.Background(), types.Caller{TenantID: f.tenant, UserID: "native-reader", Role: types.TenantRoleViewer})
		return types.WithExecutionTenant(types.WithPrincipal(ctx, types.Principal{Type: types.PrincipalWebUser, ID: "native-reader"}), f.tenant)
	}
	n, err := f.originalSourceTree(web(), f.root, nil)
	require.NoError(t, err)
	require.Equal(t, 3, n, "real baseline traverses both recursive parents with original-context production proof")
	for _, mode := range []string{"resource_hold", "resource_revoked", "datasource_hold", "datasource_revoked"} {
		for _, depth := range []int{0, 1, 2} {
			t.Run(fmt.Sprintf("%s/depth_%d", mode, depth), func(t *testing.T) {
				n, err := f.originalSourceTree(web(), f.root, func(tx *gorm.DB, current int) error {
					if current == depth {
						return f.change(tx, mode)
					}
					return nil
				})
				require.ErrorIs(t, err, wikiNativeManagedRestrictionError(mode))
				require.Equal(t, depth, n, "late parent transition must be rechecked, not granted from the already-verified child")
				// Rollback restored the source; now persist the same restrictive
				// state so SAME-KB C proves absence of a broad hide workaround.
				require.NoError(t, f.change(f.db, mode))
				t.Cleanup(func() {
					require.NoError(t, f.change(f.db, "resource_active"))
					require.NoError(t, f.change(f.db, "datasource_active"))
				})
				n, err = f.originalSourceTree(web(), f.c, nil)
				require.NoError(t, err)
				require.Equal(t, 1, n, "unrelated healthy C remains available under the actual selected channel protocol")
			})
		}
	}
	for _, mode := range []string{"managed_classification_error", "channel_dependency_error", "channel_cancellation"} {
		for _, depth := range []int{0, 1, 2} {
			t.Run(fmt.Sprintf("%s/depth_%d", mode, depth), func(t *testing.T) {
				failure := errors.New("actual ORIGINAL source dependency identity")
				ctx, cancel := context.WithCancel(web())
				defer cancel()
				calls := 0
				currentDepth, injected := -1, false
				inject := func(tx *gorm.DB) {
					calls++
					if currentDepth != depth || injected {
						return
					}
					injected = true
					if mode == "channel_cancellation" {
						cancel()
						_ = tx.AddError(tx.Statement.Context.Err())
					} else {
						_ = tx.AddError(failure)
					}
				}
				const hook = "test:native_original_source_failure"
				if mode == "managed_classification_error" {
					require.NoError(t, f.db.Callback().Row().Before("gorm:row").Register(hook, func(tx *gorm.DB) {
						if strings.Contains(tx.Statement.SQL.String(), "AS personal") && strings.Contains(tx.Statement.SQL.String(), "feishu_personal") {
							inject(tx)
						}
					}))
					defer f.db.Callback().Row().Remove(hook)
				} else {
					require.NoError(t, f.db.Callback().Query().Before("gorm:query").Register(hook, func(tx *gorm.DB) {
						if tx.Statement.Table == "feishu_legacy_resources" {
							inject(tx)
						}
					}))
					defer f.db.Callback().Query().Remove(hook)
				}
				n, err := f.originalSourceTree(ctx, f.root, func(_ *gorm.DB, actualDepth int) error {
					currentDepth = actualDepth // fault location only, never source permission
					return nil
				})
				if mode == "channel_cancellation" {
					require.ErrorIs(t, err, context.Canceled)
				} else {
					require.ErrorIs(t, err, failure)
				}
				require.True(t, injected, "the actual repeated root/parent source callback must reach the injected dependency")
				require.Positive(t, calls)
				require.Equal(t, depth, n)
			})
		}
	}
	n, err = f.originalSourceTree(web(), f.root, nil)
	require.NoError(t, err, "all genuine source/seal assertions remain valid after isolated negative cases")
	require.Equal(t, 3, n)
}
