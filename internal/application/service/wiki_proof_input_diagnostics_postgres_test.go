package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	fixture "github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

// Exercise the real PostgreSQL producer/receipt/seal and personal MCP service.
// No model or provider is involved. The body, citation and page version are
// identical: only actual transitive inputs differ, not the broad write fence.
func TestWikiProofInputDiagnosticsPostgres(t *testing.T) {
	if os.Getenv("WIKI_SELECTION_NATIVE_TEST") != "true" {
		if os.Getenv("REQUIRE_WIKI_PROOF_DIAGNOSTICS_POSTGRES") == "1" {
			t.Fatal("isolated native PostgreSQL is required")
		}
		t.Skip("requires isolated PostgreSQL")
	}
	for _, mode := range []string{
		"exact", "old_page_input", "nil_trace", "legacy_receipt", "source_disabled", "source_deleted",
		"source_changed", "page_held", "key_revoked", "anonymous", "cross_tenant",
		"concurrent_revoke", "concurrent_version",
	} {
		t.Run(mode, func(t *testing.T) {
			f := prepareWikiSelectionFixture(t)
			addWikiSelectionDocument(t, f.DB, "co-source", "web", "finalizing", "enabled")
			guarded, guardErr := types.EnableAssetLifecycleGuards(types.EnableLegacyReadGuards(f.DB))
			require.NoError(t, guardErr)
			f.DB = guarded
			repo := repository.NewWikiPageRepository(f.DB)
			begin := func() context.Context {
				ctx, _, err := repository.BeginWikiDocumentRefreshGeneration(
					context.Background(),
					repo,
					"public-two",
					"co-source",
				)
				require.NoError(t, err)
				return ctx
			}
			gen := begin()
			coCtx, _ := repository.StartWikiInputTrace(gen, "co-source")
			co := &types.WikiPage{
				ID:              "co-page",
				TenantID:        1,
				KnowledgeBaseID: "public-two",
				Slug:            "concept/co",
				Title:           "Synthetic co input",
				Content:         "Additional input",
				Status:          "published",
				PageType:        "concept",
				Version:         1,
				SourceRefs:      types.StringArray{"co-source"},
			}
			require.NoError(t, repo.Create(coCtx, co))
			input, _ := repository.StartWikiInputTrace(gen, "public-two-doc")
			switch mode {
			case "old_page_input", "legacy_receipt":
				_, err := repo.GetBySlug(input, "public-two", co.Slug)
				require.NoError(t, err)
			case "nil_trace":
				repository.IncludeWikiInputTrace(input, nil)
			}
			key := strings.Repeat("a", 64)
			require.NoError(
				t,
				repository.SaveWikiSourceMapCheckpoint(
					input,
					repo,
					key,
					json.RawMessage(`{"synthetic":"same mapped fact"}`),
				),
			)
			var row types.TaskPendingOp
			require.NoError(t, f.DB.Where("scope='wiki_source_map_checkpoint'").Take(&row).Error)
			var saved struct {
				Receipt repository.WikiInputReceipt `json:"receipt"`
			}
			require.NoError(t, json.Unmarshal(row.Payload, &saved))
			require.NotNil(t, saved.Receipt.Trace)
			wantSources := 1
			wantMode := "exact"
			wideInput := mode == "old_page_input" || mode == "nil_trace" || mode == "legacy_receipt"
			if wideInput {
				wantSources = 2
			}
			if mode == "nil_trace" {
				wantMode = "broad"
			}
			require.Len(t, saved.Receipt.Sources, wantSources)
			require.Equal(t, wantMode, saved.Receipt.Trace.Mode)
			// Emulate a genuine legacy row: preserve its original checksum and all
			// observed inputs, with no marker. The loader must not rewrite it as exact.
			if mode == "legacy_receipt" {
				var legacy map[string]json.RawMessage
				require.NoError(t, json.Unmarshal(row.Payload, &legacy))
				saved.Receipt.Trace = nil
				values, marshalErr := json.Marshal([]any{saved.Receipt.Tenant, saved.Receipt.KB, saved.Receipt.Sources})
				require.NoError(t, marshalErr)
				sum := sha256.Sum256(values)
				saved.Receipt.Checksum = hex.EncodeToString(sum[:])
				legacy["receipt"], marshalErr = json.Marshal(saved.Receipt)
				require.NoError(t, marshalErr)
				row.Payload, marshalErr = json.Marshal(legacy)
				require.NoError(t, marshalErr)
				require.NoError(
					t,
					f.DB.Model(&types.TaskPendingOp{}).Where("id=?", row.ID).Update("payload", row.Payload).Error,
				)
			}
			// Restore into a fresh generation context: cache reuse must retain C.
			restored, _ := repository.StartWikiInputTrace(begin(), "public-two-doc")
			_, found, err := repository.LoadWikiSourceMapCheckpoint(restored, repo, key)
			require.NoError(t, err)
			require.True(t, found)
			if mode == "legacy_receipt" {
				require.NoError(
					t,
					repository.SaveWikiSourceMapCheckpoint(
						restored,
						repo,
						strings.Repeat("b", 64),
						json.RawMessage(`{"synthetic":"same mapped fact"}`),
					),
				)
				var inherited types.TaskPendingOp
				require.NoError(
					t,
					f.DB.Where("scope='wiki_source_map_checkpoint' AND id<>?", row.ID).Take(&inherited).Error,
				)
				var current struct {
					Receipt repository.WikiInputReceipt `json:"receipt"`
				}
				require.NoError(t, json.Unmarshal(inherited.Payload, &current))
				require.Equal(t, "fallback", current.Receipt.Trace.Mode)
				require.Equal(t, "legacy_receipt", current.Receipt.Trace.Reason)
				require.Equal(t, saved.Receipt.Sources, current.Receipt.Sources)
				var unchanged types.TaskPendingOp
				require.NoError(t, f.DB.First(&unchanged, row.ID).Error)
				require.JSONEq(t, string(row.Payload), string(unchanged.Payload), "legacy row is never rewritten")
			}
			page := &types.WikiPage{
				ID:              "diagnostic-page",
				TenantID:        1,
				KnowledgeBaseID: "public-two",
				Slug:            "concept/diagnostic",
				Title:           "Synthetic result",
				Content:         "Same body",
				Status:          "published",
				PageType:        "concept",
				Version:         1,
				SourceRefs:      types.StringArray{"public-two-doc"},
				ChunkRefs:       types.StringArray{"public-two-chunk"},
			}
			require.NoError(t, repo.Create(restored, page))
			readCtx := fixture.Key("A", 1, 1, true)
			switch mode {
			case "source_disabled":
				require.NoError(
					t,
					f.DB.Exec("UPDATE knowledges SET enable_status='disabled' WHERE id='public-two-doc'").Error,
				)
			case "source_deleted":
				require.NoError(
					t,
					f.DB.Exec("UPDATE knowledges SET deleted_at=CURRENT_TIMESTAMP WHERE id='public-two-doc'").Error,
				)
			case "source_changed":
				require.NoError(
					t,
					f.DB.Exec("UPDATE chunks SET content='new source version' WHERE id='public-two-chunk'").Error,
				)
			case "page_held":
				require.NoError(t, f.DB.Exec(`INSERT INTO knowledge_asset_wiki_holds
 (tenant_id,page_id,trash_record_id,knowledge_id,page_version,created_at)
 VALUES(1,?,'diagnostic-hold','public-two-doc',1,?)`, page.ID, time.Now()).Error)
			case "key_revoked":
				require.NoError(
					t,
					f.DB.Exec("UPDATE tenant_api_keys SET revoked_at=CURRENT_TIMESTAMP WHERE id=1").Error,
				)
			case "anonymous":
				readCtx = context.Background()
			case "cross_tenant":
				require.NoError(t, f.DB.Exec("UPDATE knowledges SET tenant_id=99 WHERE id='public-two-doc'").Error)
			}
			ctx, d := repository.WithWikiReadDiagnostics(readCtx)
			svc := publishedServiceM7(t, f)
			if mode == "concurrent_revoke" || mode == "concurrent_version" {
				svc.Wiki = &wikiLineageOutputObserver{
					PersonalWikiStore: &repository.PersonalWikiStore{DB: f.DB},
					afterRead: func() {
						query := "UPDATE tenant_api_keys SET revoked_at=CURRENT_TIMESTAMP WHERE id=1"
						if mode == "concurrent_version" {
							query = "UPDATE chunks SET content='concurrent source edit' WHERE id='public-two-chunk'"
						}
						require.NoError(t, f.DB.Exec(query).Error)
					},
				}
			}
			result, err := svc.PersonalWiki(ctx, "wiki_read_page", "", "public-two", page.Slug, 1, 0)
			if mode == "exact" {
				require.NoError(t, err)
				require.Len(t, result.Pages, 1)
				require.Equal(t, "Same body", result.Pages[0].Content)
				require.Empty(
					t,
					d.InternalFailures(),
					"finalizing authority fence is not automatically a content input",
				)
				for _, invalid := range []string{"unknown_version", "marker_checksum"} {
					var corrupt map[string]json.RawMessage
					require.NoError(t, json.Unmarshal(row.Payload, &corrupt))
					receipt := saved.Receipt
					marker := *receipt.Trace
					receipt.Trace = &marker
					if invalid == "unknown_version" {
						marker.Version = 2
					} else {
						marker.Mode = "broad"
						marker.Reason = "untraced_input"
					}
					receiptJSON, marshalErr := json.Marshal(receipt)
					require.NoError(t, marshalErr)
					corrupt["receipt"] = receiptJSON
					raw, marshalErr := json.Marshal(corrupt)
					require.NoError(t, marshalErr)
					require.NoError(
						t,
						f.DB.Model(&types.TaskPendingOp{}).Where("id=?", row.ID).Update("payload", raw).Error,
					)
					invalidCtx, _ := repository.StartWikiInputTrace(begin(), "public-two-doc")
					payload, found, loadErr := repository.LoadWikiSourceMapCheckpoint(invalidCtx, repo, key)
					require.ErrorIs(t, loadErr, repository.ErrWikiCheckpointConflict)
					require.False(t, found)
					require.Empty(t, payload, "an invalid receipt cannot become an automatic model-cache miss")
				}

			} else if wideInput {
				require.ErrorIs(t, err, access.ErrForbidden)
				require.Nil(t, result)
				require.Contains(t, d.InternalFailures(), repository.WikiReadFailureMetadata{
					Stage: "seal", Reason: "unauthorized_source",
				})
				// A narrow citation list must not launder a wider actual input closure.
				require.NoError(t, f.DB.Model(&types.Knowledge{}).
					Where("id='co-source'").Update("parse_status", "completed").Error)
				result, err = svc.PersonalWiki(
					fixture.Key("A", 1, 1, true), "wiki_read_page", "", "public-two", page.Slug, 1, 0,
				)
				require.NoError(t, err,
					"legitimate completion with unchanged source version may satisfy the existing contract")
				require.Len(t, result.Pages, 1)
			} else {
				require.Error(t, err)
				require.Nil(t, result, "no title, body or lineage survives a denied current source/asset/principal")
			}
		})
	}
}
