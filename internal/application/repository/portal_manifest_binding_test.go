package repository

import (
	"encoding/json"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// Run the real repository transaction and GORM scan over in-memory database/sql
// rows. PostgreSQL predicate equivalence remains a separate integration gate.
func TestPortalManifestAggregateBinding(t *testing.T) {
	req := manifestTestRequest()
	req.CallerTenantID = 7
	doc, err := json.Marshal(manifestTestDocument())
	require.NoError(t, err)
	const anchor = `{"UserID":"alice","UserActive":true,"TenantID":99,"KBID":"kb","KBType":"document",
 "TenantStatus":"active","PortalStatus":"published","CallerMember":true,
 "Credential":{"ID":1,"OwnerUserID":"alice","ScopeType":"user_mcp","PersonalScopeMode":"dynamic_all",
 "Capabilities":["retrieve","enterprise_retrieve"]}}`
	for _, tc := range []struct {
		name                                    string
		live, invalid, epoch, blocked, readable int64
	}{
		{name: "empty"},
		{name: "nonempty", live: 1, readable: 1},
		{name: "wrong_subject"},
		{name: "other_kb"},
		{name: "invalid_identity", invalid: 1},
		{name: "invalid_epoch", epoch: 1},
		{name: "blocked", blocked: 1},
		{name: "wrong_live", live: 1},
		{name: "wrong_readable", live: 1},
		{name: "scan_error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool, mock, err := sqlmock.New()
			require.NoError(t, err)
			t.Cleanup(func() {
				if err := pool.Close(); err != nil {
					t.Errorf("close manifest pool: %v", err)
				}
				require.NoError(t, mock.ExpectationsWereMet())
			})
			db, err := gorm.Open(postgres.New(postgres.Config{Conn: pool}), &gorm.Config{})
			require.NoError(t, err)
			mock.ExpectQuery("SELECT attname FROM pg_attribute").WithArgs("knowledge_bases").
				WillReturnRows(sqlmock.NewRows([]string{"attname"}).AddRow("id").AddRow("tenant_id").AddRow("type"))
			mock.ExpectQuery("SELECT attname FROM pg_attribute").WithArgs("evaluation_runs").
				WillReturnRows(sqlmock.NewRows([]string{"attname"}).AddRow("tenant_id").AddRow("kb_id"))
			db = types.EnablePrivateKBGuards(types.EnableLegacyReadGuards(db))
			db, err = types.EnableAssetLifecycleGuards(db)
			require.NoError(t, err)
			store, err := NewPortalPublishedManifestRepository(db)
			require.NoError(t, err)
			r := req
			if tc.name == "wrong_subject" {
				r.UserID = "other"
			}
			if tc.name == "other_kb" {
				r.KBID = "other"
			}
			mock.ExpectBegin()
			mock.ExpectQuery("FROM pg_trigger").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(4))
			mock.ExpectQuery("FROM knowledge_bases b JOIN tenants").
				WithArgs(r.CallerTenantID, r.UserID, r.KeyID, r.KBID, r.TenantID).
				WillReturnRows(sqlmock.NewRows([]string{"anchor"}).AddRow([]byte(anchor)))
			if r == req {
				counts := sqlmock.NewRows([]string{
					"live_doc_count", "invalid_identity_count", "missing_or_invalid_epoch_count",
					"blocked_document_count", "readable_doc_count",
				})
				if tc.name == "scan_error" {
					counts.AddRow("invalid", 0, 0, 0, 0)
				} else {
					counts.AddRow(tc.live, tc.invalid, tc.epoch, tc.blocked, tc.readable)
				}
				mock.ExpectQuery("AS live_doc_count").WithArgs(r.TenantID, r.KBID).WillReturnRows(counts)
				if tc.name != "scan_error" {
					mock.ExpectQuery("FROM chunks c LEFT JOIN knowledges").WithArgs(r.KBID, r.TenantID, r.TenantID).
						WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
					if tc.invalid+tc.epoch+tc.blocked == 0 {
						rows := sqlmock.NewRows([]string{"document"})
						if tc.name == "nonempty" || tc.name == "wrong_readable" {
							rows.AddRow(doc)
						}
						mock.ExpectQuery("ORDER BY k.id").WithArgs(r.KBID).WillReturnRows(rows)
					}
				}
			}
			success := tc.name == "empty" || tc.name == "nonempty"
			if success {
				mock.ExpectCommit()
			} else {
				mock.ExpectRollback()
			}
			mock.ExpectClose()
			m, err := store.LoadPortalPublishedManifest(t.Context(), r)
			if success {
				require.NoError(t, err)
				require.True(t, m.ValidFor(r))
				require.Equal(t, tc.live, m.LiveDocCount)
				require.Equal(t, tc.readable, m.ReadableDocCount)
			} else {
				require.Nil(t, m)
				if tc.name == "scan_error" {
					require.ErrorContains(t, err, "Scan error")
				} else {
					require.ErrorIs(t, err, access.ErrForbidden)
				}
			}
		})
	}
}
