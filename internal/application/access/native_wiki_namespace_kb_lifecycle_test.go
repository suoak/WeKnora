package access

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// Resource-protocol UNIT fixture: actual sql.Rows from the instrumented driver,
// official guards bootstrapped on a separate SQLite template. No KB/source
// authorization positive is inferred from this synthetic protocol scaffolding.
// Genuine migration/service/hook positives are in the external integration file.
func k1Core(t *testing.T, control *nativeA0DriverControl, connectors ...driver.Connector) (*nativeWikiNamespaceA0Owner, *nativeA0Pool, *NativeWikiNamespaceA0Call, *gorm.DB) {
	t.Helper()
	template, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "k1-template.db")), &gorm.Config{})
	require.NoError(t, err)
	actual, _ := template.DB()
	t.Cleanup(func() { _ = actual.Close() })
	for _, sql := range []string{"CREATE TABLE knowledge_bases(id TEXT,tenant_id INTEGER,type TEXT,deleted_at DATETIME)", "CREATE TABLE evaluation_runs(tenant_id INTEGER,kb_id TEXT)"} {
		require.NoError(t, template.Exec(sql).Error)
	}
	template = types.EnablePrivateKBGuards(types.EnableLegacyReadGuards(template))
	template, err = types.EnableAssetLifecycleGuards(template)
	require.NoError(t, err)
	template, err = types.EnableEvaluationCorpusGuards(template)
	require.NoError(t, err)
	var connector driver.Connector = nativeA0TestConnector{control}
	if len(connectors) > 0 {
		connector = connectors[0]
	}
	pool := sql.OpenDB(connector)
	pool.SetMaxOpenConns(1)
	root := template.Session(&gorm.Session{NewDB: true, Initialized: true})
	root.Config.ConnPool, root.Statement.ConnPool = pool, pool
	root.Statement.DB = root
	inventory, err := types.CaptureNativeWikiKBGuardInventory(root)
	require.NoError(t, err)
	op, cancel := context.WithTimeout(webUserContext("K1-unit", 1, types.TenantRoleViewer), 3*time.Second)
	op, err = types.EnrollNativeWikiKBContext(op, inventory)
	require.NoError(t, err)
	life, end := context.WithCancel(context.Background())
	s := &nativeA0State{phase: nativeA0Constructing, token: &nativeA0Token{1}, cancel: cancel, lifetime: life, endLifetime: end, ready: make(chan struct{}), release: make(chan struct{}), changed: make(chan struct{}), done: make(chan struct{})}
	s.identity = &nativeA0Identity{s, s.token, 1}
	s.ctx = context.WithValue(op, nativeA0FrameKey{}, s.identity)
	s.initDenials()
	dialect := root.Dialector.(*sqlite.Dialector)
	p := &nativeA0Provenance{identity: s.identity, root: root, rootPool: pool, rootConfig: root.Config, dialect: dialect, driverName: dialect.DriverName, dsn: dialect.DSN, dialectConn: dialect.Conn, kb: &nativeKBProfile{inventory: inventory}}
	hidden := &nativeA0Pool{s, p}
	o := &nativeWikiNamespaceA0Owner{identity: s.identity, state: s, provenance: p, grace: 25 * time.Millisecond}
	go s.ownResources(pool)
	select {
	case <-s.ready:
	case <-time.After(time.Second):
		t.Fatal("unit owned Begin not ready")
	}
	frame := root.Session(&gorm.Session{NewDB: true, Context: s.ctx, Initialized: true})
	frame, err = types.AttachNativeWikiKBFrame(frame, inventory)
	require.NoError(t, err)
	frame.Config.ConnPool, frame.Statement.ConnPool = hidden, hidden
	frame.Statement.DB = frame
	p.frameConfig = frame.Config
	o.frame = frame
	s.mu.Lock()
	s.inventory = true
	s.mu.Unlock()
	require.NoError(t, o.activate())
	c := &NativeWikiNamespaceA0Call{state: s, identity: s.identity, role: NativeWikiNamespaceKBs, kb: &nativeKBCall{id: "kb", current: &nativeKBStep{sequence: 0}}}
	child, stop := context.WithCancel(s.ctx)
	c.cancel = stop
	c.ctx = context.WithValue(child, nativeA0CallKey{}, c)
	s.mu.Lock()
	s.current = c
	s.mu.Unlock()
	hook := frame.Session(&gorm.Session{NewDB: true, Context: c.ctx})
	t.Cleanup(func() {
		for _, block := range []chan struct{}{control.connectBlock, control.beginBlock, control.queryBlock, control.nextBlock, control.completionBlock} {
			if block != nil {
				select {
				case <-block:
				default:
					close(block)
				}
			}
		}
		_ = c.Finish(errors.New("unit cleanup"))
		_ = o.close(false, nil)
		_ = pool.Close()
	})
	return o, hidden, c, hook
}

func k1UnitConsume(t *testing.T, p *nativeA0Pool, c *NativeWikiNamespaceA0Call) {
	t.Helper()
	rows, err := p.QueryContext(c.ctx, "SELECT 1")
	require.NoError(t, err)
	for rows.Next() {
		var n int
		require.NoError(t, rows.Scan(&n))
	}
	require.NoError(t, rows.Close())
	require.NoError(t, rows.Err())
}

func k1UnitHook(t *testing.T, p *nativeA0Pool, c *NativeWikiNamespaceA0Call, hook *gorm.DB) *types.KnowledgeBase {
	t.Helper()
	k1UnitConsume(t, p, c)
	row := &types.KnowledgeBase{ID: "kb"}
	hook.Statement.Dest = row
	hook.Statement.ReflectValue = reflect.ValueOf(row).Elem()
	require.NoError(t, p.NativeWikiNamespaceKBHookEnter(hook, row))
	return row
}

func TestNativeWikiK1FixedGrammarNineCumulativeConsumers(t *testing.T) {
	control := nativeA0Control()
	o, p, c, hook := k1Core(t, control)
	row := k1UnitHook(t, p, c, hook)
	for _, step := range nativeKBGrammar[1:] {
		require.NoError(t, p.NativeWikiNamespaceKBStepBegin(hook, "kb", step))
		k1UnitConsume(t, p, c)
		require.NoError(t, p.NativeWikiNamespaceKBStepEnd(hook, "kb", step, nil))
	}
	require.EqualValues(t, 9, control.queries.Load())
	require.Len(t, c.rows, 9)
	require.Equal(t, 9, c.queries)
	require.NoError(t, p.NativeWikiNamespaceKBHookExit(hook, row, nil))
	require.NoError(t, c.Finish(nil))
	require.NoError(t, o.close(true, nil))
	require.EqualValues(t, 1, control.commits.Load())
}

func TestNativeWikiK1WrongStepBufferAndExtraQueryRefuse(t *testing.T) {
	for _, mode := range []string{"before_hook", "wrong_buffer", "slice_dest", "count_dest", "nonzero_index", "wrong_kb", "wrong_step", "double_query", "extra_tenth", "generation"} {
		t.Run(mode, func(t *testing.T) {
			control := nativeA0Control()
			o, p, c, hook := k1Core(t, control)
			if mode == "before_hook" {
				rows, err := p.QueryContext(c.ctx, "outer")
				require.NoError(t, err)
				require.Error(t, p.NativeWikiNamespaceKBStepBegin(hook, "kb", types.NativeWikiKBPrivateOwner))
				require.Zero(t, control.rowCloses.Load(), "no completion edge may close a live outer consumer")
				require.NoError(t, rows.Close())
			} else if mode == "wrong_buffer" || mode == "slice_dest" || mode == "count_dest" || mode == "nonzero_index" {
				k1UnitConsume(t, p, c)
				row := &types.KnowledgeBase{ID: "kb"}
				hook.Statement.Dest = row
				hook.Statement.ReflectValue = reflect.ValueOf(row).Elem()
				switch mode {
				case "wrong_buffer":
					hook.Statement.Dest = &types.KnowledgeBase{ID: "kb"}
				case "slice_dest":
					rows := []types.KnowledgeBase{*row}
					hook.Statement.Dest = &rows
					hook.Statement.ReflectValue = reflect.ValueOf(rows)
				case "count_dest":
					var count int64
					hook.Statement.Dest = &count
					hook.Statement.ReflectValue = reflect.ValueOf(&count).Elem()
				case "nonzero_index":
					hook.Statement.CurDestIndex = 1
				}
				require.Error(t, p.NativeWikiNamespaceKBHookEnter(hook, row))
			} else {
				row := k1UnitHook(t, p, c, hook)
				switch mode {
				case "wrong_kb":
					require.Error(t, p.NativeWikiNamespaceKBStepBegin(hook, "foreign", types.NativeWikiKBPrivateOwner))
				case "wrong_step":
					require.Error(t, p.NativeWikiNamespaceKBStepBegin(hook, "kb", types.NativeWikiKBEvaluation))
				case "generation":
					bad := *c.identity
					bad.generation = 2
					c.identity = &bad
					require.Error(t, p.NativeWikiNamespaceKBStepBegin(hook, "kb", types.NativeWikiKBPrivateOwner))
				case "double_query":
					require.NoError(t, p.NativeWikiNamespaceKBStepBegin(hook, "kb", types.NativeWikiKBPrivateOwner))
					rows, err := p.QueryContext(c.ctx, "step")
					require.NoError(t, err)
					_, err = p.QueryContext(c.ctx, "nested before step completion")
					require.Error(t, err)
					require.NoError(t, rows.Close())
				case "extra_tenth":
					for _, step := range nativeKBGrammar[1:] {
						require.NoError(t, p.NativeWikiNamespaceKBStepBegin(hook, "kb", step))
						k1UnitConsume(t, p, c)
						require.NoError(t, p.NativeWikiNamespaceKBStepEnd(hook, "kb", step, nil))
					}
					require.NoError(t, p.NativeWikiNamespaceKBHookExit(hook, row, nil))
					rows, err := p.QueryContext(c.ctx, "tenth")
					require.Error(t, err)
					require.Nil(t, rows)
					require.EqualValues(t, 9, control.queries.Load())
				}
			}
			require.Error(t, c.Finish(ErrNativeWikiNamespaceUnsupportedTerminal))
			require.Error(t, o.close(false, nil))
			require.Zero(t, control.commits.Load())
		})
	}
}

func TestNativeWikiK1FailedDriverConsumesBudgetAndCannotAdvance(t *testing.T) {
	control := nativeA0Control()
	o, p, c, hook := k1Core(t, control)
	k1UnitHook(t, p, c, hook)
	require.NoError(t, p.NativeWikiNamespaceKBStepBegin(hook, "kb", types.NativeWikiKBPrivateOwner))
	cause := errors.New("original K1 driver failure")
	control.queryErr = cause
	rows, err := p.QueryContext(c.ctx, "failed step")
	require.Nil(t, rows)
	require.ErrorIs(t, err, cause)
	require.Equal(t, 2, c.queries)
	require.EqualValues(t, 2, control.queries.Load())
	require.ErrorIs(t, p.NativeWikiNamespaceKBStepEnd(hook, "kb", types.NativeWikiKBPrivateOwner, err), cause)
	require.Error(t, p.NativeWikiNamespaceKBStepBegin(hook, "kb", types.NativeWikiKBEvaluation))
	require.ErrorIs(t, c.Finish(err), cause)
	require.ErrorIs(t, o.close(false, nil), cause)
}

func TestNativeWikiK1PausedStepConsumerCloseWaitsForFinish(t *testing.T) {
	control := nativeA0Control()
	o, p, c, hook := k1Core(t, control)
	k1UnitHook(t, p, c, hook)
	require.NoError(t, p.NativeWikiNamespaceKBStepBegin(hook, "kb", types.NativeWikiKBPrivateOwner))
	control.nextBlock = make(chan struct{})
	control.nextEntered = make(chan struct{})
	control.nextOnce = sync.Once{}
	rows, err := p.QueryContext(c.ctx, "paused")
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() {
		for rows.Next() {
			var n int
			_ = rows.Scan(&n)
		}
		done <- c.Finish(rows.Err())
	}()
	<-control.nextEntered
	require.ErrorIs(t, o.close(false, nil), ErrNativeWikiNamespaceReleaseUnconfirmed)
	require.Zero(t, control.rollbacks.Load())
	close(control.nextBlock)
	require.Error(t, <-done)
	select {
	case <-o.state.done:
	case <-time.After(time.Second):
		t.Fatal("step consumer did not release")
	}
	require.EqualValues(t, 1, control.rollbacks.Load())
	require.Zero(t, control.commits.Load())
}
