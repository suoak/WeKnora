package service

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/models/physicalcall"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/wiki/tableguard"
	"github.com/stretchr/testify/require"
)

// checkpointDecodedPrompt extracts message text from the JSON request envelope.
// encoding/json escapes '<' and '>' in raw bodies as \u003c / \u003e, so raw
// substring matching would never observe XML-like prompt markers.
func checkpointDecodedPrompt(raw []byte) (string, bool) {
	var envelope []json.RawMessage
	if err := json.Unmarshal(raw, &envelope); err != nil || len(envelope) == 0 {
		return "", false
	}
	var messages []chat.Message
	if err := json.Unmarshal(envelope[0], &messages); err != nil {
		return "", false
	}
	var prompt strings.Builder
	for _, message := range messages {
		prompt.WriteString(message.Content)
		prompt.WriteString("\n")
	}
	return prompt.String(), true
}

func TestWikiPageCheckpointPostgresRefusalInvalidationAndBoundedCorrection(t *testing.T) {
	f := wikiCheckpointFixture(t)
	var (
		calls          atomic.Int64
		capturedMu     sync.Mutex
		capturedBodies []string
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		if decoded, ok := checkpointDecodedPrompt(raw); ok {
			body = decoded
		}
		capturedMu.Lock()
		capturedBodies = append(capturedBodies, body)
		capturedMu.Unlock()
		id := calls.Add(1)
		w.Header().Set("X-Request-ID", "refusal-corr-"+string(rune('0'+id)))
		resp := types.ChatResponse{
			FinishReason: "stop",
			Usage:        types.TokenUsage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15},
		}
		if strings.Contains(body, "<row_preservation_correction>") {
			resp.Content = "SUMMARY: full ledger with addition\n\n" +
				ledger("PMP", "RowA", "RowB", "RowC", "RowD", "RowE")
		} else {
			// Initial attempt drops RowC and RowD (50% > 20% guard limit).
			resp.Content = "SUMMARY: truncated ledger\n\n" + ledger("PMP", "RowA", "RowB")
		}
		require.NoError(t, json.NewEncoder(w).Encode(resp))
	}))
	defer server.Close()

	svc, model := checkpointTestComposition(f.DB, server)
	pages := svc.wikiService.(*wikiPageService)
	ctx := checkpointSourceContext(t, pages.repo)

	page := &types.WikiPage{
		ID:              "refusal-corr-page",
		TenantID:        1,
		KnowledgeBaseID: "public-two",
		Slug:            "concept/refusal-corr",
		Title:           "PMP",
		Content:         ledger("PMP", "RowA", "RowB", "RowC", "RowD"),
		PageType:        types.WikiPageTypeConcept,
		Status:          types.WikiPageStatusPublished,
		SourceRefs:      types.StringArray{"public-two-doc"},
		ChunkRefs:       types.StringArray{"chunk-existing"},
		Version:         1,
	}
	require.NoError(t, pages.repo.Create(ctx, page))

	update := checkpointUpdate(page.Slug)
	update.SourceChunks = []string{"public-two-chunk"}
	changed, _, _, err := svc.reduceSlugUpdates(
		ctx, model, "public-two", page.Slug, []SlugUpdate{update}, 1,
		svc.newWikiBatchContext("public-two", nil), nil,
	)
	require.NoError(t, err)
	require.True(t, changed)
	require.EqualValues(t, 2, calls.Load(), "1 refused initial generation + 1 targeted correction")
	capturedMu.Lock()
	bodies := append([]string(nil), capturedBodies...)
	capturedMu.Unlock()
	require.Len(t, bodies, 2)
	require.Contains(t, bodies[1], "<row_preservation_correction>")
	require.Contains(t, bodies[1], "4 distinct table row identities")

	// Initial refused checkpoint must be invalidated with safe reason class and never left reusable.
	var refusedCount, persistedCount int64
	require.NoError(t, f.DB.Table("wiki_generation_checkpoints").
		Where("page_slug=? AND state='failed' AND last_error_class=?",
			page.Slug, repository.WikiCheckpointErrorTableRowLossRefused).
		Count(&refusedCount).Error)
	require.EqualValues(t, 1, refusedCount)
	require.NoError(t, f.DB.Table("wiki_generation_checkpoints").
		Where("page_slug=? AND state='persisted'", page.Slug).
		Count(&persistedCount).Error)
	require.EqualValues(t, 1, persistedCount)

	var refusedCallStatus string
	require.NoError(t, f.DB.Table("physical_model_calls").
		Where("provider_request_id='refusal-corr-1'").
		Select("persistence_status").Scan(&refusedCallStatus).Error)
	require.Equal(t, "refused", refusedCallStatus)

	// Updated page must preserve all existing rows, new row, source refs, chunk refs, and provenance seal.
	updated, err := pages.GetPageBySlug(ctx, "public-two", page.Slug)
	require.NoError(t, err)
	require.Equal(t, page.Version+1, updated.Version)
	require.Contains(t, updated.Content, "RowD")
	require.Contains(t, updated.Content, "RowE")
	require.Equal(t, types.StringArray{"public-two-doc"}, updated.SourceRefs)
	require.Contains(t, []string(updated.ChunkRefs), "chunk-existing")
	require.Contains(t, []string(updated.ChunkRefs), "public-two-chunk")

	var seal repository.WikiMCPProvenance
	require.NoError(t, f.DB.Where("page_id=?", page.ID).Take(&seal).Error)
	require.NotEmpty(t, seal.PageSHA256)
}

func TestWikiPageCheckpointPostgresLegacyRefusedCheckpointsNotRestoredAndNoSpin(t *testing.T) {
	for _, legacyState := range []struct {
		name, state, lastErr string
	}{
		{"legacy_generated", "generated", ""},
		{"legacy_persistence_pending", "persistence_pending", "page_storage_failed"},
	} {
		t.Run(legacyState.name, func(t *testing.T) {
			f := wikiCheckpointFixture(t)
			var calls atomic.Int64
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				calls.Add(1)
				// Correction ALSO drops rows so we can verify cap=1 & zero spin on retry.
				resp := types.ChatResponse{
					Content:      "SUMMARY: still truncated\n\n" + ledger("PMP", "RowA", "RowB"),
					FinishReason: "stop",
					Usage:        types.TokenUsage{PromptTokens: 10, CompletionTokens: 4, TotalTokens: 14},
				}
				require.NoError(t, json.NewEncoder(w).Encode(resp))
			}))
			defer server.Close()

			svc, model := checkpointTestComposition(f.DB, server)
			pages := svc.wikiService.(*wikiPageService)
			ctx := checkpointSourceContext(t, pages.repo)

			page := &types.WikiPage{
				ID:              "legacy-refused-page",
				TenantID:        1,
				KnowledgeBaseID: "public-two",
				Slug:            "concept/legacy-refused",
				Title:           "PMP",
				Content:         ledger("PMP", "RowA", "RowB", "RowC", "RowD"),
				PageType:        types.WikiPageTypeConcept,
				Status:          types.WikiPageStatusPublished,
				SourceRefs:      types.StringArray{"public-two-doc"},
				Version:         1,
			}
			require.NoError(t, pages.repo.Create(ctx, page))

			// Produce a single refused initial checkpoint, then rewind it into the legacy state
			// (generated / persistence_pending + page_storage_failed). A full reduce would also
			// issue a real correction call; its physical ledger row shares Retry #1's replay
			// key and replay admission would block the retry before the legacy restore is tested.
			update := checkpointUpdate(page.Slug)
			var reduced *types.WikiPage
			_, _, _, firstErr := svc.reduceSlugUpdatesOnce(ctx, model, "public-two", page.Slug,
				[]SlugUpdate{update}, 1, svc.newWikiBatchContext("public-two", nil), &reduced)
			require.ErrorIs(t, firstErr, ErrWikiWriteDroppedTableRows)
			require.EqualValues(t, 1, calls.Load())

			var keys []string
			require.NoError(t, f.DB.Table("wiki_generation_checkpoints").
				Order("created_at ASC").Pluck("checkpoint_key", &keys).Error)
			require.Len(t, keys, 1)
			initialKey := keys[0]

			// Reset ONLY the initial checkpoint back to legacy state with dropped-row output,
			// simulating a legacy pre-fix DB state with no correction checkpoint.
			badResult, err := json.Marshal(repository.WikiCheckpointResult{
				Content:      "SUMMARY: legacy dropped\n\n" + ledger("PMP", "RowA", "RowB"),
				FinishReason: "stop",
			})
			require.NoError(t, err)
			require.NoError(t, f.DB.Table("wiki_generation_checkpoints").
				Where("checkpoint_key=?", initialKey).
				Updates(map[string]any{
					"state":            legacyState.state,
					"last_error_class": legacyState.lastErr,
					"result_json":      string(badResult),
					"result_sha256": physicalDigest(repository.WikiCheckpointResult{
						Content: "SUMMARY: legacy dropped\n\n" + ledger("PMP", "RowA", "RowB"), FinishReason: "stop",
					}),
				}).Error)

			beforeCalls := calls.Load()
			// Retry #1: legacy checkpoint must NOT be restored/persisted; invalidated + 1 correction call attempted.
			fresh := checkpointSourceContext(t, pages.repo)
			changed, _, _, reduceErr := svc.reduceSlugUpdates(
				fresh, model, "public-two", page.Slug, []SlugUpdate{update}, 1,
				svc.newWikiBatchContext("public-two", nil), nil)
			require.ErrorIs(t, reduceErr, ErrWikiWriteDroppedTableRows)
			require.False(t, changed)
			require.EqualValues(t, beforeCalls+1, calls.Load(),
				"legacy checkpoint skipped; only 1 bounded correction call allowed")

			var state, errClass string
			require.NoError(t, f.DB.Table("wiki_generation_checkpoints").
				Where("checkpoint_key=?", initialKey).
				Select("state").Scan(&state).Error)
			require.NoError(t, f.DB.Table("wiki_generation_checkpoints").
				Where("checkpoint_key=?", initialKey).
				Select("last_error_class").Scan(&errClass).Error)
			require.Equal(t, "failed", state)
			require.Equal(t, repository.WikiCheckpointErrorTableRowLossRefused, errClass)

			// Retry #2: both initial and correction checkpoints are failed/table_row_preservation_refused
			// -> ZERO model calls.
			fresh2 := checkpointSourceContext(t, pages.repo)
			changed, _, _, reduceErr = svc.reduceSlugUpdates(
				fresh2, model, "public-two", page.Slug, []SlugUpdate{update}, 1,
				svc.newWikiBatchContext("public-two", nil), nil)
			require.ErrorIs(t, reduceErr, ErrWikiWriteDroppedTableRows)
			require.False(t, changed)
			require.EqualValues(t, beforeCalls+1, calls.Load(),
				"refused checkpoints must never spin or reissue model calls")

			// Stored page must remain untouched at v1.
			stored, err := pages.GetPageBySlug(fresh2, "public-two", page.Slug)
			require.NoError(t, err)
			require.Equal(t, page.Content, stored.Content)
			require.Equal(t, page.Version, stored.Version)
		})
	}
}

func TestWikiPageCheckpointPostgresDeniesCorrectionForStrictRetractUnknownAndCap5(t *testing.T) {
	t.Run("strict_cells denies correction on dropped rows", func(t *testing.T) {
		f := wikiCheckpointFixture(t)
		require.NoError(t, f.DB.Model(&types.KnowledgeBase{}).Where("id=?", "public-two").
			Update("wiki_config", &types.WikiConfig{TableProtection: "strict_cells"}).Error)
		var calls atomic.Int64
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			calls.Add(1)
			resp := types.ChatResponse{
				Content:      "SUMMARY: dropped\n\n" + ledger("PMP", "RowA", "RowB"),
				FinishReason: "stop",
				Usage:        types.TokenUsage{PromptTokens: 10, CompletionTokens: 3, TotalTokens: 13},
			}
			require.NoError(t, json.NewEncoder(w).Encode(resp))
		}))
		defer server.Close()
		svc, model := checkpointTestComposition(f.DB, server)
		pages := svc.wikiService.(*wikiPageService)
		ctx := checkpointSourceContext(t, pages.repo)
		require.NoError(t, pages.repo.Create(ctx, &types.WikiPage{
			ID: "strict-drop-page", TenantID: 1, KnowledgeBaseID: "public-two", Slug: "concept/strict-drop",
			Title: "PMP", Content: ledger("PMP", "RowA", "RowB", "RowC", "RowD"),
			PageType: types.WikiPageTypeConcept, Status: types.WikiPageStatusPublished,
			SourceRefs: types.StringArray{"public-two-doc"}, Version: 1,
		}))
		_, _, _, err := svc.reduceSlugUpdates(ctx, model, "public-two", "concept/strict-drop",
			[]SlugUpdate{checkpointUpdate("concept/strict-drop")}, 1,
			svc.newWikiBatchContext("public-two", &types.WikiConfig{TableProtection: "strict_cells"}), nil)
		require.ErrorIs(t, err, ErrWikiWriteDroppedTableRows)
		require.EqualValues(t, 1, calls.Load(), "strict_cells must deny correction retry")
	})

	t.Run("retract denies correction", func(t *testing.T) {
		f := wikiCheckpointFixture(t)
		var calls atomic.Int64
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			calls.Add(1)
			resp := types.ChatResponse{
				Content:      "SUMMARY: dropped\n\n" + ledger("PMP", "RowA"),
				FinishReason: "stop",
				Usage:        types.TokenUsage{PromptTokens: 10, CompletionTokens: 3, TotalTokens: 13},
			}
			require.NoError(t, json.NewEncoder(w).Encode(resp))
		}))
		defer server.Close()
		svc, _ := checkpointTestComposition(f.DB, server)
		pages := svc.wikiService.(*wikiPageService)
		ctx := checkpointSourceContext(t, pages.repo)
		// Provenance sealing requires every source ref to exist in the seeded fixture.
		require.NoError(t, pages.repo.Create(ctx, &types.WikiPage{
			ID: "retract-drop-page", TenantID: 1, KnowledgeBaseID: "public-two", Slug: "concept/retract-drop",
			Title: "PMP", Content: ledger("PMP", "RowA", "RowB", "RowC", "RowD"),
			PageType: types.WikiPageTypeConcept, Status: types.WikiPageStatusPublished,
			SourceRefs: types.StringArray{"public-two-doc"}, Version: 1,
		}))
		// Force ErrWikiWriteDroppedTableRows on a mixed retract+additions update without shrink bypass
		// by testing canAttemptWikiRowRefusalCorrection directly too.
		retractUpdate := checkpointUpdate("concept/retract-drop")
		retractUpdate.Type = "retract"
		require.False(t, svc.canAttemptWikiRowRefusalCorrection(
			ctx, "public-two", 1, []SlugUpdate{retractUpdate}, nil, ErrWikiWriteDroppedTableRows,
		))
		require.False(t, svc.canAttemptWikiRowRefusalCorrection(
			ctx, "public-two", 1, []SlugUpdate{checkpointUpdate("concept/retract-drop")}, nil,
			physicalcall.ErrOutcomeUnknown,
		))
		require.False(t, svc.canAttemptWikiRowRefusalCorrection(
			ctx, "public-two", 1, []SlugUpdate{checkpointUpdate("concept/retract-drop")}, nil,
			tableguard.ErrChanged,
		))
		require.False(t, svc.canAttemptWikiRowRefusalCorrection(
			types.WithWikiShrinkAllowed(ctx), "public-two", 1,
			[]SlugUpdate{checkpointUpdate("concept/retract-drop")}, nil, ErrWikiWriteDroppedTableRows,
		))
	})

	t.Run("hard cap 5 blocks correction when prior refused checkpoint exhausted cap", func(t *testing.T) {
		f := wikiCheckpointFixture(t)
		var calls atomic.Int64
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			calls.Add(1)
			resp := types.ChatResponse{
				Content:      "SUMMARY: dropped\n\n" + ledger("PMP", "RowA", "RowB"),
				FinishReason: "stop",
				Usage:        types.TokenUsage{PromptTokens: 10, CompletionTokens: 3, TotalTokens: 13},
			}
			require.NoError(t, json.NewEncoder(w).Encode(resp))
		}))
		defer server.Close()
		svc, model := checkpointTestComposition(f.DB, server)
		pages := svc.wikiService.(*wikiPageService)
		ctx := checkpointSourceContext(t, pages.repo)
		require.NoError(t, pages.repo.Create(ctx, &types.WikiPage{
			ID: "cap5-page", TenantID: 1, KnowledgeBaseID: "public-two", Slug: "concept/cap5",
			Title: "PMP", Content: ledger("PMP", "RowA", "RowB", "RowC", "RowD"),
			PageType: types.WikiPageTypeConcept, Status: types.WikiPageStatusPublished,
			SourceRefs: types.StringArray{"public-two-doc"}, Version: 1,
		}))
		// Run 1 refused attempt to populate initial checkpoint key, then bump its generation_attempts to 5.
		_, _, _, _ = svc.reduceSlugUpdates(ctx, model, "public-two", "concept/cap5",
			[]SlugUpdate{checkpointUpdate("concept/cap5")}, 1,
			svc.newWikiBatchContext("public-two", nil), nil)
		require.EqualValues(t, 2, calls.Load())
		var keys []string
		require.NoError(t, f.DB.Table("wiki_generation_checkpoints").
			Order("created_at ASC").Pluck("checkpoint_key", &keys).Error)
		require.Len(t, keys, 2)
		require.NoError(t, f.DB.Exec(`DELETE FROM wiki_generation_checkpoints WHERE checkpoint_key=?`, keys[1]).Error)
		require.NoError(t, f.DB.Table("wiki_generation_checkpoints").
			Where("checkpoint_key=?", keys[0]).
			Update("generation_attempts", 5).Error)

		fresh := checkpointSourceContext(t, pages.repo)
		_, _, _, err := svc.reduceSlugUpdates(fresh, model, "public-two", "concept/cap5",
			[]SlugUpdate{checkpointUpdate("concept/cap5")}, 1,
			svc.newWikiBatchContext("public-two", nil), nil)
		require.ErrorIs(t, err, repository.ErrWikiCheckpointBusy)
		require.EqualValues(t, 2, calls.Load(), "prior generation_attempts=5 must block correction call")
	})

	t.Run("live source deleted before correction write fails closed", func(t *testing.T) {
		f := wikiCheckpointFixture(t)
		var calls atomic.Int64
		var svc *wikiIngestService
		knowledge := &wikiConflictTestKnowledge{
			KnowledgeService: mvpLiveKnowledge{repo: repository.NewKnowledgeRepository(f.DB)},
		}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			id := calls.Add(1)
			resp := types.ChatResponse{
				FinishReason: "stop",
				Usage:        types.TokenUsage{PromptTokens: 10, CompletionTokens: 3, TotalTokens: 13},
			}
			if id == 1 {
				resp.Content = "SUMMARY: dropped\n\n" + ledger("PMP", "RowA", "RowB")
			} else {
				// Simulate source deletion during the correction model call.
				knowledge.deleted = true
				resp.Content = "SUMMARY: full\n\n" + ledger("PMP", "RowA", "RowB", "RowC", "RowD", "RowE")
			}
			_ = raw
			require.NoError(t, json.NewEncoder(w).Encode(resp))
		}))
		defer server.Close()
		var model chat.Chat
		svc, model = checkpointTestComposition(f.DB, server)
		svc.knowledgeSvc = knowledge
		pages := svc.wikiService.(*wikiPageService)
		ctx := checkpointSourceContext(t, pages.repo)
		page := &types.WikiPage{
			ID: "live-guard-page", TenantID: 1, KnowledgeBaseID: "public-two", Slug: "concept/live-guard",
			Title: "PMP", Content: ledger("PMP", "RowA", "RowB", "RowC", "RowD"),
			PageType: types.WikiPageTypeConcept, Status: types.WikiPageStatusPublished,
			SourceRefs: types.StringArray{"public-two-doc"}, Version: 1,
		}
		require.NoError(t, pages.repo.Create(ctx, page))

		_, _, _, err := svc.reduceSlugUpdates(ctx, model, "public-two", page.Slug,
			[]SlugUpdate{checkpointUpdate(page.Slug)}, 1,
			svc.newWikiBatchContext("public-two", nil), nil)
		require.ErrorIs(t, err, errWikiPageSourceChanged)
		stored, getErr := pages.GetPageBySlug(ctx, "public-two", page.Slug)
		require.NoError(t, getErr)
		require.Equal(t, page.Content, stored.Content)
		require.Equal(t, page.Version, stored.Version)
	})
}
