//go:build portal_tx_final_probe && sqlite_fts5 && knowhub_tx_final_postgres

package service

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	fileadapter "github.com/Tencent/WeKnora/internal/application/service/file"
	projectdb "github.com/Tencent/WeKnora/internal/database"
	fixture "github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// SOURCE ONLY pending reviewed disposable-runner execution. This never accepts
// an arbitrary DSN, production host, password, existing business DB or fixture.
func txFinalPostgresFixture(t *testing.T) (*gorm.DB, *PortalTxFinalProbe, context.Context) {
	t.Helper()
	if os.Getenv("KNOWHUB_TX_FINAL_DISPOSABLE_FIXTURE") != "synthetic-disposable-only" {
		t.Skip("requires explicitly provisioned disposable Unix-socket PostgreSQL")
	}
	const socket = "/work/pgsocket"
	adminDSN := "host=" + socket + " user=postgres dbname=postgres sslmode=disable"
	admin, err := gorm.Open(postgres.Open(adminDSN), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	adminPool, err := admin.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, adminPool.Close()) })
	name := "knowhub_tx_final_" + uuid.NewString()[:8]
	require.NoError(t, admin.Exec("CREATE DATABASE "+name).Error)
	t.Cleanup(func() { require.NoError(t, admin.Exec("DROP DATABASE "+name).Error) })
	cwd, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(filepath.Clean(filepath.Join(cwd, "../../.."))))
	migrationErr := projectdb.RunMigrationsWithOptions("postgresql://postgres@/"+name+
		"?host="+url.QueryEscape(socket)+"&sslmode=disable", projectdb.MigrationOptions{})
	require.NoError(t, os.Chdir(cwd))
	require.NoError(t, migrationErr)
	db, err := gorm.Open(postgres.Open("host="+socket+" user=postgres dbname="+name+" sslmode=disable"),
		&gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(5)
	t.Cleanup(func() { require.NoError(t, pool.Close()) })
	f := fixture.Seed(t, db)
	f.PreparePublished(t)
	db = types.EnablePrivateKBGuards(types.EnableLegacyReadGuards(db))
	// Build actual application collaborators without starting OAuth/workers.
	seed := &PortalMCPKnowledge{personalRecovery: &PersonalRecovery{
		service: &FeishuPersonalService{knowledge: &knowledgeService{
			fileSvc: fileadapter.NewLocalFileService(t.TempDir(), ""),
		}}, store: &personalManifestStore{root: t.TempDir()},
	}}
	assembly := &PortalTxFinalProbe{db: db, source: seed}
	control, err := assembly.composeAuthority(db)
	require.NoError(t, err)
	probe, err := NewPortalTxFinalProbe(db, control.portal)
	require.NoError(t, err)
	ctx := context.WithValue(fixture.Key("A", 1, 1, true), types.UserIDContextKey, "A")
	return db, probe, ctx
}

func txFinalAdmitted(t *testing.T, probe *PortalTxFinalProbe, ctx context.Context, kb string) []*access.PortalKBTarget {
	t.Helper()
	targets, err := probe.source.Resolve(ctx, []string{kb})
	require.NoError(t, err)
	require.Len(t, targets, 1)
	require.NoError(t, validatePortalTargets(ctx, targets))
	return targets
}

func TestPortalTxFinalPostgresOriginalGDenialsAfterFactoryAndFirstFresh(t *testing.T) {
	mutations := map[string]string{
		"key-revoke":      "UPDATE tenant_api_keys SET revoked_at=CURRENT_TIMESTAMP WHERE id=1",
		"account-disable": "UPDATE users SET is_active=false WHERE id='A'",
		"portal-withdraw": "UPDATE tenant_portal_configs SET status='draft' WHERE tenant_id=99",
		"source-version":  "UPDATE knowledges SET title=title||'changed' WHERE id='public-doc'",
		"document-policy": "INSERT INTO knowledge_access_policies(knowledge_id,policy,content_class,state," +
			"source_acl_state,resource_version,revision,proposed_by,updated_by) " +
			"VALUES('public-doc','mcp_blocked','ordinary','revoked','local'," +
			"'synthetic',1,'owner','reviewer')",
	}
	for _, dynamic := range []bool{false, true} {
		for name, mutation := range mutations {
			timings := []string{"after-factory", "after-first-fresh-before-late", "later-consumer"}
			for _, timing := range timings {
				t.Run(fmt.Sprintf("dynamic=%t/%s/%s", dynamic, name, timing), func(t *testing.T) {
					db, probe, ctx := txFinalPostgresFixture(t)
					if dynamic {
						q := "UPDATE tenant_api_keys SET personal_scope_mode='dynamic_all' " +
							"WHERE id=1"
						require.NoError(t, db.Exec(q).Error)
					}
					admitted := txFinalAdmitted(t, probe, ctx, "public-kb")
					if timing != "after-factory" {
						require.NoError(t, probe.Verify(ctx, admitted))
					}
					// Mutation commits on the root pool after factory/first invocation.
					require.NoError(t, db.Exec(mutation).Error)
					control := validatePortalTargets(
						access.WithoutPortalSnapshotReads(ctx), admitted,
					)
					candidate := probe.Verify(ctx, admitted)
					require.Error(t, control, "unchanged original predicate must reject")
					require.Error(t, candidate, "retain G's strong denial assertion")
				})
			}
		}
	}
}

func TestPortalTxFinalPostgresSingleRRIsNotFreshLoopEquivalent(t *testing.T) {
	mutations := map[string]string{
		"account-disable":   "UPDATE users SET is_active=false WHERE id='A'",
		"key-revoke":        "UPDATE tenant_api_keys SET revoked_at=CURRENT_TIMESTAMP WHERE id=1",
		"portal-withdraw":   "UPDATE tenant_portal_configs SET status='draft' WHERE tenant_id=99",
		"source-version":    "UPDATE knowledges SET title=title||'changed' WHERE id='public-doc'",
		"membership-revoke": "UPDATE tenant_members SET status='suspended' WHERE user_id='A' AND tenant_id=1",
	}
	for name, mutation := range mutations {
		t.Run(name, func(t *testing.T) {
			db, probe, ctx := txFinalPostgresFixture(t)
			admitted := txFinalAdmitted(t, probe, ctx, "public-kb")
			var injected atomic.Bool
			var rrWasSuccessful atomic.Bool
			// The callback runs AFTER the first actual snapshot-taking SELECT.
			// The writer commits on a separate root-pool connection, never tx.
			callback := func(q *gorm.DB) {
				_, owned := q.Statement.ConnPool.(gorm.TxCommitter)
				if !owned || !injected.CompareAndSwap(false, true) {
					return
				}
				require.NoError(t, db.Exec(mutation).Error)
			}
			registration := db.Callback().Query().After("gorm:query")
			require.NoError(t, registration.Register("tx_final_interleave", callback))
			defer func() { require.NoError(t, db.Callback().Query().Remove("tx_final_interleave")) }()
			// Intentionally characterize the unsafe foundation in isolation. A
			// nil RR result may coexist with an original fresh DENY: no optimizer
			// equivalence/performance qualification can be inferred from this test.
			rr := probe.verifyRR(ctx, admitted)
			rrWasSuccessful.Store(rr == nil)
			require.True(t, injected.Load())
			control := validatePortalTargets(
				access.WithoutPortalSnapshotReads(ctx), admitted,
			)
			require.Error(t, control)
			t.Logf("single_rr_allow=%t original_fresh_denied=%t", rrWasSuccessful.Load(), control != nil)
			require.Error(t, probe.Verify(ctx, admitted), "mandatory original late fence must still reject")
		})
	}
}

func TestPortalTxFinalPostgresPrivateScopeOwnerAndMemberDenials(t *testing.T) {
	mutations := map[string]string{
		"scope-shrink": "UPDATE api_key_tenant_scopes SET kb_scope_mode='selected' " +
			"WHERE api_key_id=1 AND tenant_id=1",
		"membership-revoke": "UPDATE tenant_members SET status='suspended' WHERE user_id='A' AND tenant_id=1",
		"private-owner":     "INSERT INTO feishu_private_kbs(kb_id,owner_id) VALUES('private-home','B')",
	}
	for name, mutation := range mutations {
		t.Run(name, func(t *testing.T) {
			db, probe, ctx := txFinalPostgresFixture(t)
			admitted := txFinalAdmitted(t, probe, ctx, "private-home")
			require.NoError(t, probe.Verify(ctx, admitted))
			require.NoError(t, db.Exec(mutation).Error)
			require.Error(t, validatePortalTargets(access.WithoutPortalSnapshotReads(ctx), admitted))
			require.Error(t, probe.Verify(ctx, admitted))
		})
	}
}

func TestPortalTxFinalPostgresMandatoryLateFenceAfterRRFirstSelect(t *testing.T) {
	db, probe, ctx := txFinalPostgresFixture(t)
	admitted := txFinalAdmitted(t, probe, ctx, "public-kb")
	var injected, freshOutsideRR atomic.Bool
	require.NoError(t, db.Callback().Query().After("gorm:query").Register("tx_final_fence", func(q *gorm.DB) {
		_, owned := q.Statement.ConnPool.(gorm.TxCommitter)
		if owned && injected.CompareAndSwap(false, true) {
			require.NoError(t, db.Exec("UPDATE users SET is_active=false WHERE id='A'").Error)
		} else if !owned && injected.Load() {
			freshOutsideRR.Store(true)
		}
	}))
	defer func() { require.NoError(t, db.Callback().Query().Remove("tx_final_fence")) }()
	require.Error(t, probe.Verify(ctx, admitted))
	require.True(t, injected.Load())
	require.True(t, freshOutsideRR.Load(), "the original uncached late fence must actually execute outside RR")
}

func TestPortalTxFinalPostgresCurrentShareAndOrganizationRevocation(t *testing.T) {
	for _, mutation := range []string{
		"UPDATE kb_shares SET deleted_at=CURRENT_TIMESTAMP WHERE id='synthetic-share'",
		"DELETE FROM organization_tenant_members WHERE organization_id='synthetic-org' AND tenant_id=99",
	} {
		t.Run(fmt.Sprintf("mutation-%d", len(mutation)), func(t *testing.T) {
			db, probe, _ := txFinalPostgresFixture(t)
			require.NoError(t, db.Create(&types.Organization{ID: "synthetic-org", Name: "synthetic",
				OwnerID: "owner", OwnerTenantID: 1, InviteCode: "synthetic-only"}).Error)
			for _, tenant := range []uint64{1, 99} {
				require.NoError(t, db.Create(&types.OrganizationTenantMember{ID: uuid.NewString(),
					OrganizationID: "synthetic-org", TenantID: tenant,
					Role: types.OrgRoleViewer}).Error)
			}
			require.NoError(t, db.Create(&types.KnowledgeBaseShare{
				ID: "synthetic-share", KnowledgeBaseID: "private-home",
				OrganizationID: "synthetic-org", SharedByUserID: "owner", SourceTenantID: 1,
				Permission: types.OrgRoleViewer}).Error)
			ctx := context.WithValue(fixture.Key("D", 99, 4, false), types.UserIDContextKey, "D")
			admitted := txFinalAdmitted(t, probe, ctx, "private-home")
			require.NoError(t, probe.Verify(ctx, admitted))
			require.NoError(t, db.Exec(mutation).Error)
			require.Error(t, validatePortalTargets(access.WithoutPortalSnapshotReads(ctx), admitted))
			require.Error(t, probe.Verify(ctx, admitted))
		})
	}
}
