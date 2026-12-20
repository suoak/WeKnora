package repository

import (
	"context"
	"errors"
	"testing"

	"github.com/Tencent/WeKnora/internal/assetlifecycle/recycle"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type foreignPGBrowserCandidateOwner struct{ invoked bool }

func (o *foreignPGBrowserCandidateOwner) VerifyNativePGBrowserCandidate(*gorm.DB, *types.WikiPage) error {
	o.invoked = true
	return nil
}

type promotedPGBrowserCandidateOwner struct {
	types.NativePGBrowserCandidateOwner
}

func pgBrowserCandidateWeb(f *wikiNativeManagedPGFixture) context.Context {
	ctx := types.WithCaller(context.Background(), types.Caller{TenantID: f.tenant, UserID: "native-reader", Role: types.TenantRoleViewer})
	return types.WithAssetReadScope(types.WithExecutionTenant(types.WithPrincipal(ctx, types.Principal{Type: types.PrincipalWebUser, ID: "native-reader"}), f.tenant))
}

// The genuine PG source fixture has real publication, independent C and two
// persisted parents. No owner success or producer receipt is fabricated.
func TestWikiPGBrowserCandidateNativeOwner(t *testing.T) {
	f := wikiNativeManagedPublicationPG(t)
	healthy := t.Run("healthy", func(t *testing.T) {
		ctx := pgBrowserCandidateWeb(f)
		require.NoError(t, f.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			_, proof, err := selectWikiDocumentInputs(tx, f.kb, f.tenant)
			if err != nil {
				return err
			}
			owner, err := newNativePGBrowserCandidateOwner(tx, ctx, f.root, proof, &pgBrowserCandidateBudget{remaining: pgBrowserCandidateRawLimit}, map[string]bool{})
			if err != nil {
				return err
			}
			if err := owner.run(tx, f.root); err != nil {
				return err
			}
			require.False(t, owner.state.active.Load())
			require.Nil(t, owner.original)
			require.Nil(t, owner.proof)
			require.ErrorIs(t, owner.run(tx, f.root), types.ErrAssetNotVisible, "one-use owner cannot replay")
			return nil
		}))
	})
	if !healthy {
		t.Fatal("native healthy boundary must pass before interpreting negative cases")
	}
	for _, mode := range []string{"copied", "expired", "wrong_pool", "wrong_page", "wrong_authority", "no_op", "promoted", "missing_seal", "seal_growth", "source_revoked", "cancel", "operational"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(pgBrowserCandidateWeb(f))
			defer cancel()
			reached := false
			provenanceReads, transportedBytes := 0, 0
			boundedRefusal := false
			failure := errors.New("native PG original-source operational failure")
			err := f.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
				_, proof, err := selectWikiDocumentInputs(tx, f.kb, f.tenant)
				if err != nil {
					return err
				}
				owner, err := newNativePGBrowserCandidateOwner(tx, ctx, f.root, proof, &pgBrowserCandidateBudget{remaining: pgBrowserCandidateRawLimit}, map[string]bool{})
				if err != nil {
					return err
				}
				defer owner.expire()
				page := *f.root
				actual := tx
				switch mode {
				case "copied":
					copy := *owner
					owner = &copy
				case "expired":
					owner.expire()
				case "wrong_pool":
					reached = true
					return f.db.WithContext(ctx).Transaction(func(other *gorm.DB) error { return owner.run(other, &page) })
				case "wrong_page":
					page.Version++
				case "wrong_authority":
					actual = tx.WithContext(types.WithCaller(ctx, types.Caller{TenantID: f.tenant, UserID: "foreign-reader", Role: types.TenantRoleViewer}))
				case "no_op":
					foreign := &foreignPGBrowserCandidateOwner{}
					reached = true
					err := types.VerifyNativePGBrowserCandidate(tx, &page, foreign)
					require.False(t, foreign.invoked, "custom nil callback is not authority")
					return err
				case "promoted":
					reached = true
					return types.VerifyNativePGBrowserCandidate(tx, &page, &promotedPGBrowserCandidateOwner{owner})
				case "missing_seal":
					if err := tx.Exec("DELETE FROM wiki_mcp_provenance WHERE page_id=?", page.ID).Error; err != nil {
						return err
					}
				case "seal_growth":
					const before = "test:pg_browser_candidate_seal_growth"
					const after = "test:pg_browser_candidate_seal_transport"
					require.NoError(t, tx.Callback().Query().Before("gorm:query").Register(before, func(q *gorm.DB) {
						if q.Statement.Table != "wiki_mcp_provenance" {
							return
						}
						provenanceReads++
						if provenanceReads != 2 {
							return
						}
						// Change the actual row after the first bounded read and just
						// before the full verifier's recapture. The page lock alone
						// does not freeze this provenance cell; no proof is fabricated.
						changed := tx.Exec("UPDATE wiki_mcp_provenance SET source_versions=repeat(' ',262145)||source_versions WHERE page_id=?", page.ID)
						require.NoError(t, changed.Error)
						require.EqualValues(t, 1, changed.RowsAffected)
						reached = true
					}))
					defer tx.Callback().Query().Remove(before)
					require.NoError(t, tx.Callback().Query().After("gorm:query").Register(after, func(q *gorm.DB) {
						if q.Statement.Table != "wiki_mcp_provenance" || provenanceReads != 2 {
							return
						}
						if seal, ok := q.Statement.Dest.(*WikiMCPProvenance); ok {
							transportedBytes = len(seal.SourceVersions)
						}
						boundedRefusal = errors.Is(q.Error, gorm.ErrRecordNotFound) && q.RowsAffected == 0
					}))
					defer tx.Callback().Query().Remove(after)
				case "source_revoked":
					if err := f.change(tx, "resource_revoked"); err != nil {
						return err
					}
				case "cancel":
					cancel()
				case "operational":
					const hook = "test:pg_browser_candidate_source_error"
					if err := tx.Callback().Query().Before("gorm:query").Register(hook, func(q *gorm.DB) {
						if q.Statement.Table == "knowledges" {
							reached = true
							_ = q.AddError(failure)
						}
					}); err != nil {
						return err
					}
					defer tx.Callback().Query().Remove(hook)
				}
				if mode != "operational" && mode != "seal_growth" {
					reached = true
				}
				return owner.run(actual, &page)
			})
			require.True(t, reached, "control must reach its intended boundary")
			require.Error(t, err)
			if mode == "seal_growth" {
				require.Equal(t, 2, provenanceReads, "full verifier must independently recapture after first read")
				require.True(t, boundedRefusal, "oversized provenance must refuse before unrestricted hydration")
				require.Zero(t, transportedBytes, "grown source_versions must never reach the full reader destination")
				require.ErrorIs(t, err, ErrWikiMCPUnverified)
			}
			if mode == "cancel" {
				require.ErrorIs(t, err, context.Canceled)
			}
			if mode == "operational" {
				require.ErrorIs(t, err, failure)
			}
		})
	}
	t.Run("unrelated_revoked_source", func(t *testing.T) {
		// A real restrictive managed source closes ordinary whole-KB projection;
		// genuine independent C remains provable using its own actual source.
		require.NoError(t, f.change(f.db, "resource_revoked"))
		t.Cleanup(func() { require.NoError(t, f.change(f.db, "resource_active")) })
		ctx := pgBrowserCandidateWeb(f)
		require.Error(t, types.CheckAssetWikiPageRead(f.db.WithContext(ctx), f.c))
		require.NoError(t, f.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			_, proof, err := selectWikiDocumentInputs(tx, f.kb, f.tenant)
			if err != nil {
				return err
			}
			return verifyWikiBrowserCandidate(tx, ctx, f.c, proof)
		}))
		require.Error(t, types.CheckLegacySourceRead(f.db.WithContext(ctx), f.resource.KnowledgeID, f.kb), "candidate proof grants no revoked source read")
		require.Error(t, types.CheckAssetWikiPageRead(f.db.WithContext(ctx), f.c), "no candidate phase escapes")
	})
}

// Create an A+B page through the real producer, trash A, reconstruct from B
// through the actual parsed-output issuer, and use its real attestation. The
// fixture is independent of the negative receipt mutation below.
func pgBrowserAffectedCandidate(t *testing.T) (*wikiNativeManagedPGFixture, *types.WikiPage) {
	t.Helper()
	f := wikiNativeManagedPublicationPG(t)
	repo := NewWikiPageRepository(f.db)
	generation := types.WithExecutionTenant(context.Background(), f.tenant)
	b := types.WikiSourceKnowledgeID(f.c.SourceRefs[0])
	producer, _, err := BeginWikiDocumentRefreshGeneration(generation, repo, f.kb, f.resource.KnowledgeID, b)
	require.NoError(t, err)
	traced, trace := StartWikiInputTrace(producer, f.resource.KnowledgeID, b)
	require.NotNil(t, trace)
	page := &types.WikiPage{ID: uuid.NewString(), TenantID: f.tenant, KnowledgeBaseID: f.kb, Slug: "concept/affected-c", Title: "Independent healthy C", ParentSlug: f.c.Slug, Content: "Old managed and C support", PageType: "concept", Status: "published", Version: 1, SourceRefs: types.StringArray{f.resource.KnowledgeID, b}, LastEditSource: types.WikiEditSourceFromContext(traced)}
	page.LastEditorID, _ = types.UserIDFromContext(traced)
	require.NoError(t, repo.Create(traced, page))
	var source types.Knowledge
	require.NoError(t, f.db.Where("id=?", f.resource.KnowledgeID).Take(&source).Error)
	_, err = recycle.New(f.db).Trash(generation, recycle.TrashCommand{TenantID: f.tenant, KBID: f.kb, ActorID: "native-reader", OperationID: uuid.NewString(), Items: []recycle.Selection{{ID: source.ID, UpdatedAt: source.UpdatedAt}}})
	require.NoError(t, err)
	require.NoError(t, f.db.Transaction(func(tx *gorm.DB) error { return QueueAssetWikiRepairs(generation, tx, f.tenant, f.kb, source.ID) }))
	producer, _, err = BeginWikiDocumentRefreshGeneration(generation, repo, f.kb, b)
	require.NoError(t, err)
	var target *WikiDerivedRefreshTarget
	// Keep target selection as actual producer data; unrelated held pages do not
	// establish this page's reconstruction authorization.
	targets := WikiDerivedRefreshTargets(producer, b)
	for i := range targets {
		if targets[i].PageID == page.ID {
			target = &targets[i]
			break
		}
	}
	require.NotNil(t, target)
	require.True(t, target.AssetReconstruction)
	require.Equal(t, page.Version, target.Version)
	require.Equal(t, []string{b}, target.Sources)
	next := *page
	next.SourceRefs = target.SourceRefs
	traced, trace = StartWikiInputTrace(producer, b)
	require.NotNil(t, trace)
	next.LastEditSource = types.WikiEditSourceFromContext(traced)
	next.LastEditorID, _ = types.UserIDFromContext(traced)
	output, err := ParseWikiAssetReconstructionOutput(traced, `{"supported":true,"title":"Independent healthy C","aliases":[],"summary":"Independent healthy C","markdown":"Independent healthy C sibling source"}`)
	require.NoError(t, err)
	_, next.Title, next.Aliases, next.Summary, next.Content = output.Values()
	traced, err = WithParsedWikiAssetReconstruction(traced, &next, output)
	require.NoError(t, err)
	require.NoError(t, repo.Create(traced, &next))
	require.Equal(t, 2, next.Version)
	var receipts int64
	require.NoError(t, f.db.Table("task_pending_ops").Where("scope=? AND op='attested'", types.WikiAssetMetadataAttestationScope).Count(&receipts).Error)
	require.Positive(t, receipts, "actual source-only issuer must have completed")
	return f, &next
}

func TestWikiPGBrowserAffectedCandidateReceipt(t *testing.T) {
	f, page := pgBrowserAffectedCandidate(t)
	check := func(tx *gorm.DB, ctx context.Context) error {
		_, proof, err := selectWikiDocumentInputs(tx, f.kb, f.tenant)
		if err != nil {
			return err
		}
		return verifyWikiBrowserCandidate(tx, ctx, page, proof)
	}
	ctx := pgBrowserCandidateWeb(f)
	healthy := t.Run("healthy", func(t *testing.T) {
		require.NoError(t, f.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error { return check(tx, ctx) }))
	})
	if !healthy {
		t.Fatal("affected real receipt must pass before a missing-receipt control")
	}
	t.Run("missing_receipt", func(t *testing.T) {
		err := f.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if err := tx.Exec("DELETE FROM task_pending_ops WHERE scope=?", types.WikiAssetMetadataAttestationScope).Error; err != nil {
				return err
			}
			return check(tx, ctx)
		})
		require.Error(t, err)
		require.NoError(t, f.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error { return check(tx, ctx) }), "denied mutation rolls back; genuine receipt remains healthy")
	})
}

// The actual installed final owner must recapture bounded provenance too,
// independently of the earlier successful issuance and output read.
func TestWikiPGBrowserFinalGuardSealGrowth(t *testing.T) {
	f := wikiNativeManagedPublicationPG(t)
	ctx := pgBrowserCandidateWeb(f)
	rollback := errors.New("rollback final native seal growth")
	reads, transported := 0, 0
	grown, bounded := false, false
	err := f.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		repo := NewWikiPageRepository(tx)
		issued, err := BeginVerifiedWikiBrowserRead(ctx, repo, f.kb)
		require.NoError(t, err, "actual native construction must succeed before the final guard fault")
		current, err := repo.GetBySlug(issued, f.kb, f.root.Slug)
		require.NoError(t, err, "real final owner baseline, not a forged owner/callback")
		require.Equal(t, f.root.ID, current.ID)
		require.Equal(t, f.root.Content, current.Content)
		const before = "test:pg_browser_final_seal_growth"
		const after = "test:pg_browser_final_seal_transport"
		require.NoError(t, tx.Callback().Query().Before("gorm:query").Register(before, func(q *gorm.DB) {
			if q.Statement.Table != "wiki_mcp_provenance" {
				return
			}
			reads++
			if reads != 1 {
				return
			}
			changed := tx.Exec("UPDATE wiki_mcp_provenance SET source_versions=repeat(' ',262145)||source_versions WHERE page_id=?", f.root.ID)
			require.NoError(t, changed.Error)
			require.EqualValues(t, 1, changed.RowsAffected)
			grown = true
		}))
		defer tx.Callback().Query().Remove(before)
		require.NoError(t, tx.Callback().Query().After("gorm:query").Register(after, func(q *gorm.DB) {
			if q.Statement.Table != "wiki_mcp_provenance" || reads != 1 {
				return
			}
			if seal, ok := q.Statement.Dest.(*WikiMCPProvenance); ok {
				transported = len(seal.SourceVersions)
			}
			bounded = errors.Is(q.Error, gorm.ErrRecordNotFound) && q.RowsAffected == 0
		}))
		defer tx.Callback().Query().Remove(after)
		denied, err := repo.GetBySlug(issued, f.kb, f.root.Slug)
		require.Error(t, err)
		require.Nil(t, denied, "no output may survive final proof failure")
		require.True(t, grown, "actual final owner must reach the provenance recapture")
		require.Equal(t, 1, reads)
		require.True(t, bounded, "full final recapture must refuse before hydration")
		require.Zero(t, transported, "oversized provenance must not reach its destination")
		return rollback
	})
	require.ErrorIs(t, err, rollback)
}
