package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/config"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/models/physicalcall"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/hibiken/asynq"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/redis/go-redis/v9"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const abortPaidSlug = "concept/unknown-paid"

type abortProgressLog struct {
	mu   sync.Mutex
	data bytes.Buffer
}

func (l *abortProgressLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.data.Write(p)
}

func (l *abortProgressLog) text() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.data.String()
}

type abortProgressTransport struct{ next http.RoundTripper }

func (tr abortProgressTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	phase, _ := types.LLMCallMetadataFromContext(req.Context())
	metadata, _ := physicalcall.MetadataFromContext(req.Context())
	clone.Header.Set("X-Synthetic-Phase", phase)
	clone.Header.Set("X-Synthetic-Page", metadata.WikiPageSlug)
	clone.Header.Set("X-Synthetic-Request-Hash", metadata.PromptHash)
	return tr.next.RoundTrip(clone)
}

// Responses depend only on the real phase and input, including cache hits.
func abortProgressResponse(phase, page, prompt string) (string, error) {
	slug, title := abortPaidSlug, "Historical Paid Policy"
	if strings.Contains(prompt, "HEALTHY_PROGRESS_INPUT") || strings.Contains(prompt, "concept/healthy-progress") {
		slug, title = "concept/healthy-progress", "Healthy Progress"
	}
	if strings.Contains(prompt, "HEALTHY_LATER_INPUT") || strings.Contains(prompt, "concept/healthy-later") {
		slug, title = "concept/healthy-later", "Healthy Later"
	}
	switch phase {
	case "wiki_candidate_slug", "wiki_knowledge_extract":
		if !strings.Contains(prompt, "ABORT_PAID_INPUT") && !strings.Contains(prompt, "HEALTHY_PROGRESS_INPUT") &&
			!strings.Contains(prompt, "HEALTHY_LATER_INPUT") {
			return "", errors.New("synthetic extraction must contain its actual source marker")
		}
		return fmt.Sprintf(`{"entities":[],"concepts":[{"name":%q,"slug":%q,`+
			`"aliases":[],"description":%q,"details":"Verified operational procedures"}]}`, title, slug, title), nil
	case "wiki_chunk_citation":
		return fmt.Sprintf(`{"citations":{%q:["c000"]},"new_slugs":[]}`, slug), nil
	case "wiki_summary":
		return fmt.Sprintf("SUMMARY: Verified policy summary.\n\n# %s\n\nCovers [[%s|%s]].", title, slug, title), nil
	case "wiki_deduplication":
		return `{"merges":{}}`, nil
	case "wiki_taxonomy_plan":
		return fmt.Sprintf(`{"assignments":[{"slug":%q,"path":["Policy"]}]}`, slug), nil
	case "wiki_page_modify":
		if page != abortPaidSlug && page != "concept/healthy-progress" && page != "concept/healthy-later" {
			return "", fmt.Errorf("unexpected synthetic page %q", page)
		}
		return fmt.Sprintf("# %s\n\nVerified operational policy and current procedures for %s.", title, slug), nil
	case "wiki_index_intro":
		return "# Wiki Index\n\nVerified operational policies.", nil
	default:
		return "", fmt.Errorf("unexpected synthetic phase %q", phase)
	}
}

type abortProgressFixture struct {
	t               *testing.T
	db              *gorm.DB
	svc             *wikiIngestService
	ctx             context.Context
	payload         []byte
	logs            abortProgressLog
	paidRequests    atomic.Int64
	healthyRequests atomic.Int64
}

func newAbortProgressFixture(t *testing.T) *abortProgressFixture {
	t.Helper()
	if os.Getenv("WIKI_SELECTION_NATIVE_TEST") != "true" || os.Getenv("REDIS_ADDR") == "" {
		if os.Getenv("REQUIRE_WIKI_ABORT_PROGRESS_POSTGRES") == "1" {
			t.Fatal("ordinary abort regression requires isolated PostgreSQL and Redis")
		}
		t.Skip("isolated PostgreSQL and Redis not configured")
	}
	t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION", "true")
	t.Setenv("KNOWHUB_WIKI_PHYSICAL_CALLS", "1")
	t.Setenv("KNOWHUB_WIKI_PAGE_RECOVERY", "1")
	seed := prepareWikiSelectionFixture(t)
	f := &abortProgressFixture{t: t, db: types.EnableLegacyReadGuards(seed.DB)}
	require.NoError(t, repository.InitializeWikiSourceGuardTransactions(f.db))
	require.Equal(t, "postgres", f.db.Name())
	log := logrus.New()
	log.SetOutput(&f.logs)
	f.ctx = types.WithExecutionTenant(context.WithValue(context.Background(), types.LoggerContextKey,
		logrus.NewEntry(log)), 1)
	for id, body := range map[string]string{
		"abort-paid": "ABORT_PAID_INPUT Historical policy with retained paid generation and operational procedures.",
		"abort-next": "HEALTHY_PROGRESS_INPUT Independent healthy policy " +
			"with current procedures and responsibilities.",
		"abort-later": "HEALTHY_LATER_INPUT Separate later source with different procedures and ownership.",
	} {
		addWikiSelectionDocument(t, f.db, id, "web", "finalizing", "enabled")
		require.NoError(t, f.db.Model(&types.Knowledge{}).Where("id=?", id).Updates(map[string]any{
			"pending_subtasks_count": 1, "summary_status": types.SummaryStatusCompleted,
		}).Error)
		require.NoError(t, f.db.Model(&types.Chunk{}).Where("knowledge_id=?", id).Update("content",
			body+" This verified source supplies sufficient detail for complete Wiki extraction and citation.").Error)
	}
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		var request []json.RawMessage
		var messages []chat.Message
		if err != nil || json.Unmarshal(raw, &request) != nil || len(request) == 0 ||
			json.Unmarshal(request[0], &messages) != nil {
			http.Error(w, "synthetic request invalid", http.StatusBadRequest)
			return
		}
		var prompt strings.Builder
		for _, message := range messages {
			prompt.WriteString(message.Content)
			prompt.WriteByte('\n')
		}
		phase, page := r.Header.Get("X-Synthetic-Phase"), r.Header.Get("X-Synthetic-Page")
		if phase == "wiki_page_modify" && page == "concept/healthy-progress" {
			f.healthyRequests.Add(1)
		}
		t.Logf("synthetic request phase=%s page=%s hash=%s", phase, page, r.Header.Get("X-Synthetic-Request-Hash"))
		content, err := abortProgressResponse(phase, page, prompt.String())
		if err != nil {
			t.Errorf("synthetic phase response: %v", err)
			http.Error(w, "synthetic phase mismatch", http.StatusBadRequest)
			return
		}
		if phase == "wiki_page_modify" && page == abortPaidSlug {
			f.paidRequests.Add(1)
			w.Header().Set("Content-Length", "1024")
			_, _ = io.WriteString(w, `{"content":"incomplete`)
			return
		}
		_ = json.NewEncoder(w).Encode(types.ChatResponse{Content: content, FinishReason: "stop"})
	}))
	t.Cleanup(provider.Close)
	svc, recorded := checkpointTestComposition(f.db, provider)
	inner := recorded.(*legacyGuardedChat).inner.(*usageRecordingChat).inner.(*checkpointProviderChat)
	inner.client.Transport = abortProgressTransport{next: inner.client.Transport}
	metadata := svc.modelService.(*checkpointModelMetadata)
	svc.modelService = &boundedSourceTestModels{checkpointModelMetadata: metadata, chatModel: recorded}
	kb := &wikiGuardKBService{kb: &types.KnowledgeBase{
		ID: "public-two", TenantID: 1, SummaryModelID: recorded.GetModelID(),
		IndexingStrategy: types.IndexingStrategy{WikiEnabled: true},
		WikiConfig:       &types.WikiConfig{IngestBatchSize: 1},
	}}
	svc.kbService, svc.wikiService.(*wikiPageService).kbService = kb, kb
	svc.knowledgeRepo = repository.NewKnowledgeRepository(f.db)
	svc.knowledgeSvc = &knowledgeService{
		repo: svc.knowledgeRepo, config: &config.Config{PersonalMCP: &config.PersonalMCPConfig{Enabled: true}},
	}
	svc.pendingRepo = repository.NewTaskPendingOpsRepository(f.db)
	svc.deadLetterRepo = repository.NewTaskDeadLetterRepository(f.db)
	svc.task = &wikiGuardTaskQueue{}
	client := redis.NewClient(&redis.Options{Addr: os.Getenv("REDIS_ADDR"), DB: 14})
	require.NoError(t, client.Ping(f.ctx).Err())
	t.Cleanup(func() { _ = client.Close() })
	svc.redisClient, f.svc = client, svc
	var err error
	f.payload, err = json.Marshal(WikiIngestPayload{TenantID: 1, KnowledgeBaseID: "public-two"})
	require.NoError(t, err)
	return f
}

func (f *abortProgressFixture) enqueue(id string) types.TaskPendingOp {
	f.t.Helper()
	raw, err := json.Marshal(WikiPendingOp{Op: WikiOpIngest, KnowledgeID: id, Attempt: 1})
	require.NoError(f.t, err)
	op := types.TaskPendingOp{
		TenantID: 1, TaskType: wikiTaskType, Scope: wikiTaskScope, ScopeID: "public-two",
		Op: WikiOpIngest, DedupKey: id, Payload: raw, EnqueuedAt: time.Now().UTC(),
	}
	require.NoError(f.t, f.db.Create(&op).Error)
	return op
}

func (f *abortProgressFixture) run() error {
	return f.svc.ProcessWikiIngest(f.ctx, asynq.NewTask(types.TypeWikiIngest, f.payload))
}

type abortPublicationProbe struct {
	hits      atomic.Int64
	once      sync.Once
	remaining time.Duration
	timedOut  bool
	state     *wikiPostErrors
}

func (f *abortProgressFixture) publicationFault(cause error, wait bool) (*abortPublicationProbe, func()) {
	f.t.Helper()
	p := &abortPublicationProbe{}
	const name = "test:abort_publication"
	require.NoError(f.t, f.db.Callback().Query().Before("gorm:query").Register(name, func(tx *gorm.DB) {
		state, post := tx.Statement.Context.Value(wikiPostErrorsKey{}).(*wikiPostErrors)
		locking, locked := tx.Statement.Clauses["FOR"].Expression.(clause.Locking)
		where, _ := tx.Statement.Clauses["WHERE"].Expression.(clause.Where)
		publication := false
		for _, expression := range where.Exprs {
			if raw, ok := expression.(clause.Expr); ok &&
				raw.SQL == "tenant_id=? AND knowledge_base_id=? AND slug IN ?" {
				publication = true
			}
		}
		// Exclude sanitizer/backlink writes that also lock wiki_pages in the
		// postprocess context. This is PublishVerifiedWikiDrafts' exact query.
		if !post || tx.Statement.Table != "wiki_pages" || !locked || locking.Strength != "UPDATE" || !publication {
			return
		}
		p.hits.Add(1)
		p.state = state
		if !wait {
			require.ErrorIs(f.t, tx.AddError(cause), cause)
			return
		}
		p.once.Do(func() {
			deadline, ok := tx.Statement.Context.Deadline()
			if ok {
				p.remaining = time.Until(deadline)
			}
			<-tx.Statement.Context.Done()
			p.timedOut = errors.Is(tx.Statement.Context.Err(), context.DeadlineExceeded)
		})
		require.ErrorIs(f.t, tx.AddError(tx.Statement.Context.Err()), context.DeadlineExceeded)
	}))
	var removed sync.Once
	remove := func() { removed.Do(func() { require.NoError(f.t, f.db.Callback().Query().Remove(name)) }) }
	f.t.Cleanup(remove)
	return p, remove
}

type abortUnknownCheckpoint struct {
	CheckpointKey, OwnerToken, BatchToken, State, LastErrorClass string
	GenerationAttempts                                           int
	ResultSHA256                                                 *string
	HasResult                                                    bool
}

func (f *abortProgressFixture) checkpoint() abortUnknownCheckpoint {
	f.t.Helper()
	var row abortUnknownCheckpoint
	require.NoError(f.t, f.db.Table("wiki_generation_checkpoints").Select(
		"checkpoint_key,owner_token,batch_token,state,last_error_class,generation_attempts,"+
			"result_sha256,result_json IS NOT NULL AS has_result",
	).Where("page_slug=? AND state=?", abortPaidSlug, "generating").Take(&row).Error)
	require.Equal(f.t, "generation_result_unresolved", row.LastErrorClass)
	require.Nil(f.t, row.ResultSHA256)
	require.False(f.t, row.HasResult)
	return row
}

func (f *abortProgressFixture) assertRetained(op types.TaskPendingOp, failures int) {
	f.t.Helper()
	var saved types.TaskPendingOp
	require.NoError(f.t, f.db.First(&saved, op.ID).Error)
	require.Equal(f.t, failures, saved.FailCount)
	require.Nil(f.t, saved.ClaimedAt)
	require.Equal(f.t, op.TenantID, saved.TenantID)
	require.Equal(f.t, op.DedupKey, saved.DedupKey)
	require.Equal(f.t, op.Scope, saved.Scope)
	require.Equal(f.t, op.ScopeID, saved.ScopeID)
	require.JSONEq(f.t, string(op.Payload), string(saved.Payload))
	var doc types.Knowledge
	require.NoError(f.t, f.db.First(&doc, "id=?", op.DedupKey).Error)
	require.Equal(f.t, types.ParseStatusFinalizing, doc.ParseStatus)
	require.Equal(f.t, 1, doc.PendingSubtasksCount)
	require.Equal(f.t, "enabled", doc.EnableStatus)
}

func (f *abortProgressFixture) assertSealedDraft() {
	f.t.Helper()
	// Metadata proves the pending publication precondition, not read authority.
	var page struct{ ID, Status string }
	require.NoError(f.t, f.db.Table("wiki_pages").Select("id,status").
		Where("tenant_id=1 AND knowledge_base_id='public-two' AND slug='summary/abort-paid'").Take(&page).Error)
	require.Equal(f.t, types.WikiPageStatusDraft, page.Status)
	var seals int64
	require.NoError(f.t, f.db.Model(&repository.WikiMCPProvenance{}).
		Where("tenant_id=1 AND knowledge_base_id='public-two' AND page_id=?", page.ID).Count(&seals).Error)
	require.EqualValues(f.t, 1, seals)
}

func (f *abortProgressFixture) seedPaidDraft() (types.TaskPendingOp, abortUnknownCheckpoint) {
	f.t.Helper()
	op := f.enqueue("abort-paid")
	p, remove := f.publicationFault(errors.New("synthetic publication unavailable"), false)
	require.NoError(f.t, f.db.Exec(`CREATE FUNCTION reject_abort_handoff() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN IF NEW.task_type='wiki:finalize' THEN RAISE EXCEPTION 'synthetic handoff unavailable';
 END IF; RETURN NEW; END $$;
 CREATE TRIGGER reject_abort_handoff BEFORE INSERT OR UPDATE ON task_pending_ops
 FOR EACH ROW EXECUTE FUNCTION reject_abort_handoff()`).Error)
	require.ErrorContains(f.t, f.run(), "synthetic handoff unavailable")
	require.NoError(f.t, f.db.Exec("DROP TRIGGER reject_abort_handoff ON task_pending_ops").Error)
	remove()
	require.EqualValues(f.t, 1, p.hits.Load())
	require.True(f.t, p.state.hasFailure())
	f.assertSealedDraft()
	f.assertRetained(op, 0)
	require.EqualValues(f.t, 1, f.paidRequests.Load())
	return op, f.checkpoint()
}

func (f *abortProgressFixture) assertPublicationDeadline(p *abortPublicationProbe) {
	f.t.Helper()
	require.EqualValues(f.t, 1, p.hits.Load(), "must hit the actual publication FOR UPDATE once")
	require.True(f.t, p.timedOut, "the real tail must expire without an ownership fault injection")
	require.InDelta(f.t, 32, p.remaining.Seconds(), 5, "one affected draft retains the 32s tail budget")
	require.True(f.t, p.state.hasFailure(), "publication records the error before ownership classification")
	require.EqualValues(f.t, 1, f.paidRequests.Load(), "never replay the historical paid request")
	f.assertSealedDraft()
}

// Only the explicit a42f single-file CI step runs this baseline. A healthy
// source's ownership error cannot satisfy this independent reproduction.
func TestWikiIngestAbortBaselinePostgres(t *testing.T) {
	if os.Getenv("WIKI_ABORT_PINNED_BASELINE") != "1" {
		t.Skip("requires the explicitly pinned a42f production file")
	}
	f := newAbortProgressFixture(t)
	op, checkpoint := f.seedPaidDraft()
	next := f.enqueue("abort-next")
	p, _ := f.publicationFault(nil, true)
	var ownership *wikiOwnershipReadError
	require.ErrorAs(t, f.run(), &ownership)
	require.ErrorIs(t, ownership.Cause(), context.DeadlineExceeded)
	require.Contains(t, f.logs.text(), fmt.Sprintf("stage=first_add_postprocess operation_id=%d ", op.ID))
	f.assertPublicationDeadline(p)
	f.assertRetained(op, 0)
	f.assertRetained(next, 0)
	require.Equal(t, checkpoint, f.checkpoint())
}

func TestWikiIngestAbortProgressPostgres(t *testing.T) {
	f := newAbortProgressFixture(t)
	op, checkpoint := f.seedPaidDraft()
	next := f.enqueue("abort-next")
	p, remove := f.publicationFault(nil, true)
	require.NoError(t, f.run(), "historical Busy must settle before redundant ownership read")
	f.assertPublicationDeadline(p)
	f.assertRetained(op, 1)
	f.assertRetained(next, 0)
	require.NotContains(t, f.logs.text(), fmt.Sprintf("stage=first_add_postprocess operation_id=%d ", op.ID))
	require.Equal(t, checkpoint, f.checkpoint())
	remove()
	require.NoError(t, f.run())
	var doc types.Knowledge
	require.NoError(t, f.db.First(&doc, "id=?", "abort-next").Error)
	require.Equal(t, types.ParseStatusCompleted, doc.ParseStatus)
	require.Zero(t, doc.PendingSubtasksCount)
	require.NoError(t, f.svc.ProcessWikiFinalize(f.ctx, asynq.NewTask(types.TypeWikiFinalize, f.payload)))
	require.Contains(t, f.logs.text(), "index_rebuilt=true")
	lane, err := f.svc.pendingRepo.PendingCount(f.ctx, wikiFinalizeTaskType, wikiTaskScope, "public-two")
	require.NoError(t, err)
	require.Zero(t, lane)
	page, err := f.svc.wikiService.GetPageBySlug(f.ctx, "public-two", "concept/healthy-progress")
	require.NoError(t, err)
	require.Contains(t, []string(page.SourceRefs), "abort-next")
	require.Contains(t, []string(page.InLinks), "summary/abort-next")
	summary, err := f.svc.wikiService.GetPageBySlug(f.ctx, "public-two", "summary/abort-next")
	require.NoError(t, err)
	require.Contains(t, []string(summary.OutLinks), page.Slug)
	var seals int64
	require.NoError(t, f.db.Model(&repository.WikiMCPProvenance{}).Where("page_id=?", page.ID).Count(&seals).Error)
	require.EqualValues(t, 1, seals)
	hits, err := f.svc.wikiService.SearchPages(f.ctx, "public-two", "Healthy Progress", 10)
	require.NoError(t, err)
	var found bool
	for _, hit := range hits {
		found = found || hit.ID == page.ID
	}
	require.True(t, found, "the naturally completed source must be searchable")
	f.assertRetained(op, 1)
	require.Equal(t, checkpoint, f.checkpoint())
	require.EqualValues(t, 1, f.paidRequests.Load())
}

func TestWikiIngestAbortOwnershipPostgres(t *testing.T) {
	for _, cause := range []error{context.DeadlineExceeded, context.Canceled, &pgconn.PgError{Code: "08006"}} {
		t.Run(wikiOwnershipErrorClass(cause), func(t *testing.T) {
			f := newAbortProgressFixture(t)
			op := f.enqueue("abort-next")
			_, _ = f.publicationFault(errors.New("synthetic publication unavailable"), false)
			const name = "test:abort_healthy_ownership"
			// Fail the necessary ownership query itself, independently of the
			// exhausted publication tail covered by the dedicated regression.
			require.NoError(t, f.db.Callback().Query().Before("gorm:query").Register(name, func(tx *gorm.DB) {
				state, post := tx.Statement.Context.Value(wikiPostErrorsKey{}).(*wikiPostErrors)
				if post && state.hasFailure() && tx.Statement.Table == "knowledges" {
					require.ErrorIs(t, tx.AddError(cause), cause)
				}
			}))
			t.Cleanup(func() { require.NoError(t, f.db.Callback().Query().Remove(name)) })
			var ownership *wikiOwnershipReadError
			require.ErrorAs(t, f.run(), &ownership)
			require.ErrorIs(t, ownership.Cause(), cause)
			require.Contains(t, f.logs.text(), fmt.Sprintf("stage=first_add_postprocess operation_id=%d ", op.ID))
			f.assertRetained(op, 0)
			require.Zero(t, f.paidRequests.Load())
		})
	}
}
