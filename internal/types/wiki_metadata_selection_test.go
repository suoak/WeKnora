package types

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type wikiMetadataSQLCapture struct {
	logger.Interface
	statements []string
}

func (l *wikiMetadataSQLCapture) Trace(_ context.Context, _ time.Time, sql func() (string, int64), _ error) {
	statement, _ := sql()
	l.statements = append(l.statements, statement)
}

func TestWikiMetadataSQLTransportBindsActualBytesWithoutLoggingThem(t *testing.T) {
	const private = "PRIVATE_TRANSPORT_MARKER_0123456789"
	payload := wikiMetadataSQLPayload(`{"transport":"` + private + `"}`)
	converted, err := driver.DefaultParameterConverter.ConvertValue(payload)
	require.NoError(t, err)
	require.Equal(t, string(payload), converted)
	require.NotContains(t, fmt.Sprintf("%v %#v %q", payload, payload, payload), private)
	encoded, err := json.Marshal([]any{payload})
	require.NoError(t, err)
	require.NotContains(t, string(encoded), private)
	db := assetReadFixture(t)
	trace := &wikiMetadataSQLCapture{Interface: logger.Default}
	var actual string
	require.NoError(t, db.Session(&gorm.Session{Logger: trace}).Raw("SELECT json_extract(?, '$.transport')", payload).Scan(&actual).Error)
	require.Equal(t, private, actual, "driver must receive exact underlying JSON, not the redacted log representation")
	require.NotEmpty(t, trace.statements)
	require.NotContains(t, strings.Join(trace.statements, "\n"), private)
}

func TestWikiMetadataSelectionRejectsUnknownScopeAndExpiredProbe(t *testing.T) {
	db, _ := wikiMetadataSelectionFixture(t)
	callback := func(*gorm.DB, *WikiPage) error { return nil }
	_, err := PrepareWikiAssetMetadataRead(db.Model(&WikiPage{}), "wiki_pages", callback)
	require.Error(t, err, "an ordinary DB handle is not an operation owner")
	tx := db.Begin()
	require.NoError(t, tx.Error)
	defer tx.Rollback()
	require.NoError(t, WithWikiAssetMetadataSnapshot(context.Background(), tx, func(ctx context.Context) error {
		for _, query := range []*gorm.DB{
			tx.WithContext(ctx).Table("(SELECT * FROM wiki_pages WHERE tenant_id=?) AS p", 1),
			tx.WithContext(ctx).Model(&WikiPage{}).Group("knowledge_base_id"),
			tx.WithContext(ctx).Session(&gorm.Session{SkipHooks: true}).Model(&WikiPage{}),
		} {
			_, err := PrepareWikiAssetMetadataRead(query, "wiki_pages", callback)
			require.Error(t, err)
		}
		var observed context.Context
		require.NoError(t, db.Callback().Row().Before("gorm:row").Register("test:metadata_probe_capture", func(query *gorm.DB) {
			if query.Statement.Context.Value(wikiMetadataProbeKey{}) != nil {
				observed = query.Statement.Context
			}
		}))
		defer db.Callback().Row().Remove("test:metadata_probe_capture")
		_, err := PrepareWikiAssetMetadataRead(tx.WithContext(ctx).Model(&WikiPage{}).Where("id=?", "page"), "wiki_pages", callback)
		require.NoError(t, err)
		require.NotNil(t, observed)
		var count int64
		require.Error(t, tx.WithContext(observed).Model(&WikiPage{}).Count(&count).Error,
			"scan-only probe deactivates before proof/COUNT and cannot escape")
		return nil
	}))
}

func TestWikiMetadataSelectionProofRootMaterializesEmptyStatement(t *testing.T) {
	db, _ := wikiMetadataSelectionFixture(t)
	tx := db.Begin()
	require.NoError(t, tx.Error)
	defer tx.Rollback()
	require.NoError(t, WithWikiAssetMetadataSnapshot(context.Background(), tx, func(ctx context.Context) error {
		owner := ctx.Value(wikiMetadataSnapshotKey{}).(*wikiMetadataSnapshot)
		outer := tx.WithContext(ctx).Model(&WikiPage{}).Where("id=?", "page").Select("title").Limit(1)
		return wikiMetadataBoundedProof(outer, owner, func(clean *gorm.DB) error {
			require.True(t, owner.owns(clean), "same exact transaction and authority owner must survive")
			require.Nil(t, clean.Statement.Model)
			require.Empty(t, clean.Statement.Table)
			require.Nil(t, clean.Statement.TableExpr)
			require.Empty(t, clean.Statement.Clauses)
			require.Empty(t, clean.Statement.Selects)
			var receipt TaskPendingOp
			if err := clean.Where("scope=?", WikiAssetMetadataAttestationScope).Take(&receipt).Error; err != nil {
				return err
			}
			require.NotZero(t, receipt.ID)
			require.Nil(t, clean.Statement.Model, "a nested reader must not contaminate the next receipt/source read")
			require.Empty(t, clean.Statement.Clauses)
			var page WikiPage
			return clean.Where("id=?", "healthy").Take(&page).Error
		})
	}))
}

// Transport/filter protocol unit only. The callback below is a sentinel, not
// ordinary production source proof; genuine issuer/source-content tests live
// in repository, where the actual fixed callback is available.
func wikiMetadataSelectionFixture(t *testing.T) (*gorm.DB, *WikiPage) {
	t.Helper()
	db, page, _ := wikiSQLiteVerifierFixture(t)
	for _, id := range []string{"page", "legacy"} {
		if id == "legacy" {
			require.NoError(t, db.Create(&WikiPage{
				ID: id, TenantID: 1, KnowledgeBaseID: "kb", Slug: "concept/legacy",
				Title: "UNPROVEN_A_ONLY", Content: "UNPROVEN_A_ONLY", Version: 2, SourceRefs: StringArray{"live"},
			}).Error)
		}
		require.NoError(t, db.Exec(`INSERT INTO knowledge_asset_wiki_holds
 (tenant_id,page_id,trash_record_id,knowledge_id,page_version,resolved_at)
 VALUES(1,?,'old-A','trash',1,CURRENT_TIMESTAMP)`, id).Error)
	}
	require.NoError(t, db.Create(&WikiPage{
		ID: "healthy", TenantID: 1, KnowledgeBaseID: "kb", Slug: "concept/healthy",
		Title: "Healthy", Version: 1, SourceRefs: StringArray{"live"},
	}).Error)
	return db, page
}

func TestWikiMetadataSelectionProvesBeforeCountAndRetainsExactFilterOrder(t *testing.T) {
	for _, filter := range []string{"all", "page", "healthy", "legacy"} {
		t.Run(filter, func(t *testing.T) {
			db, _ := wikiMetadataSelectionFixture(t)
			tx := db.Begin()
			require.NoError(t, tx.Error)
			defer tx.Rollback()
			calls := 0
			var retained *gorm.DB
			err := WithWikiAssetMetadataSnapshot(context.Background(), tx, func(ctx context.Context) error {
				query := tx.WithContext(ctx).Model(&WikiPage{}).Where("knowledge_base_id=?", "kb")
				if filter != "all" {
					query = query.Where("id=?", filter)
				}
				prepared, err := PrepareWikiAssetMetadataRead(query, "wiki_pages", func(db *gorm.DB, page *WikiPage) error {
					calls++
					require.Nil(t, db.Statement.Model, "private proof must not inherit the outer Wiki COUNT/Find model")
					require.Empty(t, db.Statement.Table, "receipt/source reads use their own table without losing the owner tx")
					require.Equal(t, "page", page.ID, "no unrelated/receiptless row enters proof callback")
					require.NoError(t, CheckWikiAssetMetadataAttestation(db, page))
					return nil
				})
				require.NoError(t, err)
				retained = prepared
				var total int64
				require.NoError(t, prepared.Count(&total).Error)
				switch filter {
				case "all":
					require.EqualValues(t, 2, total)
				case "page", "healthy":
					require.EqualValues(t, 1, total)
				case "legacy":
					require.Zero(t, total, "known empty approval denies affected rows before COUNT")
				}
				var pages []*WikiPage
				require.NoError(t, prepared.Order("id DESC").Limit(1).Find(&pages).Error)
				if filter == "all" || filter == "page" {
					require.Positive(t, calls, "ordinary proof must run BEFORE count/fetch")
					require.Len(t, pages, 1)
					require.Equal(t, "page", pages[0].ID)
				} else {
					require.Zero(t, calls)
				}
				return nil
			})
			require.NoError(t, err)
			var count int64
			require.Error(t, retained.Count(&count).Error, "completed operation cannot reuse an approval")
		})
	}
}

func TestWikiMetadataSelectionWholeRequestFailureAndBudgetRefusal(t *testing.T) {
	for _, mode := range []string{"ordinary_error", "ordinary_denial", "cancel", "raw", "encoded", "count", "time", "nil_callback", "final_epoch"} {
		t.Run(mode, func(t *testing.T) {
			db, _ := wikiMetadataSelectionFixture(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			tx := db.Begin()
			require.NoError(t, tx.Error)
			defer tx.Rollback()
			failure := errors.New("synthetic ordinary proof dependency failure")
			var returned *gorm.DB
			err := WithWikiAssetMetadataSnapshot(ctx, tx, func(ctx context.Context) error {
				owner := ctx.Value(wikiMetadataSnapshotKey{}).(*wikiMetadataSnapshot)
				switch mode {
				case "raw":
					owner.budget.raw = wikiMetadataRawLimit
				case "encoded":
					owner.budget.encoded = wikiMetadataEncodedLimit
				case "count":
					owner.budget.candidates = wikiMetadataCandidateLimit
				case "time":
					owner.budget.work = wikiMetadataProofDuration
				}
				callback := func(*gorm.DB, *WikiPage) error {
					switch mode {
					case "ordinary_error":
						return failure
					case "ordinary_denial":
						return ErrAssetNotVisible
					case "cancel":
						cancel()
						return ctx.Err()
					}
					return nil
				}
				if mode == "nil_callback" {
					callback = nil
				}
				prepared, err := PrepareWikiAssetMetadataRead(tx.WithContext(ctx).Model(&WikiPage{}).
					Where("knowledge_base_id=?", "kb"), "wiki_pages", callback)
				if err != nil {
					require.Nil(t, prepared)
					return err
				}
				returned = prepared
				var count int64
				if err := prepared.Count(&count).Error; err != nil {
					return err
				}
				if mode == "ordinary_denial" {
					require.EqualValues(t, 1, count)
				}
				if mode == "final_epoch" {
					return tx.Exec("UPDATE document_access_epochs SET generation=2").Error
				}
				return nil
			})
			if mode == "ordinary_denial" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			if mode == "ordinary_error" {
				require.ErrorIs(t, err, failure)
			}
			if mode == "cancel" {
				require.ErrorIs(t, err, context.Canceled)
			}
			if mode == "raw" || mode == "encoded" || mode == "count" || mode == "time" {
				require.True(t, WikiMetadataReadBudgetOnly(err))
			}
			if returned != nil {
				var count int64
				require.Error(t, returned.Count(&count).Error, "failed outer operation cannot expose partial totals")
			}
		})
	}
}

func TestWikiMetadataEmptySelectionStillRevalidatesCallerAtCompletion(t *testing.T) {
	db, _ := wikiMetadataSelectionFixture(t)
	tx := db.Begin()
	require.NoError(t, tx.Error)
	defer tx.Rollback()
	key := TenantAPIKeyScope{KeyID: 1, KnowledgeBaseIDs: StringArray{"kb"}}
	ctx := context.WithValue(context.Background(), TenantAPIKeyScopeContextKey, key)
	err := WithWikiAssetMetadataSnapshot(ctx, tx, func(ctx context.Context) error {
		prepared, err := PrepareWikiAssetMetadataRead(tx.WithContext(ctx).Model(&WikiPage{}).
			Where("id=?", "legacy"), "wiki_pages", func(*gorm.DB, *WikiPage) error {
			t.Fatal("receiptless row must not enter ordinary proof")
			return nil
		})
		require.NoError(t, err)
		var total int64
		require.NoError(t, prepared.Count(&total).Error)
		require.Zero(t, total)
		key.KnowledgeBaseIDs[0] = "other"
		return nil
	})
	require.ErrorIs(t, err, ErrAssetNotVisible)
}

func TestWikiMetadataSelectionRejectsPhysicalTypeChangesBeforeCount(t *testing.T) {
	for _, mode := range []string{"sql_null", "text", "blob"} {
		t.Run(mode, func(t *testing.T) {
			db, original := wikiMetadataSelectionFixture(t)
			before, err := WikiAssetMetadataGoDigest(original)
			require.NoError(t, err)
			tx := db.Begin()
			require.NoError(t, tx.Error)
			defer tx.Rollback()
			err = WithWikiAssetMetadataSnapshot(context.Background(), tx, func(ctx context.Context) error {
				prepared, err := PrepareWikiAssetMetadataRead(tx.WithContext(ctx).Model(&WikiPage{}).
					Where("id=?", original.ID), "wiki_pages", func(*gorm.DB, *WikiPage) error { return nil })
				require.NoError(t, err)
				statements := map[string]string{
					"sql_null": "UPDATE wiki_pages SET aliases=NULL WHERE id='page'",
					"text":     "UPDATE wiki_pages SET aliases=CAST(aliases AS TEXT) WHERE id='page'",
					"blob":     "UPDATE wiki_pages SET content=CAST(content AS BLOB) WHERE id='page'",
				}
				require.NoError(t, tx.Exec(statements[mode]).Error)
				var changed WikiPage
				require.NoError(t, tx.Raw("SELECT * FROM wiki_pages WHERE id='page'").Scan(&changed).Error)
				after, err := WikiAssetMetadataGoDigest(&changed)
				require.NoError(t, err)
				require.Equal(t, before, after, "hydrated Go equality cannot authorize a physical NULL/type change")
				var count int64
				require.NoError(t, prepared.Count(&count).Error)
				require.Zero(t, count, "exact physical tuple must exclude changed row before COUNT")
				return nil
			})
			require.Error(t, err, "final owner also refuses altered physical dependency")
		})
	}
}

// Protocol-only synthetic ledger: this tests accounting and exact transport,
// not production fresh-output issuance (covered by repository lifecycle tests).
func TestWikiMetadataSelectionDistinctAffectedParentAndFinishAccounting(t *testing.T) {
	db, parent, receipt := wikiSQLiteVerifierFixture(t)
	addHold := func(id string) {
		require.NoError(t, db.Exec(`INSERT INTO knowledge_asset_wiki_holds
 (tenant_id,page_id,trash_record_id,knowledge_id,page_version,resolved_at)
 VALUES(1,?,'old-A','trash',1,CURRENT_TIMESTAMP)`, id).Error)
	}
	addHold(parent.ID)
	parentHash, err := WikiAssetMetadataParentPhysicalDigest(db, parent.ID, 1, "kb")
	require.NoError(t, err)
	versions, err := json.Marshal(receipt.SourceVersions)
	require.NoError(t, err)
	for _, id := range []string{"child-a", "child-b"} {
		child := *parent
		child.ID, child.Slug, child.ParentSlug = id, "concept/"+id, parent.Slug
		require.NoError(t, db.Create(&child).Error)
		require.NoError(t, db.Raw("SELECT * FROM wiki_pages WHERE id=?", id).Scan(&child).Error)
		r := receipt
		r.Page = id
		r.Navigation = []WikiAssetMetadataNavigation{{Kind: "page", ID: parent.ID, SHA256: parentHash}}
		r.RowSHA256, err = WikiAssetMetadataPhysicalDigest(db, "page", id, 1, "kb")
		require.NoError(t, err)
		r.ImmutableSHA256, err = WikiAssetMetadataImmutablePhysicalDigest(db, &child)
		require.NoError(t, err)
		r.GoSHA256, err = WikiAssetMetadataGoDigest(&child)
		require.NoError(t, err)
		require.NoError(t, db.Exec("INSERT INTO wiki_mcp_provenance VALUES(?,1,'kb',?,?,?)",
			id, r.SealSHA256, r.DependencySHA256, string(versions)).Error)
		wikiSQLiteVerifierReceipt(t, db, r)
		addHold(id)
	}
	tx := db.Begin()
	require.NoError(t, tx.Error)
	defer tx.Rollback()
	var retained *wikiMetadataSnapshot
	err = WithWikiAssetMetadataSnapshot(context.Background(), tx, func(ctx context.Context) error {
		retained = ctx.Value(wikiMetadataSnapshotKey{}).(*wikiMetadataSnapshot)
		retained.budget.candidates = wikiMetadataCandidateLimit - 3
		for range 2 {
			prepared, err := PrepareWikiAssetMetadataRead(tx.WithContext(ctx).Model(&WikiPage{}).
				Where("knowledge_base_id=?", "kb"), "wiki_pages", func(*gorm.DB, *WikiPage) error { return nil })
			require.NoError(t, err)
			var count int64
			require.NoError(t, prepared.Count(&count).Error)
			require.EqualValues(t, 3, count)
			require.Equal(t, wikiMetadataCandidateLimit, retained.budget.candidates)
			require.Len(t, retained.finish, 3, "same physical rows register one final callback each")
		}
		return nil
	})
	require.NoError(t, err, "shared affected parent is already counted when final reproof runs")
	require.Equal(t, wikiMetadataCandidateLimit, retained.budget.candidates)
	require.Positive(t, retained.budget.raw, "repeated dependency transport still consumes byte/work budgets")
}
