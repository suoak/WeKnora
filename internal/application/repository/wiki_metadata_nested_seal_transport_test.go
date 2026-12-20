package repository_test

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Detect the REAL shared full source verifier call, not an ordinal Take that
// could silently move to preflight/recapture. No production flag or capability
// is installed for test instrumentation; only bounded function names are read.
func metadataNestedFullVerifier() bool {
	var pcs [48]uintptr
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs[:])])
	for {
		frame, more := frames.Next()
		if strings.HasSuffix(frame.Function, ".verifyWikiSourceProofWithSealReader") {
			return true
		}
		if !more {
			return false
		}
	}
}

func metadataNestedSizePredicate(expression clause.Expression) bool {
	switch v := expression.(type) {
	case clause.Expr:
		return strings.Contains(v.SQL, "COALESCE(length(CAST(source_versions AS BLOB)),0)=?") &&
			strings.Contains(v.SQL, "COALESCE(length(CAST(page_sha256 AS BLOB)),0)=?")
	case clause.Where:
		for _, child := range v.Exprs {
			if metadataNestedSizePredicate(child) {
				return true
			}
		}
	case clause.AndConditions:
		for _, child := range v.Exprs {
			if metadataNestedSizePredicate(child) {
				return true
			}
		}
	}
	return false
}

func TestWikiMetadataNestedOrdinarySealTransport(t *testing.T) {
	for _, branch := range []string{"original_generated", "private_generated", "original_manual", "private_manual"} {
		for _, mode := range []string{"current", "grow_versions", "grow_page_hash"} {
			t.Run(branch+"/"+mode, func(t *testing.T) {
				manual := strings.HasSuffix(branch, "manual")
				original := strings.HasPrefix(branch, "original_")
				var db *gorm.DB
				var page *types.WikiPage
				base := documentaccess.Web("A", 1)
				if manual {
					db, page, base = wikiMetadataManualTransportFixture(t, "public-two")
				} else {
					db, _, page, _ = assetWikiRevokedBrowserFixture(t, false)
				}
				if original {
					base = types.WithLocalSourceContentRead(base)
				}
				finish := func() error { return nil }
				if manual {
					var err error
					base, finish, err = access.BeginPortalWikiRead(base, 1, page.KnowledgeBaseID)
					require.NoError(t, err)
				}
				nestedTakes, injected := 0, false
				require.NoError(t, db.Callback().Query().Before("gorm:query").Register("test:nested_seal_transport", func(work *gorm.DB) {
					if _, ok := work.Statement.Dest.(*repository.WikiMCPProvenance); !ok || !metadataNestedFullVerifier() {
						return
					}
					nestedTakes++
					require.True(t, metadataNestedSizePredicate(work.Statement.Clauses["WHERE"].Expression),
						"nested ordinary verifier must bind size BEFORE its actual Take")
					if injected || mode == "current" {
						return
					}
					injected = true
					field := "source_versions"
					if mode == "grow_page_hash" {
						field = "page_sha256"
					}
					// Adversarial private-fixture mutation after THIS nested size
					// header. Fixed field choice; no real app/provider/source I/O.
					clean := work.Session(&gorm.Session{NewDB: true, Initialized: true}).Session(&gorm.Session{})
					_ = work.AddError(clean.Exec("UPDATE wiki_mcp_provenance SET "+field+"=? WHERE page_id=?",
						strings.Repeat("f", 256<<10+1), page.ID).Error)
				}))
				require.NoError(t, db.Callback().Query().After("gorm:query").Register("test:nested_no_oversize_hydration", func(work *gorm.DB) {
					if seal, ok := work.Statement.Dest.(*repository.WikiMCPProvenance); ok {
						require.LessOrEqual(t, len(seal.SourceVersions), 256<<10, "final denial is too late after oversized hydration")
						require.LessOrEqual(t, len(seal.PageSHA256), 64)
					}
				}))
				ctx := repository.WithWikiInteractiveRead(base)
				err := repository.WithWikiInteractiveSnapshot(ctx, repository.NewWikiPageRepository(db),
					func(scoped context.Context, _ interfaces.WikiPageRepository, tx *gorm.DB) error {
						if manual {
							if original {
								return repository.VerifyOriginalWikiMetadataSourceForTest(tx.WithContext(scoped), page)
							}
							return repository.VerifyPrivateSelectedWikiMetadataOrdinaryForTest(tx.WithContext(scoped), page)
						}
						query := tx.WithContext(scoped).Model(&types.WikiPage{}).
							Where("tenant_id=? AND knowledge_base_id=? AND id=?", 1, "public-two", page.ID)
						var prepared *gorm.DB
						var err error
						if original {
							prepared, err = repository.PrepareSQLiteWikiMetadataForTest(query)
						} else {
							prepared, err = repository.PrepareSelectedSQLiteWikiMetadataForTest(query, 1, "public-two", []*types.WikiPage{page})
						}
						if err == nil && mode != "current" {
							// A pure denial may produce a complete EMPTY metadata
							// selection. Prove that the rejected candidate cannot
							// remain in its predicate; this is not a public route.
							predicate, proofErr := types.WikiAssetMetadataReadPredicate(prepared, "p")
							if proofErr != nil {
								return proofErr
							}
							var allowed int64
							if err := tx.WithContext(prepared.Statement.Context).Raw(`SELECT count(*) FROM wiki_pages p
 WHERE p.id=? AND p.tenant_id=1 AND p.knowledge_base_id='public-two' AND (?)`, page.ID, predicate).Scan(&allowed).Error; err != nil {
								return err
							}
							require.Zero(t, allowed, "nested transport denial must not retain metadata membership")
						}
						return err
					})
				err = errors.Join(err, finish())
				require.Positive(t, nestedTakes, "actual full verifier must execute; a rejected earlier preflight cannot pass this case")
				if mode == "current" {
					require.NoError(t, err)
				} else {
					require.True(t, injected)
					// Pure visibility denial may omit the affected candidate in
					// preparation. No prepared public body/count is emitted here.
					if manual {
						require.Error(t, err)
					}
				}
			})
		}
	}
}
