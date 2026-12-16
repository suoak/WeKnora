package repository_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func wikiMetadataManualTransportFixture(t *testing.T, kb string) (*gorm.DB, *types.WikiPage, context.Context) {
	t.Helper()
	f := documentaccess.New(t)
	resolver := f.Portal(t)
	db, err := types.EnableAssetLifecycleGuards(types.EnablePrivateKBGuards(types.EnableLegacyReadGuards(f.DB)))
	require.NoError(t, err)
	page := &types.WikiPage{
		ID: "transport-manual", TenantID: 1, KnowledgeBaseID: kb, Slug: "concept/transport-manual",
		Title: "Authenticated human publication", Content: "SYNTHETIC_MANUAL_TRANSPORT", PageType: "concept",
		Status: "published", Version: 1, LastEditSource: types.WikiEditSourceUser, LastEditorID: "A",
	}
	human := types.WithWikiEditSource(context.WithValue(documentaccess.Web("A", 1), types.UserIDContextKey, "A"), types.WikiEditSourceUser)
	require.NoError(t, repository.NewWikiPageRepository(db).Create(human, page))
	ctx := documentaccess.Key("A", 1, 1, true)
	targets, err := resolver.Resolve(ctx, []string{kb})
	require.NoError(t, err)
	require.Len(t, targets, 1)
	require.Equal(t, kb == "public-two", targets[0].Public(), "actual public and private grant protocols must both run")
	ctx, err = access.PortalWikiContext(ctx, targets[0])
	require.NoError(t, err)
	return db, page, ctx
}

// Positive seals come from real selected generation/authenticated manual
// publication. Only adversarial negative rows are edited directly. The old
// source component's existing local serving mode is explicit and is NOT the
// new selected-reader positive path (covered separately without local mode).
func TestWikiMetadataOriginalAndPrivateSealTransport(t *testing.T) {
	for _, branch := range []string{"original_generated", "original_manual_public", "original_manual_private", "private_generated", "private_manual_public", "private_manual_private"} {
		for _, mode := range []string{"current", "duplicate", "escaped_duplicate", "oversize", "page_hash_oversize", "grow_after_header", "dependency", "cancel", "bare_context"} {
			t.Run(branch+"/"+mode, func(t *testing.T) {
				manual := strings.Contains(branch, "_manual_")
				var db *gorm.DB
				var page *types.WikiPage
				base := documentaccess.Web("A", 1)
				if manual {
					kb := "public-two"
					if strings.HasSuffix(branch, "_private") {
						kb = "private-home"
					}
					db, page, base = wikiMetadataManualTransportFixture(t, kb)
				} else {
					db, _, _, page, _ = wikiSelectedAdmissionFixture(t)
				}
				var baseline repository.WikiMCPProvenance
				require.NoError(t, db.Where("page_id=?", page.ID).Take(&baseline).Error)
				var closure map[string]string
				require.NoError(t, json.Unmarshal([]byte(baseline.SourceVersions), &closure))
				require.Len(t, closure, 1)
				var key, version string
				for key, version = range closure {
				}
				original := strings.HasPrefix(branch, "original_")
				if manual && mode == "bare_context" {
					base = documentaccess.Web("A", 1)
				}
				if original {
					base = types.WithLocalSourceContentRead(base)
				}
				base, cancel := context.WithCancel(base)
				defer cancel()
				finishAuthority := func() error { return nil }
				if manual && mode != "bare_context" {
					var err error
					// The real manual read protocol issues authority BEFORE the
					// SQLite connection is held. Fresh completion runs after release.
					base, finishAuthority, err = access.BeginPortalWikiRead(base, 1, page.KnowledgeBaseID)
					require.NoError(t, err)
				}
				switch mode {
				case "duplicate", "escaped_duplicate":
					encodedKey, err := json.Marshal(key)
					require.NoError(t, err)
					second := string(encodedKey)
					if mode == "escaped_duplicate" {
						second = `"\u` + map[bool]string{true: "006b", false: "0070"}[manual] + key[1:] + `"`
					}
					duplicate := `{` + string(encodedKey) + `:"` + version + `",` + second + `:"` + version + `"}`
					require.NoError(t, db.Exec("UPDATE wiki_mcp_provenance SET source_versions=? WHERE page_id=?", duplicate, page.ID).Error)
				case "oversize":
					require.NoError(t, db.Exec("UPDATE wiki_mcp_provenance SET source_versions=? WHERE page_id=?", strings.Repeat(" ", 256<<10)+baseline.SourceVersions, page.ID).Error)
				case "page_hash_oversize":
					require.NoError(t, db.Exec("UPDATE wiki_mcp_provenance SET page_sha256=? WHERE page_id=?", strings.Repeat("f", 256<<10+1), page.ID).Error)
				}
				failure := errors.New("synthetic bounded seal transport dependency")
				headerCalls, takes := 0, 0
				require.NoError(t, db.Callback().Row().Before("gorm:row").Register("test:seal_transport_header", func(work *gorm.DB) {
					if !strings.Contains(work.Statement.SQL.String(), "AS versions,") {
						return
					}
					headerCalls++
					if mode == "dependency" {
						_ = work.AddError(failure)
					}
					if mode == "cancel" {
						cancel()
					}
				}))
				require.NoError(t, db.Callback().Query().Before("gorm:query").Register("test:seal_transport_take", func(work *gorm.DB) {
					if _, ok := work.Statement.Dest.(*repository.WikiMCPProvenance); !ok {
						return
					}
					takes++
					if mode == "grow_after_header" && takes == 1 {
						clean := work.Session(&gorm.Session{NewDB: true, Initialized: true}).Session(&gorm.Session{})
						_ = work.AddError(clean.Exec("UPDATE wiki_mcp_provenance SET source_versions=? WHERE page_id=?", strings.Repeat(" ", 256<<10)+baseline.SourceVersions, page.ID).Error)
					}
				}))
				ctx := repository.WithWikiInteractiveRead(base)
				err := repository.WithWikiInteractiveSnapshot(ctx, repository.NewWikiPageRepository(db),
					func(scoped context.Context, _ interfaces.WikiPageRepository, tx *gorm.DB) error {
						if original {
							return repository.VerifyOriginalWikiMetadataSourceForTest(tx.WithContext(scoped), page)
						}
						return repository.VerifyPrivateSelectedWikiMetadataSourceForTest(tx.WithContext(scoped), page)
					})
				err = errors.Join(err, finishAuthority())
				if mode == "current" || mode == "bare_context" && !manual {
					require.NoError(t, err)
					require.Positive(t, takes)
				} else {
					require.Error(t, err)
					if mode == "dependency" {
						require.ErrorIs(t, err, failure)
					}
					if mode == "cancel" {
						require.ErrorIs(t, err, context.Canceled)
					}
					if mode == "oversize" || mode == "page_hash_oversize" || mode == "dependency" || mode == "cancel" {
						require.Zero(t, takes, "refuse before full seal hydration")
					}
				}
				require.Positive(t, headerCalls)
			})
		}
	}
}

func TestWikiSelectedPrivatePhaseRejectsOriginalPoolBeforeSQL(t *testing.T) {
	db, repo, page, _ := assetWikiRevokedBrowserFixture(t, false)
	ctx, cancel := context.WithTimeout(repository.WithWikiInteractiveRead(documentaccess.Web("A", 1)), time.Second)
	defer cancel()
	queries := 0
	require.NoError(t, db.Callback().Row().Before("gorm:row").Register("test:phase_no_root_sql", func(*gorm.DB) { queries++ }))
	require.NoError(t, repository.WithWikiInteractiveSnapshot(ctx, repo,
		func(scoped context.Context, _ interfaces.WikiPageRepository, _ *gorm.DB) error {
			before := queries
			err := repository.VerifyPrivateSelectedWikiMetadataSourceForTest(db.WithContext(scoped), page)
			require.Error(t, err)
			require.Equal(t, before, queries, "same context cannot turn the original pool into the held tx")
			return nil
		}))
}
