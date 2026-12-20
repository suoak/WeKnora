package types

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func wikiMetadataVerifiedPreparationFixture(t *testing.T) (*gorm.DB, *WikiPage) {
	t.Helper()
	db, page := wikiMetadataSelectionFixture(t)
	// Execution-hook coverage requires the same installed guard plugin used
	// by the real repository fixture. The older protocol-only fixture did not
	// install it, so Model.Count never invoked the temporary phase guard.
	for _, statement := range []string{
		`CREATE TABLE data_sources(id TEXT,knowledge_base_id TEXT,type TEXT,legacy_access_state TEXT,deleted_at DATETIME)`,
		`CREATE TABLE feishu_legacy_resources(knowledge_id TEXT,knowledge_base_id TEXT,state TEXT)`,
	} {
		require.NoError(t, db.Exec(statement).Error)
	}
	return EnableLegacyReadGuards(db), page
}

func TestWikiMetadataVerifiedPreparationMissingExecutionGuardsAndEmptyCancel(t *testing.T) {
	for _, mode := range []string{"missing_execution_guards", "empty_cancel"} {
		t.Run(mode, func(t *testing.T) {
			db, page := wikiMetadataSelectionFixture(t)
			tx := db.Begin()
			require.NoError(t, tx.Error)
			defer tx.Rollback()
			base, cancel := context.WithCancel(context.Background())
			defer cancel()
			err := WithWikiAssetMetadataSnapshot(base, tx, func(ctx context.Context) error {
				if mode == "empty_cancel" {
					cancel()
					return nil // even an empty buffer must preserve cancellation
				}
				proof := func(*gorm.DB, *WikiPage) error {
					t.Fatal("no phase or proof callback may run without actual execution hooks")
					return nil
				}
				_, err := PrepareWikiMetadataReadVerifiedPages(tx.WithContext(ctx).Model(&WikiPage{}), "wiki_pages", []*WikiPage{page}, proof, proof, proof)
				return err
			})
			require.Error(t, err)
			if mode == "empty_cancel" {
				require.ErrorIs(t, err, context.Canceled)
			} else {
				require.Contains(t, err.Error(), "requires installed source read guards")
			}
		})
	}
}

func TestWikiMetadataCandidateHeadersArePrivateBoundedAndHoldAware(t *testing.T) {
	db, _ := wikiMetadataSelectionFixture(t)
	require.NoError(t, db.Exec(`INSERT INTO knowledge_asset_wiki_holds
 (tenant_id,page_id,trash_record_id,knowledge_id,page_version) VALUES(1,'healthy','unresolved','trash',1)`).Error)
	ctx := WithPrincipal(WithCaller(context.Background(), Caller{TenantID: 1, UserID: "reader", Role: TenantRoleViewer}), Principal{Type: PrincipalWebUser, ID: "reader"})
	tx := db.Begin()
	require.NoError(t, tx.Error)
	defer tx.Rollback()
	require.NoError(t, WithWikiAssetMetadataSnapshot(ctx, tx, func(scoped context.Context) error {
		headers, err := ReadWikiMetadataCandidateHeaders(tx.WithContext(scoped), 1, "kb", "")
		if err != nil {
			return err
		}
		require.Len(t, headers, 2, "both resolved lineages enumerate privately, missing receipt is NOT header authority")
		require.Equal(t, []string{"legacy", "page"}, []string{headers[0].ID, headers[1].ID})
		encoded, err := json.Marshal(headers)
		require.NoError(t, err)
		require.NotContains(t, string(encoded), "UNPROVEN_A_ONLY")
		require.NotContains(t, string(encoded), "Current source")
		next, err := ReadWikiMetadataCandidateHeaders(tx.WithContext(scoped), 1, "kb", headers[0].ID)
		if err != nil {
			return err
		}
		require.Len(t, next, 1)
		_, err = ReadWikiMetadataCandidateHeaders(tx.WithContext(scoped), 2, "kb", "")
		require.Error(t, err, "no foreign tenant enumeration")
		failure := errors.New("synthetic private header dependency")
		require.NoError(t, db.Callback().Row().Before("gorm:row").Register("test:header_dependency", func(work *gorm.DB) {
			if strings.Contains(work.Statement.SQL.String(), "SELECT p.id,p.tenant_id AS tenant") {
				_ = work.AddError(failure)
			}
		}))
		_, err = ReadWikiMetadataCandidateHeaders(tx.WithContext(scoped), 1, "kb", "")
		require.ErrorIs(t, err, failure)
		return nil
	}))
	_, err := ReadWikiMetadataCandidateHeaders(db.WithContext(ctx), 1, "kb", "")
	require.Error(t, err, "a root DB is not an active owned snapshot")
}

// Protocol/lifetime tests only: this synthetic ledger is NOT independent
// production source authorization. Genuine selected producer/source callback
// tests belong in repository before any public adapter may be routed.
func TestWikiMetadataVerifiedPreparationExpiresPhaseAndKeepsOriginalSelection(t *testing.T) {
	db, page := wikiMetadataVerifiedPreparationFixture(t)
	tx := db.Begin()
	require.NoError(t, tx.Error)
	defer tx.Rollback()
	beforeCalls, ordinaryCalls, finalCalls := 0, 0, 0
	var retained context.Context
	require.NoError(t, db.Callback().Row().Before("gorm:row").Register("test:verified_preparation_phase", func(work *gorm.DB) {
		if work.Statement.Context.Value(wikiMetadataVerifiedPhaseKey{}) != nil && WikiVerifiedReadActive(work.Statement.Context) {
			require.Positive(t, beforeCalls, "independent pre-verification must finish before any header guard")
			retained = work.Statement.Context
		}
	}))
	err := WithWikiAssetMetadataSnapshot(context.Background(), tx, func(ctx context.Context) error {
		query := tx.WithContext(ctx).Model(&WikiPage{}).Where("tenant_id=? AND knowledge_base_id=? AND id=?", 1, "kb", page.ID).Order("slug DESC").Limit(1)
		before := func(work *gorm.DB, p *WikiPage) error {
			beforeCalls++
			require.False(t, WikiVerifiedReadActive(work.Statement.Context), "source proof cannot borrow a header phase")
			require.Equal(t, page.ID, p.ID)
			return nil // sentinel, not a source authorization assertion
		}
		prepared, err := PrepareWikiMetadataReadVerifiedPages(query, "wiki_pages", []*WikiPage{page}, before,
			func(work *gorm.DB, p *WikiPage) error {
				ordinaryCalls++
				require.True(t, WikiVerifiedReadActive(work.Statement.Context))
				ok, err := CheckWikiVerifiedRead(work, "live", "kb", nil)
				require.True(t, ok)
				require.Error(t, err, "derived phase never authorizes a raw source")
				unknown := *p
				unknown.Title = "UNVERIFIED_CHANGE"
				_, err = CheckWikiVerifiedRead(work, "", "kb", &unknown)
				require.Error(t, err)
				return nil
			}, func(work *gorm.DB, _ *WikiPage) error {
				finalCalls++
				require.True(t, WikiVerifiedReadActive(work.Statement.Context))
				return nil
			})
		if err != nil {
			return err
		}
		require.NotNil(t, retained)
		require.False(t, WikiVerifiedReadActive(prepared.Statement.Context))
		require.Nil(t, prepared.Statement.Context.Value(wikiMetadataVerifiedPhaseKey{}), "only completed private selection returns to ORIGINAL context")
		require.Equal(t, query.Statement.Clauses["LIMIT"], prepared.Statement.Clauses["LIMIT"])
		require.Equal(t, query.Statement.Clauses["ORDER BY"], prepared.Statement.Clauses["ORDER BY"])
		scoped, expired := CheckWikiVerifiedRead(tx.WithContext(retained), "", "kb", nil)
		require.True(t, scoped)
		require.Error(t, expired)
		var n int64
		if err := prepared.Count(&n).Error; err != nil {
			return err
		}
		require.EqualValues(t, 1, n)
		return nil
	})
	require.NoError(t, err)
	require.Positive(t, ordinaryCalls)
	require.Positive(t, finalCalls, "finish must use a NEW proof phase, not the expired header context")
}

func TestWikiMetadataVerifiedPreparationFinalFailureAndPhasePanicDiscard(t *testing.T) {
	for _, mode := range []string{"phase_panic", "final_error", "final_row_mutation", "final_before_mutation", "final_source_revoked", "final_cancel"} {
		t.Run(mode, func(t *testing.T) {
			db, page := wikiMetadataVerifiedPreparationFixture(t)
			tx := db.Begin()
			require.NoError(t, tx.Error)
			defer tx.Rollback()
			base, cancel := context.WithCancel(context.Background())
			defer cancel()
			failure := errors.New("synthetic final source proof dependency")
			var retained context.Context
			finalReached, sourceRevoked, preparingFinal := false, false, false
			err := WithWikiAssetMetadataSnapshot(base, tx, func(ctx context.Context) error {
				query := tx.WithContext(ctx).Model(&WikiPage{}).Where("tenant_id=? AND knowledge_base_id=? AND id=?", 1, "kb", page.ID)
				before := func(work *gorm.DB, candidate *WikiPage) error {
					require.False(t, WikiVerifiedReadActive(work.Statement.Context))
					if sourceRevoked {
						return ErrAssetNotVisible
					}
					if preparingFinal && mode == "final_before_mutation" {
						candidate.Summary = "UNVERIFIED_BEFORE_MUTATION"
					}
					return nil // synthetic source-state sentinel, not genuine source authorization
				}
				ordinary := func(work *gorm.DB, _ *WikiPage) error {
					retained = work.Statement.Context
					if mode == "phase_panic" {
						panic(failure)
					}
					return nil
				}
				final := func(work *gorm.DB, _ *WikiPage) error {
					finalReached = true
					retained = work.Statement.Context
					switch mode {
					case "final_error":
						return failure
					case "final_row_mutation":
						return work.Exec("UPDATE wiki_pages SET summary='UNVERIFIED_FINAL_CHANGE' WHERE id=?", page.ID).Error
					case "final_cancel":
						cancel()
						return work.Statement.Context.Err()
					}
					return nil
				}
				if mode == "phase_panic" {
					require.PanicsWithValue(t, failure, func() {
						_, _ = PrepareWikiMetadataReadVerifiedPages(query, "wiki_pages", []*WikiPage{page}, before, ordinary, final)
					})
					return nil
				}
				prepared, err := PrepareWikiMetadataReadVerifiedPages(query, "wiki_pages", []*WikiPage{page}, before, ordinary, final)
				if err != nil {
					return err
				}
				var n int64
				if err := prepared.Count(&n).Error; err != nil {
					return err
				}
				require.EqualValues(t, 1, n, "buffered result must still be discarded on final failure")
				if mode == "final_source_revoked" {
					sourceRevoked = true
				}
				preparingFinal = true
				return nil
			})
			if mode == "phase_panic" {
				require.NoError(t, err)
			} else {
				require.Error(t, err, "snapshot completion cannot release a partial successful buffer")
				if mode == "final_error" {
					require.ErrorIs(t, err, failure)
				}
				if mode == "final_cancel" {
					require.ErrorIs(t, err, context.Canceled)
				}
				if mode != "final_source_revoked" && mode != "final_before_mutation" {
					require.True(t, finalReached)
				}
			}
			require.NotNil(t, retained)
			_, expired := CheckWikiVerifiedRead(tx.WithContext(retained), "", "kb", page)
			require.Error(t, expired, "panic and final-proof exits must both revoke their exact temporary phase")
		})
	}
}

func TestWikiMetadataVerifiedPreparationRefusesBeforeCountAndCarriesNoStaging(t *testing.T) {
	for _, mode := range []string{"source_denied", "source_error", "changed_grant", "row_mutation", "panic", "cancel", "duplicate", "unknown_row", "foreign_pool", "count_before_complete", "provided_row_mismatch", "stored_row_mismatch_before_guard"} {
		t.Run(mode, func(t *testing.T) {
			db, page := wikiMetadataVerifiedPreparationFixture(t)
			other, _ := wikiMetadataSelectionFixture(t)
			tx := db.Begin()
			require.NoError(t, tx.Error)
			defer tx.Rollback()
			base, cancel := context.WithCancel(context.Background())
			defer cancel()
			failure := errors.New("synthetic original source proof dependency")
			var retained context.Context
			beforeComplete := false
			err := WithWikiAssetMetadataSnapshot(base, tx, func(ctx context.Context) error {
				query := tx.WithContext(ctx).Model(&WikiPage{}).Where("id=?", page.ID)
				pages := []*WikiPage{page}
				if mode == "provided_row_mismatch" {
					copy := *page
					copy.Title = "different caller object"
					pages = []*WikiPage{&copy}
				}
				if mode == "stored_row_mismatch_before_guard" {
					require.NoError(t, tx.Exec("UPDATE wiki_pages SET summary='changed before source phase' WHERE id=?", page.ID).Error)
				}
				if mode == "duplicate" {
					pages = append(pages, page)
				}
				if mode == "unknown_row" {
					copy := *page
					copy.ID = "absent"
					pages = []*WikiPage{&copy}
				}
				before := func(work *gorm.DB, _ *WikiPage) error {
					require.False(t, WikiVerifiedReadActive(work.Statement.Context))
					if mode == "source_denied" {
						return ErrAssetNotVisible
					}
					if mode == "source_error" {
						return failure
					}
					if mode == "panic" {
						panic(failure)
					}
					if mode == "cancel" {
						cancel()
						return base.Err()
					}
					if mode == "count_before_complete" {
						var n int64
						if err := query.Count(&n).Error; err != nil {
							return err
						}
						require.Zero(t, n, "unproved affected row never joins COUNT before completion")
					}
					beforeComplete = true
					return nil
				}
				ordinary := func(work *gorm.DB, _ *WikiPage) error {
					require.True(t, beforeComplete)
					retained = work.Statement.Context
					switch mode {
					case "changed_grant":
						changed := work.WithContext(context.WithValue(work.Statement.Context, TenantRoleContextKey, TenantRoleAdmin))
						_, err := CheckWikiVerifiedRead(changed, "", "kb", page)
						return err
					case "row_mutation":
						return work.Exec("UPDATE wiki_pages SET summary='changed at transfer' WHERE id=?", page.ID).Error
					case "foreign_pool":
						_, err := CheckWikiVerifiedRead(other.WithContext(work.Statement.Context), "", "kb", page)
						return err
					case "count_before_complete":
						var n int64
						require.Error(t, work.Model(&WikiPage{}).Count(&n).Error, "temporary full-proof phase cannot publish COUNT")
					}
					return nil
				}
				run := func() (*gorm.DB, error) {
					return PrepareWikiMetadataReadVerifiedPages(query, "wiki_pages", pages, before, ordinary, ordinary)
				}
				if mode == "panic" {
					require.PanicsWithValue(t, failure, func() { _, _ = run() })
					return nil
				}
				prepared, err := run()
				if mode == "source_denied" {
					if err != nil {
						return err
					}
					var n int64
					if err := prepared.Count(&n).Error; err != nil {
						return err
					}
					require.Zero(t, n)
					return nil
				}
				if mode == "count_before_complete" {
					return err
				}
				if mode == "changed_grant" || mode == "foreign_pool" {
					if err != nil {
						return nil
					}
					var n int64
					if err := prepared.Count(&n).Error; err != nil {
						return err
					}
					require.Zero(t, n, "refused alternate proof context cannot approve this row")
					return nil
				}
				require.Error(t, err)
				if mode == "source_error" {
					require.ErrorIs(t, err, failure)
				}
				if mode == "cancel" {
					require.ErrorIs(t, err, context.Canceled)
				}
				if retained != nil {
					_, expired := CheckWikiVerifiedRead(tx.WithContext(retained), "", "kb", nil)
					require.Error(t, expired)
				}
				if mode == "row_mutation" || mode == "cancel" {
					return err
				}
				return nil
			})
			if mode == "row_mutation" || mode == "cancel" {
				require.Error(t, err)
				if mode == "cancel" {
					require.ErrorIs(t, err, context.Canceled)
				}
			} else {
				require.NoError(t, err)
			}
		})
	}
}
