package service

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

var grantExpiryUTC8 = time.FixedZone("UTC+8", 8*60*60)

func issueTemporaryWebGrant(t *testing.T, f *grantAuthorityFixture, expires time.Time) (context.Context, string, string) {
	t.Helper()
	ctx := grantWebContext(f.userID, f.tenantID)
	session := &types.Session{TenantID: f.tenantID, UserID: f.userID}
	require.NoError(t, f.db.Create(session).Error)
	ref, err := f.catalog.Register(ctx, f.tenantID, "local://1/exports/expiry-web.md",
		interfaces.ResourceRegistration{Kind: "file", ContentHash: "expiry-web-hash"})
	require.NoError(t, err)
	document := &types.TemporaryDocument{
		ID: "expiry-web-doc", TenantID: f.tenantID, SessionID: session.ID, ResourceRef: ref,
		FileName: "expiry-web.md", FileType: "md", Status: types.TemporaryDocumentStatusReady,
		ExpiresAt: expires,
	}
	require.NoError(t, f.db.Create(document).Error)
	require.NoError(t, f.catalog.Bind(ctx, ref, types.ResourceOwnerTemporaryDocument,
		document.ID, types.ResourceRelationAttachment))
	f.ref = ref
	token := f.issue(ctx, t)
	return ctx, token, document.ID
}

func issueTemporaryAPIGrant(t *testing.T, f *grantAuthorityFixture, expires time.Time) (context.Context, string, string) {
	t.Helper()
	ctx := apiGrantTestKey(t, f, 102)
	session := &types.Session{TenantID: f.tenantID, UserID: types.SessionOwnerIDFromContext(ctx)}
	require.NoError(t, f.db.Create(session).Error)
	ref, err := f.catalog.Register(ctx, f.tenantID, "local://1/exports/expiry-api.md",
		interfaces.ResourceRegistration{Kind: "file", ContentHash: "expiry-api-hash"})
	require.NoError(t, err)
	document := &types.TemporaryDocument{
		ID: "expiry-api-doc", TenantID: f.tenantID, SessionID: session.ID, ResourceRef: ref,
		FileName: "expiry-api.md", FileType: "md", Status: types.TemporaryDocumentStatusReady,
		ExpiresAt: expires,
	}
	require.NoError(t, f.db.Create(document).Error)
	require.NoError(t, f.catalog.Bind(ctx, ref, types.ResourceOwnerTemporaryDocument,
		document.ID, types.ResourceRelationAttachment))
	f.ref = ref
	token := f.issue(ctx, t)
	return ctx, token, document.ID
}

func issueTemporaryMachineGrant(t *testing.T, f *grantAuthorityFixture, kind string) (context.Context, string, string) {
	t.Helper()
	ctx := machineFixtureContext(t, f, kind)
	useIndependentMachineChatResource(ctx, t, f)
	bindMachineFixtureOwner(ctx, t, f, types.ResourceOwnerTemporaryDocument)
	token := f.issue(ctx, t)
	require.Equal(t, types.ResourceOwnerTemporaryDocument, storedMachineGrant(t, f).OwnerType)
	return ctx, token, "independent-owner"
}

func setTemporaryDocumentExpiry(t *testing.T, f *grantAuthorityFixture, id string, value any) {
	t.Helper()
	require.NoError(t, f.db.Model(&types.TemporaryDocument{}).Where("id=?", id).Update("expires_at", value).Error)
}

func temporaryDocumentStoredExpiry(t *testing.T, f *grantAuthorityFixture, id string) string {
	t.Helper()
	var raw string
	require.NoError(t, f.db.Raw("SELECT CAST(expires_at AS TEXT) FROM temporary_documents WHERE id=?", id).Scan(&raw).Error)
	return raw
}

func TestTemporaryDocumentExpirySQLiteActualEntrypoints(t *testing.T) {
	modes := []string{"web", "api", "machine"}
	for _, mode := range modes {
		for _, tc := range []struct {
			name    string
			expires func(time.Time) time.Time
			live    bool
		}{
			{"utc_expired", func(now time.Time) time.Time { return now.UTC().Add(-time.Hour) }, false},
			{"plus08_expired", func(now time.Time) time.Time { return now.In(grantExpiryUTC8).Add(-time.Hour) }, false},
			{"utc_future", func(now time.Time) time.Time { return now.UTC().Add(time.Hour) }, true},
			{"plus08_future", func(now time.Time) time.Time { return now.In(grantExpiryUTC8).Add(time.Hour) }, true},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				f := newGrantAuthorityFixture(t)
				now := time.Now()
				wantExpiry := tc.expires(now)
				var ctx context.Context
				var token, ownerID string
				switch mode {
				case "web":
					ctx, token, ownerID = issueTemporaryWebGrant(t, f, wantExpiry)
				case "api":
					ctx, token, ownerID = issueTemporaryAPIGrant(t, f, wantExpiry)
				case "machine":
					ctx, token, ownerID = issueTemporaryMachineGrant(t, f, types.PrincipalMCPEndpoint)
					setTemporaryDocumentExpiry(t, f, ownerID, wantExpiry)
				}
				_ = ctx
				stored := temporaryDocumentStoredExpiry(t, f, ownerID)
				if strings.Contains(tc.name, "plus08") {
					require.Contains(t, stored, "+08:00", "the persisted timestamp must retain its +08:00 offset")
				} else {
					require.NotContains(t, stored, "+08:00")
				}
				_, err := f.catalog.ResolveAccessGrant(context.Background(), token)
				if tc.live {
					require.NoError(t, err, "future expiry must allow redemption")
				} else {
					require.Error(t, err, "expired UTC or +08 timestamp must deny redemption")
					_, err = f.catalog.CreateAccessGrant(ctx, f.ref, time.Hour)
					require.Error(t, err, "expired owner must not mint a replacement grant")
				}
			})
		}
		t.Run(mode+"/malformed_sqlite_text", func(t *testing.T) {
			f := newGrantAuthorityFixture(t)
			var ctx context.Context
			var token, ownerID string
			switch mode {
			case "web":
				ctx, token, ownerID = issueTemporaryWebGrant(t, f, time.Now().Add(time.Hour))
			case "api":
				ctx, token, ownerID = issueTemporaryAPIGrant(t, f, time.Now().Add(time.Hour))
			case "machine":
				ctx, token, ownerID = issueTemporaryMachineGrant(t, f, types.PrincipalMCPEndpoint)
			}
			_ = ctx
			require.NoError(t, f.db.Exec("UPDATE temporary_documents SET expires_at='not-a-timestamp' WHERE id=?", ownerID).Error)
			_, err := f.catalog.ResolveAccessGrant(context.Background(), token)
			require.Error(t, err, "malformed SQLite timestamp must fail closed")
		})
	}
}

func TestTemporaryDocumentExpiryExactAndUnreachableBoundaries(t *testing.T) {
	f := newGrantAuthorityFixture(t)
	ctx, token, ownerID := issueTemporaryWebGrant(t, f, time.Now().Add(time.Hour))

	// Fixed-offset equality and ordering at the exact SQL predicate boundary.
	const stored = "2030-01-02 11:04:05.000000000+08:00"
	const sameUTC = "2030-01-02 03:04:05.000000000+00:00"
	require.NoError(t, f.db.Model(&types.TemporaryDocument{}).Where("id=?", ownerID).UpdateColumn("expires_at", stored).Error)
	expires := temporaryDocumentStoredExpiry(t, f, ownerID)
	require.Contains(t, expires, "+08:00")
	eval := func(bind string) bool {
		var live bool
		require.NoError(t, f.db.Raw("SELECT EXISTS(SELECT 1 FROM temporary_documents WHERE id=? AND "+
			temporaryDocumentLiveSQL(f.db)+")", ownerID, bind).Scan(&live).Error)
		return live
	}
	require.False(t, eval(sameUTC), "expiration equal to the evaluation instant is expired")
	require.False(t, eval("2030-01-02 03:04:06.000000000+00:00"), "later evaluation instant is expired")
	require.True(t, eval("2030-01-02 03:04:04.000000000+00:00"), "earlier evaluation instant is live")
	// An actual expired fixed-offset persisted row is denied at the entrypoint too.
	require.NoError(t, f.db.Model(&types.TemporaryDocument{}).Where("id=?", ownerID).UpdateColumn("expires_at", "2020-01-02 11:04:05.000000000+08:00").Error)
	_, err := f.catalog.ResolveAccessGrant(context.Background(), token)
	require.Error(t, err)
	require.NoError(t, f.db.Model(&types.TemporaryDocument{}).Where("id=?", ownerID).UpdateColumn("expires_at", "2099-01-02 11:04:05.000000000+08:00").Error)
	_, err = f.catalog.ResolveAccessGrant(context.Background(), token)
	require.NoError(t, err, "future fixed-offset timestamp is live")
	_ = ctx

	// NULL is not persistable under the migrated NOT NULL expires_at column.
	err = f.db.Exec("UPDATE temporary_documents SET expires_at=NULL WHERE id=?", ownerID).Error
	require.Error(t, err, "NULL expires_at is unreachable because the schema requires NOT NULL")
}

func TestTemporaryDocumentExpiryNonSQLitePredicateUnchanged(t *testing.T) {
	sqlDB, _, err := sqlmock.New()
	require.NoError(t, err)
	defer sqlDB.Close()
	db, err := gorm.Open(postgres.New(postgres.Config{Conn: sqlDB}), &gorm.Config{
		DisableAutomaticPing: true,
		Logger:               logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)
	require.Equal(t, "postgres", db.Name())
	require.Equal(t, "expires_at>?", temporaryDocumentLiveSQL(db))
}
