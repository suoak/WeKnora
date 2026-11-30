package service

// This audit harness is built separately from the product. It accepts private
// snapshots only at runtime and can write only the existing owned PG fixture.
import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/models/physicalcall"
	"github.com/Tencent/WeKnora/internal/types"
	secutils "github.com/Tencent/WeKnora/internal/utils"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type privateWikiCanaryCase struct {
	Tenant                       uint64
	KB, Document, Title, Details string
	Tables                       map[string][]json.RawMessage
}

type privateWikiCanaryInput struct {
	Confirmation  string
	Model         json.RawMessage
	ModelTenant   json.RawMessage
	SSRFWhitelist string
	Cases         []privateWikiCanaryCase
}

type privateWikiCanaryBudget struct {
	physicalcall.Recorder
	started     atomic.Int64
	knownTokens atomic.Int64
	unknown     atomic.Int64
}

func (b *privateWikiCanaryBudget) Start(ctx context.Context, call physicalcall.Started) error {
	if b.knownTokens.Load() >= 1000000 || b.unknown.Load() > 0 || b.started.Add(1) > 5 {
		return physicalcall.ErrLedgerUnavailable
	}
	return b.Recorder.Start(ctx, call)
}

func (b *privateWikiCanaryBudget) Finish(ctx context.Context, call physicalcall.Finished) error {
	if call.Usage.InputTokens == nil || call.Usage.OutputTokens == nil {
		b.unknown.Add(1)
	} else {
		b.knownTokens.Add(*call.Usage.InputTokens + *call.Usage.OutputTokens)
	}
	return b.Recorder.Finish(ctx, call)
}

func privateWikiCanaryInsert(t *testing.T, db *gorm.DB, table string, rows []json.RawMessage) {
	t.Helper()
	allowed := map[string]bool{"tenants": true, "models": true, "knowledge_bases": true, "knowledges": true, "chunks": true, "data_sources": true, "feishu_legacy_resources": true}
	require.True(t, allowed[table])
	var columns []string
	require.NoError(t, db.Raw(`SELECT column_name FROM information_schema.columns
WHERE table_schema='public' AND table_name=? AND is_generated='NEVER' AND is_identity='NO'
ORDER BY ordinal_position`, table).Scan(&columns).Error)
	require.NotEmpty(t, columns)
	quoted := make([]string, len(columns))
	pattern := regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)
	for i, column := range columns {
		require.Regexp(t, pattern, column)
		quoted[i] = `"` + column + `"`
	}
	fields := strings.Join(quoted, ",")
	for _, row := range rows {
		require.True(t, json.Valid(row))
		require.NoError(t, db.Exec("INSERT INTO "+table+"("+fields+") SELECT "+fields+
			" FROM jsonb_populate_record(NULL::"+table+",CAST(? AS jsonb)) ON CONFLICT DO NOTHING", string(row)).Error)
	}
}

func TestWikiRecoveryPrivateRealSourceCanary(t *testing.T) {
	path := os.Getenv("WIKI_REAL_CANARY_FILE")
	if path == "" {
		t.Skip("private offline canary input is not configured")
	}
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Zero(t, info.Mode().Perm()&0077, "private snapshot must not be group/world-readable")
	require.Less(t, info.Size(), int64(32<<20))
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	sum := sha256.Sum256(raw)
	require.Equal(t, os.Getenv("WIKI_REAL_CANARY_SHA256"), hex.EncodeToString(sum[:]))
	var input privateWikiCanaryInput
	require.NoError(t, json.Unmarshal(raw, &input))
	require.Equal(t, "bounded-offline-wiki-canary", input.Confirmation)
	require.GreaterOrEqual(t, len(input.Cases), 1)
	require.LessOrEqual(t, len(input.Cases), 5)
	_, offset := time.Now().Zone()
	require.Equal(t, 8*3600, offset, "match original APP timezone before process startup")
	t.Setenv("SSRF_WHITELIST", input.SSRFWhitelist)
	secutils.SetSSRFWhitelistFromRaw(input.SSRFWhitelist)
	var modelRow types.Model
	require.NoError(t, json.Unmarshal(input.Model, &modelRow))
	require.Equal(t, "f3c2beaa-3c50-432b-b3bd-41c929feb086", modelRow.ID)
	require.Equal(t, types.ModelSourceRemote, modelRow.Source)
	require.NotEmpty(t, modelRow.Parameters.APIKey)
	report := map[string]any{
		"input_sha256": hex.EncodeToString(sum[:]), "production_business_changes": 0,
		"scope":          "bounded original-source samples in an isolated owned database, not full production KBs or MCP evaluation",
		"provider_model": modelRow.Name, "cases": []any{},
	}
	for _, sample := range input.Cases {
		sample := sample
		t.Run(sample.KB, func(t *testing.T) {
			require.NotZero(t, sample.Tenant)
			require.NotEmpty(t, sample.KB)
			require.NotEmpty(t, sample.Document)
			require.NotEmpty(t, sample.Details)
			require.LessOrEqual(t, len(sample.Details), 128<<10)
			f := wikiCheckpointFixture(t)
			// Export even failed/unknown attempts before the owned fixture is
			// dropped. The surrounding runner retains its PG volume on a hard
			// process death, when Go cleanup cannot execute.
			t.Cleanup(func() {
				bounded, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				pool, err := f.DB.DB()
				if err != nil {
					t.Errorf("cannot capture private canary ledger: %v", err)
					return
				}
				var physical, checkpoints []byte
				err = pool.QueryRowContext(bounded, `SELECT COALESCE(jsonb_agg(to_jsonb(p)
ORDER BY request_started_at,physical_call_id),'[]'::jsonb) FROM physical_model_calls p`).Scan(&physical)
				if err != nil {
					t.Errorf("cannot retain private physical attempts: %v", err)
					return
				}
				err = pool.QueryRowContext(bounded, `SELECT COALESCE(jsonb_agg(jsonb_build_object(
'checkpoint_key',checkpoint_key,'state',state,'result_sha256',result_sha256,
'generation_attempts',generation_attempts,'reuse_attempts',reuse_attempts,'restored',restored,
'completed_acknowledgements',completed_acknowledgements,'last_error_class',last_error_class)),
'[]'::jsonb) FROM wiki_generation_checkpoints`).Scan(&checkpoints)
				if err != nil {
					t.Errorf("cannot retain private recovery states: %v", err)
					return
				}
				evidence := map[string]any{"kb": sample.KB, "test_failed": t.Failed(), "physical_calls": json.RawMessage(physical), "checkpoint_metadata": json.RawMessage(checkpoints)}
				encoded, err := json.MarshalIndent(evidence, "", "  ")
				if err == nil {
					err = os.WriteFile(os.Getenv("WIKI_REAL_CANARY_REPORT")+"."+sample.KB+".audit.json", encoded, 0600)
				}
				if err != nil {
					t.Errorf("cannot persist private canary evidence: %v", err)
				}
			})
			for _, table := range []string{"tenants", "knowledge_bases", "knowledges", "data_sources", "feishu_legacy_resources", "chunks"} {
				privateWikiCanaryInsert(t, f.DB, table, sample.Tables[table])
			}
			privateWikiCanaryInsert(t, f.DB, "tenants", []json.RawMessage{input.ModelTenant})
			privateWikiCanaryInsert(t, f.DB, "models", []json.RawMessage{input.Model})
			models := NewModelService(repository.NewModelRepository(f.DB), repository.NewKnowledgeBaseRepository(f.DB), nil, nil, nil, nil)
			budget := &privateWikiCanaryBudget{Recorder: repository.NewPhysicalModelRecorder(f.DB)}
			AttachPhysicalModelRecorder(models, budget)
			pages := &wikiPageService{repo: repository.NewWikiPageRepository(f.DB)}
			svc := &wikiIngestService{wikiService: pages, knowledgeSvc: &knowledgeService{repo: repository.NewKnowledgeRepository(f.DB)}, chunkRepo: repository.NewChunkRepository(f.DB), modelService: models}
			bounded, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
			defer cancel()
			base := types.WithExecutionTenant(bounded, sample.Tenant)
			model, err := models.GetChatModel(base, modelRow.ID)
			require.NoError(t, err)
			pageID := uuid.NewString()
			slug := "concept/private-cost-canary"
			update := SlugUpdate{
				Slug: slug, Type: types.WikiPageTypeConcept, KnowledgeID: sample.Document, SourceRef: sample.Document,
				DocTitle: sample.Title, Language: "zh-CN", OperationID: 17,
				Item: extractedItem{Slug: slug, Name: sample.Title, Description: sample.Title, Details: sample.Details},
			}
			var sourceRevision, sourceContent, prompt string
			arms := []any{}
			for _, arm := range []struct {
				Name, Flag string
				Calls      int64
			}{{"original_page_path", "0", 2}, {"durable_page_recovery", "1", 1}} {
				t.Setenv("KNOWHUB_WIKI_PAGE_RECOVERY", arm.Flag)
				require.NoError(t, f.DB.Exec("DELETE FROM wiki_pages WHERE knowledge_base_id=?", sample.KB).Error)
				ctx, err := repository.BeginWikiMCPGeneration(base, pages.repo, sample.KB)
				require.NoError(t, err)
				ctx = repository.WithWikiRecoveryBatch(ctx)
				revision, content, ok := repository.WikiPhysicalSourceFingerprints(ctx, nil)
				require.True(t, ok)
				if sourceRevision == "" {
					sourceRevision, sourceContent = revision, content
				} else {
					require.Equal(t, sourceRevision, revision)
					require.Equal(t, sourceContent, content)
				}
				require.NoError(t, pages.repo.Create(ctx, &types.WikiPage{
					ID: pageID, TenantID: sample.Tenant, KnowledgeBaseID: sample.KB,
					Slug: slug, Title: sample.Title, Content: "", PageType: types.WikiPageTypeConcept, Status: types.WikiPageStatusPublished,
					SourceRefs: types.StringArray{sample.Document}, Version: 1,
				}))
				require.NoError(t, f.DB.Exec(`CREATE FUNCTION canary_refuse_page_write() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN IF NEW.slug='concept/private-cost-canary' THEN RAISE EXCEPTION 'controlled private audit page-write failure';
END IF; RETURN NEW; END $$;
CREATE TRIGGER canary_refuse_page_write BEFORE UPDATE ON wiki_pages FOR EACH ROW EXECUTE FUNCTION canary_refuse_page_write()`).Error)
				start := budget.started.Load()
				started := time.Now()
				_, _, _, err = svc.reduceSlugUpdates(ctx, model, sample.KB, slug, []SlugUpdate{update}, 1, svc.newWikiBatchContext(sample.KB, nil), nil)
				require.Error(t, err, "the injected page write must fail after the provider response")
				require.NoError(t, f.DB.Exec("DROP TRIGGER canary_refuse_page_write ON wiki_pages; DROP FUNCTION canary_refuse_page_write()").Error)
				fresh, err := repository.BeginWikiMCPGeneration(base, pages.repo, sample.KB)
				require.NoError(t, err)
				fresh = repository.WithWikiRecoveryBatch(fresh)
				_, _, _, err = svc.reduceSlugUpdates(fresh, model, sample.KB, slug, []SlugUpdate{update}, 1, svc.newWikiBatchContext(sample.KB, nil), nil)
				require.NoError(t, err)
				require.Equal(t, arm.Calls, budget.started.Load()-start)
				page, err := pages.GetPageBySlug(fresh, sample.KB, slug)
				require.NoError(t, err)
				require.NotEmpty(t, page.Content)
				var calls []struct {
					PhysicalCallID, ProviderRequestID, Outcome, PersistenceStatus string
					InputTokens, OutputTokens, CachedInputTokens                  *int64
					Metadata                                                      json.RawMessage
				}
				require.NoError(t, f.DB.Table("physical_model_calls").Where("metadata->>'knowledge_base_id'=?", sample.KB).Order("request_started_at").Find(&calls).Error)
				require.Len(t, calls, int(budget.started.Load()))
				for _, call := range calls {
					var metadata physicalcall.Metadata
					require.NoError(t, json.Unmarshal(call.Metadata, &metadata))
					if prompt == "" {
						prompt = metadata.PromptHash
					} else {
						require.Equal(t, prompt, metadata.PromptHash, "identical first-page inputs and model options")
					}
				}
				arms = append(arms, map[string]any{"name": arm.Name, "physical_calls": budget.started.Load() - start, "elapsed_seconds": time.Since(started).Seconds(), "cumulative_calls": calls})
			}
			require.Zero(t, budget.unknown.Load(), "unknown usage cannot be claimed as a token cost comparison")
			report["cases"] = append(report["cases"].([]any), map[string]any{"tenant": sample.Tenant, "kb": sample.KB, "document": sample.Document, "source_revision": sourceRevision, "source_content": sourceContent, "arms": arms})
			encoded, err := json.MarshalIndent(report, "", "  ")
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(os.Getenv("WIKI_REAL_CANARY_REPORT"), encoded, 0600))
			t.Logf("private source canary completed: original=2 HTTP, recovery=1 HTTP; known tokens=%d; production writes=0", budget.knownTokens.Load())
		})
	}
}
