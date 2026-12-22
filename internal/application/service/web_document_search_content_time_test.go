package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	fixture "github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm/logger"
)

type webClockRows struct {
	interfaces.KnowledgeRepository
	reader  repository.ContentTimeRepository
	batches [][]types.DocumentContentClockKey
	after   func()
	fail    bool
}

func (r *webClockRows) ListKnowledgePageIdentities(ctx context.Context, tenant uint64, kb string,
	page *types.Pagination, filter types.KnowledgeListFilter,
) ([]string, int64, error) {
	return r.KnowledgeRepository.(interface {
		ListKnowledgePageIdentities(context.Context, uint64, string, *types.Pagination,
			types.KnowledgeListFilter) ([]string, int64, error)
	}).ListKnowledgePageIdentities(ctx, tenant, kb, page, filter)
}

func (r *webClockRows) ContentTimesForDocuments(ctx context.Context, keys []types.DocumentContentClockKey,
) (map[types.DocumentContentClockKey]types.DocumentContentClock, error) {
	r.batches = append(r.batches, append([]types.DocumentContentClockKey{}, keys...))
	if r.fail {
		return nil, errors.New("optional metadata unavailable")
	}
	clocks, err := r.reader.ContentTimesForDocuments(ctx, keys)
	if r.after != nil {
		r.after()
	}
	return clocks, err
}

func newWebClockFixture(t *testing.T) (*fixture.Fixture, *webDocumentAdapters, *webClockRows) {
	t.Helper()
	f := fixture.New(t)
	f.DB = types.EnablePrivateKBGuards(f.DB)
	f.Store = repository.NewEnterpriseAccessRepository(f.DB)
	f.Portal(t)
	rows := repository.NewKnowledgeRepository(f.DB)
	counted := &webClockRows{KnowledgeRepository: rows, reader: rows.(repository.ContentTimeRepository)}
	users := webDocIntegrationUsers{f.DB}
	a := &webDocumentAdapters{
		workspaces: access.NewWebWorkspaceAccessResolver(
			users,
			webDocIntegrationMembers{f.DB},
			webDocIntegrationTenants{f.DB},
		),
		store: f.Store, kbs: webDocIntegrationKBs{repo: repository.NewKnowledgeBaseRepository(f.DB)},
		knowledge: webDocIntegrationKnowledge{rows: rows}, rows: counted,
		chunks: repository.NewChunkRepository(f.DB), shares: webDocIntegrationShares{},
	}
	a.public = &access.WebPortalPublicResolver{
		Enabled: true, Directory: f.Store, Store: f.Store, Users: users,
		Employees: &repository.KnowHubWebUserEmployeeVerifier{DB: f.DB},
	}
	return f, a, counted
}

func webClockService(a *webDocumentAdapters) *WebDocumentSearchService {
	return &WebDocumentSearchService{resolve: a.resolve, preview: a.previewDocument, project: a.projectContentTimes}
}

func TestWebDocumentContentTimesFinalFilenameBodyAndPreviewAgreement(t *testing.T) {
	f, a, counted := newWebClockFixture(t)
	ctx := fixture.Web("A", 1)
	event := time.Date(2026, 11, 3, 4, 5, 6, 0, time.UTC)
	added := event.Add(-24 * time.Hour)
	require.NoError(t, f.DB.Exec("UPDATE knowledges SET created_at=?", added).Error)
	require.NoError(
		t,
		f.DB.Exec("UPDATE knowledges SET created_at=? WHERE id='public-two-doc'", added.Add(time.Hour)).Error,
	)
	require.NoError(t, f.DB.Exec("UPDATE knowledge_content_clocks SET changed_at=NULL").Error)
	require.NoError(
		t,
		f.DB.Exec(
			"UPDATE knowledge_content_clocks SET changed_at=? WHERE entry_id='knowledge:public-doc'",
			event,
		).Error,
	)
	s := webClockService(a)
	result, err := s.Search(ctx, WebDocumentSearchRequest{Query: fixture.PublicText, Scope: "all", Limit: 50})
	require.NoError(t, err)
	require.Len(t, counted.batches, 1, "final page is hydrated as one batch, not per hit")
	require.Len(t, counted.batches[0], len(result.Documents))
	for _, key := range counted.batches[0] {
		require.NotEqual(t, "denied-doc", key.KnowledgeID)
		require.NotEqual(t, "sensitive", key.KnowledgeID)
		require.NotEqual(t, "other-sensitive", key.KnowledgeID)
	}
	var filename WebDocumentHit
	for _, hit := range result.Documents {
		require.NotEqual(t, "denied-doc", hit.DocumentID)
		require.NotEqual(t, "sensitive", hit.DocumentID)
		if hit.DocumentID == "public-doc" {
			filename = hit
		} else {
			expected := added
			if hit.DocumentID == "public-two-doc" {
				expected = added.Add(time.Hour)
			}
			require.Equal(t, expected.Format(time.RFC3339Nano), hit.ContentUpdatedAt)
			require.Equal(t, "document_added", hit.ContentUpdatedAtSource)
		}
	}
	require.Equal(t, event.Format(time.RFC3339Nano), filename.ContentUpdatedAt)
	require.Equal(t, "content_change", filename.ContentUpdatedAtSource)
	// Exercise body projection with a real authorized canonical row/chunk and
	// the same final coordinator boundary; no fake vector/index is installed.
	targets, _, err := a.resolve(ctx, WebDocumentSearchRequest{Scope: "current_kb", KBID: "public-kb"})
	require.NoError(t, err)
	row, read, err := a.document(ctx, targets[0].grant, "public-doc")
	require.NoError(t, err)
	config, err := f.Store.LoadWebRetrievalConfig(ctx, targets[0].grant)
	require.NoError(t, err)
	chunk, err := a.chunks.GetChunkByID(read, 99, "public-doc-chunk")
	require.NoError(t, err)
	body, err := a.hit(ctx, targets[0].grant, config, row, chunk, fixture.PublicText)
	require.NoError(t, err)
	bodyService := &WebDocumentSearchService{
		project: a.projectContentTimes,
		resolve: func(context.Context, WebDocumentSearchRequest) ([]webDocumentTarget, []string, error) {
			return []webDocumentTarget{
				{id: "body", search: func(context.Context, string) ([]WebDocumentHit, []string, error) {
					return []WebDocumentHit{body}, nil, nil
				}},
			}, nil, nil
		},
	}
	bodyResult, err := bodyService.Search(
		ctx,
		WebDocumentSearchRequest{Query: fixture.PublicText, Scope: "all", Limit: 1},
	)
	require.NoError(t, err)
	require.Len(t, bodyResult.Documents, 1)
	require.Equal(t, filename.ContentUpdatedAt, bodyResult.Documents[0].ContentUpdatedAt)
	require.Equal(t, "body", bodyResult.Documents[0].Match)
	counted.batches = nil
	preview, err := s.Preview(ctx, "public-doc")
	require.NoError(t, err)
	require.Len(t, counted.batches, 1)
	require.Len(t, counted.batches[0], 1, "preview metadata and repeated chunks use one exact owner key")
	require.Equal(t, filename.ContentUpdatedAt, preview.Document.ContentUpdatedAt)
	for _, hit := range preview.Chunks {
		require.Equal(t, filename.ContentUpdatedAt, hit.ContentUpdatedAt)
		require.Equal(t, filename.ContentUpdatedAtSource, hit.ContentUpdatedAtSource)
	}
	counted.fail = true
	bodyResult, err = bodyService.Search(
		ctx,
		WebDocumentSearchRequest{Query: fixture.PublicText, Scope: "all", Limit: 1},
	)
	require.NoError(t, err)
	require.Len(t, bodyResult.Documents, 1)
	require.NotEmpty(t, bodyResult.Documents[0].Snippet, "optional metadata failure must preserve original body hits")
	require.Contains(t, bodyResult.Meta.Reasons, "content_time_unavailable")
	preview, err = s.Preview(ctx, "public-doc")
	require.NoError(t, err)
	require.NotEmpty(t, preview.Chunks)
	require.Contains(t, preview.Meta.Reasons, "content_time_unavailable")
	counted.fail = false
	// Historical documents with no defensible creation/event time omit both
	// fields, including the source; updated_at is never a fallback.
	require.NoError(t, f.DB.Exec("UPDATE knowledges SET created_at=NULL WHERE id='public-doc'").Error)
	require.NoError(
		t,
		f.DB.Exec("UPDATE knowledge_content_clocks SET changed_at=NULL WHERE entry_id='knowledge:public-doc'").Error,
	)
	preview, err = s.Preview(ctx, "public-doc")
	require.NoError(t, err)
	encoded, err := json.Marshal(preview)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "content_updated_at")
}

func TestWebDocumentContentTimesPageFailureAndFreshRevocation(t *testing.T) {
	for _, change := range []string{"page", "failure", "revoked", "private", "moved", "foreign_binding"} {
		t.Run(change, func(t *testing.T) {
			f, a, counted := newWebClockFixture(t)
			ctx := fixture.Web("A", 1)
			s := webClockService(a)
			switch change {
			case "failure":
				counted.fail = true
			case "revoked":
				counted.after = func() {
					require.NoError(t, f.DB.Exec("UPDATE users SET is_active=false WHERE id='A'").Error)
				}
			case "private":
				counted.after = func() {
					require.NoError(
						t,
						f.DB.Exec("INSERT INTO feishu_private_kbs(kb_id,owner_id) VALUES('public-kb','B')").Error,
					)
				}
			case "moved":
				counted.after = func() {
					require.NoError(
						t,
						f.DB.Exec("UPDATE knowledges SET knowledge_base_id='unknown-kb' WHERE id='public-doc'").Error,
					)
				}
			}
			if change == "foreign_binding" {
				targets, _, err := a.resolve(ctx, WebDocumentSearchRequest{Scope: "current_kb", KBID: "public-kb"})
				require.NoError(t, err)
				row, _, err := a.document(ctx, targets[0].grant, "public-doc")
				require.NoError(t, err)
				config, err := f.Store.LoadWebRetrievalConfig(ctx, targets[0].grant)
				require.NoError(t, err)
				hit, err := a.hit(ctx, targets[0].grant, config, row, nil, "")
				require.NoError(t, err)
				hit.TenantID = 1
				out, _ := a.projectContentTimes(ctx, []WebDocumentHit{hit})
				require.Empty(t, out)
				require.Empty(t, counted.batches, "mismatched DTO cannot select foreign-owner clock")
				return
			}
			request := WebDocumentSearchRequest{
				Query: fixture.PublicText,
				Scope: "current_kb",
				KBID:  "public-kb",
				Limit: 1,
			}
			if change == "page" {
				request.Scope, request.KBID = "all", ""
			}
			result, err := s.Search(ctx, request)
			require.NoError(t, err)
			require.Len(t, counted.batches, 1)
			require.Len(t, counted.batches[0], 1, "unselected documents never enrich the selected page")
			switch change {
			case "failure":
				require.Len(t, result.Documents, 1)
				require.Empty(t, result.Documents[0].ContentUpdatedAt)
				require.Contains(t, result.Meta.Reasons, "content_time_unavailable")
			case "revoked", "private", "moved":
				require.Empty(t, result.Documents, "metadata lookup cannot publish a revoked result or its clock")
				require.Contains(t, result.Meta.Reasons, "revoked_or_changed")
			default:
				require.Len(t, result.Documents, 1)
			}
		})
	}
}

func TestWebDocumentPersonalClockContractUsesCurrentPublishedReceiptAndMove(t *testing.T) {
	// This checks the real repository's optional personal clock projection
	// behind a selected-hit proof harness. Exact/native personal admission is
	// independently covered by the live fixture, not simulated by these rows.
	for _, state := range []string{"published", "staged", "wrong_kb", "removed"} {
		t.Run(state, func(t *testing.T) {
			f, _, counted := newWebClockFixture(t)
			event := time.Date(2026, 11, 5, 6, 7, 8, 0, time.UTC)
			require.NoError(t, f.DB.Exec("UPDATE knowledges SET channel='feishu_personal' WHERE id='public-doc'").Error)
			require.NoError(
				t,
				f.DB.Exec(
					`INSERT INTO knowledge_content_clocks VALUES('personal:public-doc','public-kb','x',false,?)`,
					event.Add(-time.Hour),
				).Error,
			)
			require.NoError(
				t,
				f.DB.Exec(
					"UPDATE knowledge_content_clocks SET changed_at=? WHERE entry_id='knowledge:public-doc'",
					event,
				).Error,
			)
			op, kb := "published", "public-kb"
			if state == "staged" {
				op = "staging"
			}
			if state == "wrong_kb" {
				kb = "unknown-kb"
			}
			require.NoError(t, f.DB.Exec(`INSERT INTO task_pending_ops(scope,scope_id,op,tenant_id,payload,task_type)
VALUES('personal_exact_receipt_v1','public-doc',?,99,?,'synthetic')`, op, `{"knowledge_base_id":"`+kb+`"}`).Error)
			if state == "published" {
				// A persisted personal folder move is a newer knowledge event;
				// parser/status updated_at is not the reported clock source.
				require.NoError(
					t,
					f.DB.Exec("UPDATE knowledges SET folder_path='moved-folder' WHERE id='public-doc'").Error,
				)
				require.NoError(
					t,
					f.DB.Exec(
						"UPDATE knowledge_content_clocks SET changed_at=? WHERE entry_id='knowledge:public-doc'",
						event,
					).Error,
				)
			}
			if state == "removed" {
				require.NoError(
					t,
					f.DB.Exec(
						"UPDATE knowledge_content_clocks SET removed=true WHERE entry_id='personal:public-doc'",
					).Error,
				)
			}
			hit := testWebDocumentHit("public-doc", 1)
			hit.TenantID, hit.KBID = 99, "public-kb"
			hit.clockKey = types.DocumentContentClockKey{
				KnowledgeID:     "public-doc",
				KnowledgeBaseID: "public-kb",
				TenantID:        99,
			}
			out, notes := projectWebDocumentContentTimes(context.Background(), []WebDocumentHit{hit}, counted)
			require.Empty(t, notes)
			require.Len(t, out, 1)
			if state == "published" {
				require.Equal(t, event.Format(time.RFC3339Nano), out[0].ContentUpdatedAt)
				require.Equal(t, "content_change", out[0].ContentUpdatedAtSource)
			} else {
				require.Empty(t, out[0].ContentUpdatedAt)
				require.Empty(t, out[0].ContentUpdatedAtSource)
			}
		})
	}
}

func TestWebDocumentClockDeadlineIsNotReportedAsRevocation(t *testing.T) {
	hit := testWebDocumentHit("doc", 1)
	hit.TenantID, hit.KBID = 1, "kb"
	hit.clockKey = types.DocumentContentClockKey{KnowledgeID: "doc", KnowledgeBaseID: "kb", TenantID: 1}
	hit.validate = func(context.Context) error { return context.DeadlineExceeded }
	out, reasons := projectWebDocumentContentTimes(context.Background(), []WebDocumentHit{hit}, nil)
	require.Empty(t, out)
	require.Contains(t, reasons, "timeout")
	require.NotContains(t, reasons, "revoked_or_changed")
}

func TestWebDocumentPreviewDocumentProofsAreStageBounded(t *testing.T) {
	f, a, _ := newWebClockFixture(t)
	counter := &webSubjectQueryCounter{Interface: logger.Default.LogMode(logger.Silent)}
	f.DB.Config.Logger = counter
	ctx := fixture.Web("A", 1)
	s := webClockService(a)
	preview, err := s.Preview(ctx, "public-doc")
	require.NoError(t, err)
	require.Len(t, preview.Chunks, 1)
	small := counter.selects
	smallProofs := counter.documentProofs
	require.Positive(t, smallProofs, "counter must observe actual document proof projections")
	for i := 1; i < 100; i++ {
		require.NoError(t, f.DB.Create(&types.Chunk{
			ID: fmt.Sprintf("preview-%03d", i), TenantID: 99,
			KnowledgeBaseID: "public-kb", KnowledgeID: "public-doc", ChunkIndex: i,
			ChunkType: types.ChunkTypeText, Content: "original bounded text", IsEnabled: true,
		}).Error)
	}
	counter.selects = 0
	counter.documentProofs = 0
	preview, err = s.Preview(ctx, "public-doc")
	require.NoError(t, err)
	require.Len(t, preview.Chunks, 100)
	require.Equal(t, smallProofs, counter.documentProofs,
		"full document proofs are per I/O stage, not303 chunk validations")
	// Existing private/source row hooks still execute; this test does not
	// suppress them to claim constant total SQL or reuse stale authority.
	require.LessOrEqual(t, counter.selects, small+4*99+10,
		"extra SQL is bounded by the existing per-row source/private hook checks")
	t.Logf("preview1: document proofs=%d SELECTs=%d; preview100: document proofs=%d SELECTs=%d",
		smallProofs, small, counter.documentProofs, counter.selects)
}

func TestWebDocumentPendingOrEmptyIndexIsCoverageStatus(t *testing.T) {
	for _, state := range []string{"pending", "empty"} {
		t.Run(state, func(t *testing.T) {
			f, a, _ := newWebClockFixture(t)
			require.NoError(
				t,
				f.DB.Exec("DELETE FROM knowledge_access_policies WHERE knowledge_id='public-two-doc'").Error,
			)
			if state == "pending" {
				require.NoError(
					t,
					f.DB.Exec("UPDATE knowledges SET parse_status='pending' WHERE id='public-two-doc'").Error,
				)
			} else {
				require.NoError(t, f.DB.Exec("DELETE FROM chunks WHERE knowledge_id='public-two-doc'").Error)
			}
			result, err := webClockService(a).Search(fixture.Web("A", 1), WebDocumentSearchRequest{
				Query: fixture.PublicText, Scope: "current_kb", KBID: "public-two", Limit: 10,
			})
			require.NoError(t, err)
			t.Logf("index state=%s meta=%+v", state, result.Meta)
			require.Len(t, result.Documents, 1)
			require.False(t, result.Meta.Partial, "pending/empty index is not a broken search channel")
			require.Empty(t, result.Meta.Reasons)
			require.Contains(t, result.Meta.Warnings, "index_not_ready")
		})
	}
}
