package access_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/application/service"
	"github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// Actual SQLite connector/Rows delegation, with observation only. No successful
// callback, fabricated proof, manual hook or consumer-completion entry exists.
type (
	nBoundaryAudit struct {
		acquisition       k1AcquisitionCounts
		queries, handoffs atomic.Int32
	}
	nBoundaryConnector struct {
		k1CountingConnector
		audit *nBoundaryAudit
	}
)

func (c nBoundaryConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.k1CountingConnector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &nBoundaryConn{conn, c.audit}, nil
}

type nBoundaryConn struct {
	driver.Conn
	audit *nBoundaryAudit
}

func (c *nBoundaryConn) BeginTx(ctx context.Context, o driver.TxOptions) (driver.Tx, error) {
	return c.Conn.(driver.ConnBeginTx).BeginTx(ctx, o)
}

func (c *nBoundaryConn) ExecContext(ctx context.Context, q string, a []driver.NamedValue) (driver.Result, error) {
	return c.Conn.(driver.ExecerContext).ExecContext(ctx, q, a)
}

func (c *nBoundaryConn) QueryContext(ctx context.Context, q string, a []driver.NamedValue) (driver.Rows, error) {
	c.audit.queries.Add(1)
	if strings.HasPrefix(strings.TrimSpace(q), "SELECT k.metadata,k.file_hash,a.id AS attempt_id") {
		c.audit.handoffs.Add(1)
	}
	return c.Conn.(driver.QueryerContext).QueryContext(ctx, q, a)
}

type nBoundaryFixture struct {
	real  *n1RealFixture
	audit *nBoundaryAudit
	pool  *sql.DB
}

func newNBoundaryFixture(t *testing.T) *nBoundaryFixture {
	t.Helper()
	base := documentaccess.NewFromMigratedTemplate(t)
	audit := &nBoundaryAudit{}
	pool := sql.OpenDB(nBoundaryConnector{k1CountingConnector{base.DB.Dialector.(*sqlite.Dialector).DSN, &audit.acquisition}, audit})
	pool.SetMaxOpenConns(1)
	pool.SetMaxIdleConns(1)
	t.Cleanup(func() { _ = pool.Close() })
	root := base.DB.Session(&gorm.Session{NewDB: true, Initialized: true})
	root.Config.ConnPool = pool
	root.Statement.ConnPool = pool
	root.Statement.DB = root
	real := n1RealOnDB(t, false, root)
	require.NoError(t, real.db.Exec("INSERT INTO tenant_members(user_id,tenant_id,role,status) VALUES('B',1,'viewer','active')").Error)
	require.NoError(t, real.db.Exec("INSERT INTO knowledge_bases(id,name,tenant_id,embedding_model_id,summary_model_id,type) VALUES('n-boundary-kb','cross-workspace',1,'synthetic','synthetic','document')").Error)
	for _, row := range []struct {
		id, kb, channel string
		tenant          uint64
	}{
		{"n-boundary-healthy", "n-boundary-kb", "web", 1}, {"n-boundary-personal", "n-boundary-kb", "feishu_personal", 1}, {"n-boundary-same-personal", "public-kb", "feishu_personal", 99},
	} {
		require.NoError(t, real.db.Exec("INSERT INTO knowledges(id,tenant_id,knowledge_base_id,type,title,source,file_name,parse_status,enable_status,channel) VALUES(?,?,?,'file','synthetic boundary','synthetic-local',?,'completed','enabled',?)", row.id, row.tenant, row.kb, row.id+".txt", row.channel).Error)
	}
	return &nBoundaryFixture{real, audit, pool}
}

func (f *nBoundaryFixture) request(t *testing.T, cross, local bool) (context.Context, string, string, string) {
	t.Helper()
	tenant := uint64(99)
	kb, healthy, personal := "public-kb", "public-doc", "n-boundary-same-personal"
	if cross {
		tenant = 1
		kb = "n-boundary-kb"
		healthy = "n-boundary-healthy"
		personal = "n-boundary-personal"
	}
	// Fresh authenticated fixture request; no supplied/issued scope is stripped.
	ctx := types.WithLegacyReadScope(context.WithValue(documentaccess.Web("B", 99), types.UserIDContextKey, "B"))
	ctx = types.WithExecutionTenant(ctx, tenant)
	if local {
		ctx = types.WithLocalSourceContentRead(ctx)
	}
	users := service.NewUserService(nil, repository.NewUserRepository(f.real.db), nil, nil, nil, nil)
	members := service.NewTenantMemberService(repository.NewTenantMemberRepository(f.real.db), nil, nil, nil)
	tenants := service.NewTenantService(repository.NewTenantRepository(f.real.db), nil)
	resolver := access.NewWebWorkspaceAccessResolver(users, members, tenants)
	workspaces, err := resolver.Resolve(ctx, &types.KnowledgeScope{Mode: types.KnowledgeScopeModeSelected, TenantIDs: []uint64{tenant}, KnowledgeBaseIDs: []string{kb}})
	require.NoError(t, err)
	ctx, err = workspaces.Context(ctx)
	require.NoError(t, err)
	loaded, err := f.real.kbs.GetKnowledgeBaseByIDOnly(ctx, kb)
	require.NoError(t, err)
	scope, err := access.NewWebKnowledgeReadScope(ctx, workspaces, []*types.KnowledgeBase{loaded}, f.real.kbs, nil, f.real.documents)
	require.NoError(t, err)
	ctx, err = scope.Context(ctx)
	require.NoError(t, err)
	execution, ok := types.TenantIDFromContext(ctx)
	require.True(t, ok)
	require.Equal(t, tenant, execution)
	require.EqualValues(t, 99, types.CallerFromContext(ctx).TenantID)
	return ctx, kb, healthy, personal
}

func TestNativeWikiN1BoundaryPersonalPreflightAndOrdinaryHandoff(t *testing.T) {
	for _, cross := range []bool{true, false} {
		name := "same_tenant"
		if cross {
			name = "cross_workspace"
		}
		t.Run(name, func(t *testing.T) {
			f := newNBoundaryFixture(t)
			ctx, kb, _, personal := f.request(t, cross, false)
			f.audit.handoffs.Store(0)
			handed, err := types.VerifiedSourceHandoff(f.real.db.WithContext(ctx), personal, kb)
			require.NoError(t, err)
			require.False(t, handed)
			expected := int32(1)
			if cross {
				expected = 0
			}
			require.Equal(t, expected, f.audit.handoffs.Load(), "ordinary real helper SQL, not an admitted N handoff business")
			before := f.audit.handoffs.Load()
			row, err := f.real.documents.GetKnowledgeByIDOnly(ctx, personal)
			require.Nil(t, row)
			require.ErrorIs(t, err, types.ErrLegacySourceRestricted)
			require.NotErrorIs(t, err, access.ErrForbidden)
			require.Equal(t, expected, f.audit.handoffs.Load()-before)
			f.audit.acquisition.begins.Store(0)
			f.audit.acquisition.commits.Store(0)
			f.audit.acquisition.rollbacks.Store(0)
			before = f.audit.handoffs.Load()
			h, err := access.NewNativeWikiN1ForTest(f.real.db, ctx, kb, []string{personal})
			require.ErrorIs(t, err, types.ErrLegacySourceRestricted)
			require.NotNil(t, h)
			require.False(t, h.BoundaryHasOwnerForTest())
			require.Nil(t, h.Frame())
			require.Zero(t, f.audit.acquisition.begins.Load())
			require.Zero(t, f.audit.acquisition.commits.Load())
			require.Zero(t, f.audit.acquisition.rollbacks.Load())
			require.Zero(t, f.pool.Stats().InUse)
			require.Zero(t, h.OriginalObservedCount())
			require.Equal(t, expected, f.audit.handoffs.Load()-before)
		})
	}
}

func TestNativeWikiN1BoundaryHealthyAndRetainedLocalControls(t *testing.T) {
	for _, local := range []bool{false, true} {
		name := "healthy_nonlocal"
		if local {
			name = "existing_local_personal_policy"
		}
		t.Run(name, func(t *testing.T) {
			f := newNBoundaryFixture(t)
			ctx, kb, healthy, personal := f.request(t, true, local)
			id := healthy
			if local {
				id = personal
			}
			f.audit.handoffs.Store(0)
			h, err := access.NewNativeWikiN1ForTest(f.real.db, ctx, kb, []string{id})
			require.NoError(t, err)
			t.Cleanup(func() { _ = h.Abort(nil) })
			require.True(t, h.BoundaryHasOwnerForTest())
			require.NotNil(t, h.Frame())
			before := f.audit.queries.Load()
			row, err := h.Documents().GetKnowledgeByIDOnly(h.Context(), id)
			require.NoError(t, err)
			require.NotNil(t, row)
			require.EqualValues(t, 6, f.audit.queries.Load()-before)
			require.NoError(t, h.Check())
			require.NoError(t, h.Complete())
			require.Zero(t, f.audit.handoffs.Load(), "local policy bypasses handoff; this is not a handoff proof")
		})
	}
}

func TestNativeWikiN1BoundaryMaterialDriftPrecedesSourceBusiness(t *testing.T) {
	for _, kind := range []string{"file_hash", "channel"} {
		t.Run(kind, func(t *testing.T) {
			f := newNBoundaryFixture(t)
			require.NoError(t, f.real.db.Exec("PRAGMA journal_mode=WAL").Error)
			writer, err := gorm.Open(sqlite.Open(f.real.db.Dialector.(*sqlite.Dialector).DSN), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
			require.NoError(t, err)
			writerPool, err := writer.DB()
			require.NoError(t, err)
			writerPool.SetMaxOpenConns(1)
			t.Cleanup(func() { _ = writerPool.Close() })
			ctx, kb, healthy, _ := f.request(t, true, false)
			h, err := access.NewNativeWikiN1ForTest(f.real.db, ctx, kb, []string{healthy})
			require.NoError(t, err)
			t.Cleanup(func() { _ = h.Abort(nil) })
			if kind == "channel" {
				require.NoError(t, writer.Exec("UPDATE knowledges SET channel='feishu_personal' WHERE id=?", healthy).Error)
			} else {
				require.NoError(t, writer.Exec("UPDATE knowledges SET file_hash='changed-material' WHERE id=?", healthy).Error)
			}
			before := f.audit.queries.Load()
			f.audit.handoffs.Store(0)
			row, err := h.Documents().GetKnowledgeByIDOnly(h.Context(), healthy)
			require.Nil(t, row)
			require.ErrorIs(t, err, access.ErrForbidden)
			require.NotErrorIs(t, err, types.ErrLegacySourceRestricted)
			require.EqualValues(t, 1, f.audit.queries.Load()-before, "outer row only; no nested source-business SQL")
			require.Zero(t, f.audit.handoffs.Load())
			require.Error(t, h.Complete())
			require.Zero(t, f.audit.acquisition.commits.Load())
		})
	}
}

// Real issued/current-call entry evidence, deliberately outside legal handoff
// grammar. It is NOT a full personal-source facade path or successful proof.
func TestNativeWikiN1BoundaryDirectHandoffRejectsUnsupportedGrammar(t *testing.T) {
	for _, mode := range []string{"before_hook_parent", "foreign_id", "foreign_kb", "wrong_role"} {
		t.Run(mode, func(t *testing.T) {
			f := newNBoundaryFixture(t)
			ctx, kb, healthy, personal := f.request(t, true, false)
			h, err := access.NewNativeWikiN1ForTest(f.real.db, ctx, kb, []string{healthy})
			require.NoError(t, err)
			t.Cleanup(func() { _ = h.Abort(nil) })
			var fired atomic.Bool
			var atAttempt atomic.Int32
			table := "knowledges"
			if mode == "wrong_role" {
				table = "users"
			}
			require.NoError(t, f.real.db.Callback().Query().Before("gorm:query").Register("test:n_boundary_illegal_handoff", func(tx *gorm.DB) {
				if tx.Statement.Schema == nil || tx.Statement.Schema.Table != table || !fired.CompareAndSwap(false, true) {
					return
				}
				protocol, err := h.CheckProtocolForTest(tx)
				require.NoError(t, err)
				require.Equal(t, types.NativeWikiNamespaceProtocolN, protocol)
				id, target := healthy, kb
				switch mode {
				case "foreign_id":
					id = personal
				case "foreign_kb":
					target = "not-the-current-kb"
				case "wrong_role":
					id = "B"
				}
				before := f.audit.queries.Load()
				atAttempt.Store(before)
				handed, err := types.VerifiedSourceHandoff(tx, id, target)
				require.False(t, handed)
				require.ErrorIs(t, err, access.ErrForbidden)
				require.Equal(t, before, f.audit.queries.Load())
				require.Zero(t, f.audit.handoffs.Load())
				_ = tx.AddError(err)
			}))
			before := f.audit.queries.Load()
			f.audit.handoffs.Store(0)
			if mode == "wrong_role" {
				err = h.Check()
			} else {
				row, readErr := h.Documents().GetKnowledgeByIDOnly(h.Context(), healthy)
				require.Nil(t, row)
				err = readErr
			}
			require.ErrorIs(t, err, access.ErrForbidden)
			require.True(t, fired.Load())
			if mode == "wrong_role" {
				// CheckKnowledgeBase loads the unmanaged KB (seven native SQL
				// consumers) before workspace Revalidate reaches its user call.
				require.EqualValues(t, 7, atAttempt.Load()-before)
			} else {
				require.Equal(t, before, atAttempt.Load())
			}
			require.Equal(t, atAttempt.Load(), f.audit.queries.Load(), "no I/O after the unsupported entry")
			require.Error(t, h.Complete())
			require.Zero(t, f.audit.acquisition.commits.Load())
		})
	}
}
