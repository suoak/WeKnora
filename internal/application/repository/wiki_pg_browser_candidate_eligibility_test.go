package repository

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// Reuse the real managed A+B publication, trash and parsed B reconstruction.
// No historical receipt is minted or negative fixture repaired by this test.
func TestWikiPGBrowserCandidateMetadataEligibility(t *testing.T) {
	f, page := pgBrowserAffectedCandidate(t)
	healthy := t.Run("valid", func(t *testing.T) {
		ctx := pgBrowserCandidateWeb(f)
		require.NoError(t, f.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			eligible, err := wikiPGBrowserCandidateMetadataEligible(tx, page)
			require.NoError(t, err)
			require.True(t, eligible)
			// Eligibility never stands in for complete current source/parent proof.
			_, proof, err := selectWikiDocumentInputs(tx, f.kb, f.tenant)
			if err != nil {
				return err
			}
			return verifyWikiBrowserCandidate(tx, ctx, page, proof)
		}))
	})
	if !healthy {
		t.Fatal("genuine affected valid receipt must reach complete verifier before controls")
	}
	for _, mode := range []string{"missing", "corrupt", "stale", "operational", "schema", "cancel", "operational_cancel", "version_drift", "missing_row", "wrong_pool"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(pgBrowserCandidateWeb(f))
			defer cancel()
			rollback := errors.New("rollback isolated candidate eligibility control")
			failure := errors.New("actual candidate eligibility query dependency")
			reached := false
			err := f.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
				actual := *page
				query := tx
				switch mode {
				case "missing":
					require.NoError(t, tx.Exec("DELETE FROM task_pending_ops WHERE scope=?", types.WikiAssetMetadataAttestationScope).Error)
				case "corrupt":
					require.NoError(t, tx.Exec("UPDATE task_pending_ops SET payload='{}' WHERE scope=?", types.WikiAssetMetadataAttestationScope).Error)
				case "stale":
					require.NoError(t, tx.Exec(`UPDATE task_pending_ops SET payload=jsonb_set(payload::jsonb,'{version}',to_jsonb(?::int))::text WHERE scope=?`, page.Version-1, types.WikiAssetMetadataAttestationScope).Error)
				case "schema":
					// Transactional DDL removes the actually referenced required table;
					// catalog/query failure must never become candidate ineligibility.
					require.NoError(t, tx.Exec("ALTER TABLE knowledge_asset_wiki_holds RENAME TO pg_candidate_missing_holds").Error)
				case "cancel":
					cancel()
				case "version_drift":
					actual.Version++
				case "missing_row":
					actual.ID = uuid.NewString()
				case "wrong_pool":
					query = f.db.WithContext(ctx)
				case "operational", "operational_cancel":
					const hook = "test:pg_candidate_eligibility_dependency"
					require.NoError(t, tx.Callback().Row().Before("gorm:row").Register(hook, func(q *gorm.DB) {
						if strings.Contains(q.Statement.SQL.String(), "SELECT p.version, COALESCE((") {
							reached = true
							if mode == "operational_cancel" {
								cancel()
							}
							_ = q.AddError(failure)
						}
					}))
					defer tx.Callback().Row().Remove(hook)
				}
				eligible, checkErr := wikiPGBrowserCandidateMetadataEligible(query, &actual)
				require.False(t, eligible, "neither denial nor operational error may admit a candidate")
				switch mode {
				case "missing", "corrupt", "stale":
					require.NoError(t, checkErr, "only an executed false predicate may exclude")
				case "operational", "operational_cancel":
					require.True(t, reached, "fault must reach the actual eligibility query")
					require.ErrorIs(t, checkErr, failure)
					if mode == "operational_cancel" {
						require.ErrorIs(t, checkErr, context.Canceled)
					}
				case "schema":
					var state interface{ SQLState() string }
					require.ErrorAs(t, checkErr, &state)
					require.Equal(t, "42P01", state.SQLState())
				case "cancel":
					require.ErrorIs(t, checkErr, context.Canceled)
				case "version_drift", "missing_row":
					require.ErrorIs(t, checkErr, ErrWikiMCPInputsChanged)
				case "wrong_pool":
					require.ErrorIs(t, checkErr, types.ErrAssetNotVisible)
				}
				return rollback
			})
			require.ErrorIs(t, err, rollback)
			// Rollback, not receipt restoration or a fabricated replacement, preserves
			// the independently issued healthy state after every negative mutation.
			fresh := pgBrowserCandidateWeb(f)
			require.NoError(t, f.db.WithContext(fresh).Transaction(func(tx *gorm.DB) error {
				eligible, err := wikiPGBrowserCandidateMetadataEligible(tx, page)
				require.NoError(t, err)
				require.True(t, eligible)
				return nil
			}))
		})
	}
}
