package access_test

import (
	"context"
	"database/sql"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	fixture "github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

type portalWikiEmployeeCalls struct {
	inner  access.EnterpriseEmployeeVerifier
	calls  atomic.Int32
	onCall func(int32)
}

func (c *portalWikiEmployeeCalls) IsEnterpriseEmployee(ctx context.Context, id string) (bool, error) {
	call := c.calls.Add(1)
	if c.onCall != nil {
		c.onCall(call)
	}
	return c.inner.IsEnterpriseEmployee(ctx, id)
}

func portalWikiOperationFixture(t *testing.T) (*fixture.Fixture, context.Context, []*access.PortalKBTarget, *portalWikiEmployeeCalls) {
	t.Helper()
	f := fixture.New(t)
	resolver := f.Portal(t)
	calls := &portalWikiEmployeeCalls{inner: resolver.Employees}
	resolver.Employees = calls
	ctx := fixture.Key("A", 1, 1, true)
	targets, err := resolver.Resolve(ctx, []string{"public-two", "private-home"})
	require.NoError(t, err)
	require.Len(t, targets, 2, "public and genuine private resolved authority are both exercised")
	if targets[1].Public() {
		targets[0], targets[1] = targets[1], targets[0]
	}
	require.True(t, targets[0].Public())
	require.False(t, targets[1].Public())
	pool, err := f.DB.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	calls.calls.Store(0)
	return f, ctx, targets, calls
}

func TestPortalWikiSnapshotSingleConnectionFreshChecksAndOpaqueBindings(t *testing.T) {
	f, ctx, targets, calls := portalWikiOperationFixture(t)
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	db, err := types.EnableAssetLifecycleGuards(f.DB)
	require.NoError(t, err)
	var retained func(context.Context, *gorm.DB, *access.PortalKBTarget, func(context.Context, *gorm.DB) error) error
	var oldContext, oldRead context.Context
	var oldDB *gorm.DB
	err = access.WithPortalWikiSnapshot(ctx, db, targets, func(scoped context.Context, tx *gorm.DB,
		bind func(context.Context, *gorm.DB, *access.PortalKBTarget, func(context.Context, *gorm.DB) error) error,
	) error {
		retained, oldContext, oldDB = bind, scoped, tx
		// A downstream repository owner must survive target composition; never
		// replace it with a target context constructed before that owner existed.
		return repository.WithWikiInteractiveSnapshot(repository.WithWikiInteractiveRead(scoped), repository.NewWikiPageRepository(tx),
			func(owned context.Context, _ interfaces.WikiPageRepository, current *gorm.DB) error {
				for _, target := range targets {
					d := target.Descriptor()
					var expired context.Context
					var expiredDB *gorm.DB
					if err := bind(owned, current, target, func(bound context.Context, same *gorm.DB) error {
						expired, expiredDB = bound, same
						require.Error(t, target.Revalidate(bound), "direct live revalidation must refuse before original DB I/O")
						_, _, denied := access.BeginPortalWikiRead(bound, d.TenantID, d.ID)
						require.Error(t, denied, "accidental original-DB authority nesting must refuse")
						require.Error(t, access.CheckPortalWikiReadBinding(bound, d.TenantID, d.ID), "preissue alone grants no read phase")
						err := access.WithPortalWikiReadTransaction(bound, same, d.TenantID, d.ID, func(read context.Context, handle *gorm.DB) error {
							oldRead = read
							require.Error(t, target.Revalidate(read), "a derived read phase cannot deadlock by direct revalidation either")
							require.NoError(t, access.CheckPortalWikiReadBinding(read, d.TenantID, d.ID))
							require.Error(t, access.WithPortalWikiReadTransaction(read, handle, d.TenantID, d.ID,
								func(context.Context, *gorm.DB) error { t.Fatal("nested SQLite read interleaving"); return nil }))
							require.EqualValues(t, 2, calls.calls.Load(), "no nested original authority I/O on the held single connection")
							var value int
							return handle.Raw("SELECT 1").Scan(&value).Error
						})
						require.Error(t, access.CheckPortalWikiReadBinding(oldRead, d.TenantID, d.ID),
							"a finished inner phase expires while its outer operation is still active")
						return err
					}); err != nil {
						return err
					}
					require.Error(t, access.WithPortalWikiReadTransaction(expired, expiredDB, d.TenantID, d.ID,
						func(context.Context, *gorm.DB) error {
							t.Fatal("retired binding cannot issue another read phase")
							return nil
						}),
						"outer operation is still live, but the bind lease already expired")
					require.Error(t, bind(expired, expiredDB, target, func(context.Context, *gorm.DB) error {
						t.Fatal("stale bind context cannot refresh its lease")
						return nil
					}))
				}
				return nil // empty Wiki output still completes both targets
			})
	})
	require.NoError(t, err)
	require.EqualValues(t, 4, calls.calls.Load(), "one preissue plus one fresh postrelease check per target")
	require.Error(t, retained(oldContext, oldDB, targets[0], func(context.Context, *gorm.DB) error {
		t.Fatal("expired compositor cannot call user code")
		return nil
	}))
	d := targets[len(targets)-1].Descriptor()
	require.Error(t, access.CheckPortalWikiReadBinding(oldRead, d.TenantID, d.ID))
}

type unsupportedWikiPolicyWrapper struct {
	*repository.EnterpriseAccessRepository
}

func TestPortalWikiSnapshotActualPolicyDBAffinityAndUnsupportedWrappers(t *testing.T) {
	f, ctx, targets, calls := portalWikiOperationFixture(t)
	other := fixture.New(t)
	otherResolver := other.Portal(t)
	control, err := otherResolver.Resolve(ctx, []string{"public-two"})
	require.NoError(t, err)
	require.Len(t, control, 1)
	require.Equal(t, targets[0].Descriptor().ID, control[0].Descriptor().ID)
	require.Equal(t, targets[0].Descriptor().TenantID, control[0].Descriptor().TenantID)
	require.Equal(t, targets[0].DocumentIDs(), control[0].DocumentIDs())
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	require.Error(t, access.WithPortalWikiSnapshot(ctx, other.DB, targets[:1], func(context.Context, *gorm.DB,
		func(context.Context, *gorm.DB, *access.PortalKBTarget, func(context.Context, *gorm.DB) error) error,
	) error {
		t.Fatal("same IDs in unrelated DB cannot authorize its Wiki rows")
		return nil
	}))
	require.Zero(t, calls.calls.Load(), "pool mismatch refuses before original authority I/O")
	for _, mode := range []string{"resolver", "directory", "public", "documents", "grant_reader", "promoted_wrapper"} {
		t.Run(mode, func(t *testing.T) {
			target := targets[0]
			replacement := any(other.Store)
			handle := mode
			if mode == "grant_reader" {
				target = targets[1]
			}
			if mode == "promoted_wrapper" {
				handle = "resolver"
				replacement = &unsupportedWikiPolicyWrapper{EnterpriseAccessRepository: f.Store}
			}
			restore := access.SwapPortalWikiTargetStoreForTest(target, replacement, handle)
			defer restore()
			calls.calls.Store(0)
			require.Error(t, access.WithPortalWikiSnapshot(ctx, f.DB, []*access.PortalKBTarget{target}, func(context.Context, *gorm.DB,
				func(context.Context, *gorm.DB, *access.PortalKBTarget, func(context.Context, *gorm.DB) error) error,
			) error {
				t.Fatal("foreign or unsupported actual policy handle")
				return nil
			}))
			require.Zero(t, calls.calls.Load())
		})
	}
	for _, after := range []bool{false, true} {
		calls.calls.Store(0)
		var restore func()
		err := access.WithPortalWikiSnapshot(ctx, f.DB, targets[:1], func(scoped context.Context, tx *gorm.DB,
			bind func(context.Context, *gorm.DB, *access.PortalKBTarget, func(context.Context, *gorm.DB) error) error,
		) error {
			restore = access.SwapPortalWikiTargetStoreForTest(targets[0], other.Store, "public")
			if after {
				return nil
			} // postrelease must recheck, not use saved store identity
			return bind(scoped, tx, targets[0], func(context.Context, *gorm.DB) error {
				t.Fatal("swapped handle entered reader")
				return nil
			})
		})
		require.NotNil(t, restore)
		restore()
		require.Error(t, err)
		require.EqualValues(t, 1, calls.calls.Load())
	}
}

func TestPortalWikiSnapshotExclusiveConcurrentBindAndReadPhases(t *testing.T) {
	for _, mode := range []string{"bind", "read"} {
		t.Run(mode, func(t *testing.T) {
			f, ctx, targets, _ := portalWikiOperationFixture(t)
			ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			require.NoError(t, access.WithPortalWikiSnapshot(ctx, f.DB, targets[:1], func(scoped context.Context, tx *gorm.DB,
				bind func(context.Context, *gorm.DB, *access.PortalKBTarget, func(context.Context, *gorm.DB) error) error,
			) error {
				target := targets[0]
				d := target.Descriptor()
				entered, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
				block := func(_ context.Context, handle *gorm.DB) error {
					var n int
					if err := handle.Raw("SELECT 1").Scan(&n).Error; err != nil {
						return err
					}
					close(entered)
					select {
					case <-release:
						return nil
					case <-ctx.Done():
						return ctx.Err()
					}
				}
				wait := func() error {
					select {
					case <-entered:
						return nil
					case err := <-done:
						return err
					case <-ctx.Done():
						return ctx.Err()
					}
				}
				if mode == "bind" {
					go func() { done <- bind(scoped, tx, target, block) }()
					if err := wait(); err != nil {
						return err
					}
					err := bind(scoped, tx, target, func(context.Context, *gorm.DB) error {
						t.Error("concurrent direct scoped bind must not interleave")
						return nil
					})
					require.Error(t, err)
					close(release)
					return <-done
				}
				return bind(scoped, tx, target, func(bound context.Context, same *gorm.DB) error {
					go func() { done <- access.WithPortalWikiReadTransaction(bound, same, d.TenantID, d.ID, block) }()
					if err := wait(); err != nil {
						return err
					}
					err := access.WithPortalWikiReadTransaction(bound, same, d.TenantID, d.ID, func(context.Context, *gorm.DB) error {
						t.Error("concurrent read phase must not interleave")
						return nil
					})
					require.Error(t, err)
					close(release)
					return <-done
				})
			}))
		})
	}
}

func TestPortalWikiSnapshotChangedBindingAndForeignPoolRefuse(t *testing.T) {
	for _, mode := range []string{"target_copy", "credential", "raw_credential", "grant", "role", "foreign_pool", "nested_operation"} {
		t.Run(mode, func(t *testing.T) {
			f, ctx, targets, calls := portalWikiOperationFixture(t)
			ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			err := access.WithPortalWikiSnapshot(ctx, f.DB, targets[:1], func(scoped context.Context, tx *gorm.DB,
				bind func(context.Context, *gorm.DB, *access.PortalKBTarget, func(context.Context, *gorm.DB) error) error,
			) error {
				target, current := targets[0], tx
				switch mode {
				case "target_copy":
					copy := *target
					target = &copy
				case "credential":
					scoped = types.WithTenantAPIKeyScope(scoped, types.TenantAPIKeyScope{KeyID: 3, ScopeType: types.APIKeyScopeUserMCP, Capabilities: types.StringArray{"retrieve"}})
				case "raw_credential":
					raw := scoped.Value(types.TenantAPIKeyScopeContextKey).(types.TenantAPIKeyScope)
					raw.Capabilities[0] = "changed-underlying-array"
				case "grant":
					scoped = (&access.KBAccess{
						Caller: types.CallerFromContext(scoped), EffectiveTenantID: 1,
						Permission: types.OrgRoleViewer, KnowledgeBase: &types.KnowledgeBase{ID: "other", TenantID: 1},
					}).WithGrant(scoped)
				case "role":
					scoped = context.WithValue(scoped, types.TenantRoleContextKey, types.TenantRoleAdmin)
				case "foreign_pool":
					current = f.DB // same root DB still is not the held transaction
				case "nested_operation":
					return access.WithPortalWikiSnapshot(scoped, tx, targets[:1], func(context.Context, *gorm.DB,
						func(context.Context, *gorm.DB, *access.PortalKBTarget, func(context.Context, *gorm.DB) error) error,
					) error {
						t.Fatal("nested operation must refuse")
						return nil
					})
				}
				return bind(scoped, current, target, func(context.Context, *gorm.DB) error {
					t.Fatal("changed binding must not call reader")
					return nil
				})
			})
			require.Error(t, err)
			require.EqualValues(t, 1, calls.calls.Load(), "no fresh completion after failed transaction")
		})
	}
}

func TestPortalWikiSnapshotParentTransactionAndCancellationRefuse(t *testing.T) {
	f, ctx, targets, calls := portalWikiOperationFixture(t)
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	parent := f.DB.Begin()
	require.NoError(t, parent.Error)
	defer parent.Rollback()
	require.Error(t, access.WithPortalWikiSnapshot(ctx, parent, targets, func(context.Context, *gorm.DB,
		func(context.Context, *gorm.DB, *access.PortalKBTarget, func(context.Context, *gorm.DB) error) error,
	) error {
		t.Fatal("parent callback")
		return nil
	}))
	require.Zero(t, calls.calls.Load(), "reject parent before original DB I/O could deadlock")
	var n int
	require.NoError(t, parent.Raw("SELECT 1").Scan(&n).Error, "caller still owns a live parent transaction")
	require.NoError(t, parent.Rollback().Error)
	cancelled, stop := context.WithCancel(ctx)
	stop()
	require.ErrorIs(t, access.WithPortalWikiSnapshot(cancelled, f.DB, targets, func(context.Context, *gorm.DB,
		func(context.Context, *gorm.DB, *access.PortalKBTarget, func(context.Context, *gorm.DB) error) error,
	) error {
		t.Fatal("cancelled callback")
		return nil
	}), context.Canceled)
	require.Zero(t, calls.calls.Load())
}

func TestPortalWikiSnapshotWALWithdrawalFreshAfterRelease(t *testing.T) {
	f, ctx, targets, calls := portalWikiOperationFixture(t)
	require.NoError(t, f.DB.Exec("PRAGMA journal_mode=WAL").Error)
	driver, ok := f.DB.Dialector.(*sqlite.Dialector)
	require.True(t, ok)
	writer, err := gorm.Open(sqlite.Open(driver.DSN), &gorm.Config{})
	require.NoError(t, err)
	pool, err := writer.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pool.Close()) })
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	published := false
	err = access.WithPortalWikiSnapshot(ctx, f.DB, targets[:1], func(scoped context.Context, tx *gorm.DB,
		bind func(context.Context, *gorm.DB, *access.PortalKBTarget, func(context.Context, *gorm.DB) error) error,
	) error {
		target := targets[0]
		d := target.Descriptor()
		return bind(scoped, tx, target, func(bound context.Context, tx *gorm.DB) error {
			return access.WithPortalWikiReadTransaction(bound, tx, d.TenantID, d.ID, func(_ context.Context, tx *gorm.DB) error {
				var before, after string
				if err := tx.Raw("SELECT status FROM tenant_portal_configs WHERE tenant_id=?", d.TenantID).Scan(&before).Error; err != nil {
					return err
				}
				require.NoError(t, writer.WithContext(ctx).Exec("UPDATE tenant_portal_configs SET status='archived' WHERE tenant_id=?", d.TenantID).Error)
				if err := tx.Raw("SELECT status FROM tenant_portal_configs WHERE tenant_id=?", d.TenantID).Scan(&after).Error; err != nil {
					return err
				}
				require.Equal(t, "published", before)
				require.Equal(t, before, after, "snapshot does not itself prove fresh external authority")
				return nil
			})
		})
	})
	if err == nil {
		published = true
	}
	require.Error(t, err, "fresh original authority after release must see actual withdrawal")
	require.False(t, published)
	require.EqualValues(t, 2, calls.calls.Load())
}

func TestPortalWikiSnapshotFailurePanicCommitAndEmptyCompletion(t *testing.T) {
	for _, mode := range []string{"read_error", "cancel", "panic", "commit_failure", "fresh_error"} {
		t.Run(mode, func(t *testing.T) {
			f, ctx, targets, calls := portalWikiOperationFixture(t)
			ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			failure := errors.New("synthetic original portal dependency failure")
			late := atomic.Bool{}
			var stale func(context.Context, *gorm.DB, *access.PortalKBTarget, func(context.Context, *gorm.DB) error) error
			var previous context.Context
			var previousDB *gorm.DB
			if mode == "fresh_error" {
				require.NoError(t, f.DB.Callback().Query().Before("gorm:query").Register("test:portal_late_dependency", func(tx *gorm.DB) {
					if late.Load() {
						_ = tx.AddError(failure)
					}
				}))
				require.NoError(t, f.DB.Callback().Row().Before("gorm:row").Register("test:portal_late_row_dependency", func(tx *gorm.DB) {
					if late.Load() {
						_ = tx.AddError(failure)
					}
				}))
			}
			run := func() error {
				return access.WithPortalWikiSnapshot(ctx, f.DB, targets[:1], func(scoped context.Context, tx *gorm.DB,
					bind func(context.Context, *gorm.DB, *access.PortalKBTarget, func(context.Context, *gorm.DB) error) error,
				) error {
					stale, previous, previousDB = bind, scoped, tx
					switch mode {
					case "read_error":
						return failure
					case "cancel":
						cancel()
					case "panic":
						panic(failure)
					case "commit_failure":
						require.NoError(t, tx.Rollback().Error) // fault: outer completion must observe ErrTxDone
					case "fresh_error":
						late.Store(true)
					}
					return nil // zero pages still requires original fresh checks
				})
			}
			if mode == "panic" {
				require.PanicsWithValue(t, failure, func() { _ = run() })
			} else {
				err := run()
				require.Error(t, err)
				if mode == "read_error" || mode == "fresh_error" {
					require.ErrorIs(t, err, failure)
				}
				if mode == "cancel" {
					require.ErrorIs(t, err, context.Canceled)
				}
				if mode == "commit_failure" {
					require.ErrorIs(t, err, sql.ErrTxDone)
				}
			}
			require.NotNil(t, stale)
			require.Error(t, stale(previous, previousDB, targets[0], func(context.Context, *gorm.DB) error {
				t.Fatal("failed or panicking operation cannot retain a binding")
				return nil
			}))
			if mode == "fresh_error" {
				require.EqualValues(t, 2, calls.calls.Load())
			} else {
				require.EqualValues(t, 1, calls.calls.Load())
			}
		})
	}
}

func TestPortalWikiSnapshotMutableResolvedGrantRefuses(t *testing.T) {
	for _, mode := range []string{"descriptor", "grant_pointer", "grant_documents", "grant_snapshot", "resolver_disabled", "identity_budget"} {
		t.Run(mode, func(t *testing.T) {
			f, ctx, targets, calls := portalWikiOperationFixture(t)
			ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			err := access.WithPortalWikiSnapshot(ctx, f.DB, targets[:1], func(scoped context.Context, tx *gorm.DB,
				bind func(context.Context, *gorm.DB, *access.PortalKBTarget, func(context.Context, *gorm.DB) error) error,
			) error {
				restore := access.FaultPortalWikiTargetForTest(targets[0], mode)
				defer restore()
				return bind(scoped, tx, targets[0], func(context.Context, *gorm.DB) error {
					t.Fatal("changed opaque target or grant cannot enter read callback")
					return nil
				})
			})
			require.Error(t, err)
			require.EqualValues(t, 1, calls.calls.Load())
		})
	}
}

func TestPortalWikiReadTransactionOutsideOwnerRetainsOriginalChecks(t *testing.T) {
	f, ctx, targets, calls := portalWikiOperationFixture(t)
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	d := targets[0].Descriptor()
	bound, err := access.PortalWikiContext(ctx, targets[0])
	require.NoError(t, err)
	calls.calls.Store(0)
	require.NoError(t, access.WithPortalWikiReadTransaction(bound, f.DB, d.TenantID, d.ID, func(read context.Context, tx *gorm.DB) error {
		require.NoError(t, access.CheckPortalWikiReadBinding(read, d.TenantID, d.ID))
		require.EqualValues(t, 1, calls.calls.Load())
		var n int
		return tx.Raw("SELECT 1").Scan(&n).Error
	}))
	require.EqualValues(t, 2, calls.calls.Load())
	failure := errors.New("synthetic existing DB error")
	failed := f.DB.Session(&gorm.Session{})
	_ = failed.AddError(failure)
	require.ErrorIs(t, access.WithPortalWikiReadTransaction(bound, failed, d.TenantID, d.ID,
		func(context.Context, *gorm.DB) error { t.Fatal("failed DB callback"); return nil }), failure)
}

func TestPortalWikiSnapshotFreshCallbackMutationDiscardsWholeBuffer(t *testing.T) {
	for _, mode := range []string{"raw_credential", "target_documents", "opaque_store"} {
		t.Run(mode, func(t *testing.T) {
			f, ctx, targets, calls := portalWikiOperationFixture(t)
			ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			target := targets[0]
			var restore func()
			var armed atomic.Bool
			var mutated atomic.Bool
			replacement := repository.NewEnterpriseAccessRepository(f.DB) // SAME root and valid policy data; different opaque handle
			if mode == "opaque_store" {
				require.NoError(t, f.DB.Callback().Query().Before("gorm:query").Register("test:portal_final_store_callback", func(*gorm.DB) {
					if armed.CompareAndSwap(true, false) {
						restore = access.SwapPortalWikiTargetStoreForTest(target, replacement, "public")
						mutated.Store(true)
					}
				}))
			}
			calls.onCall = func(call int32) {
				if call != 2 {
					return
				}
				switch mode {
				case "raw_credential":
					raw := ctx.Value(types.TenantAPIKeyScopeContextKey).(types.TenantAPIKeyScope)
					require.GreaterOrEqual(t, len(raw.Capabilities), 2)
					previous := append(types.StringArray(nil), raw.Capabilities...)
					// Preserve effective capabilities so the real live authority
					// callback can still succeed; immutable raw identity must not.
					raw.Capabilities[0], raw.Capabilities[1] = raw.Capabilities[1], raw.Capabilities[0]
					restore = func() { copy(raw.Capabilities, previous) }
					mutated.Store(true)
				case "target_documents":
					restore = access.FaultPortalWikiTargetForTest(target, "grant_documents")
					mutated.Store(true)
				case "opaque_store":
					armed.Store(true)
				}
			}
			// Independent control: the ACTUAL Revalidate callback returns nil
			// when mutation happens after its entry checks. A rejection below
			// must therefore come from the new post-callback identity fences.
			calls.calls.Store(1)
			require.NoError(t, target.Revalidate(ctx))
			require.True(t, mutated.Load())
			require.NotNil(t, restore)
			restore()
			restore = nil
			mutated.Store(false)
			calls.calls.Store(0)
			published := false
			err := access.WithPortalWikiSnapshot(ctx, f.DB, targets[:1], func(context.Context, *gorm.DB,
				func(context.Context, *gorm.DB, *access.PortalKBTarget, func(context.Context, *gorm.DB) error) error,
			) error {
				return nil
			}) // empty page output is still fenced
			if err == nil {
				published = true
			}
			require.True(t, mutated.Load())
			require.NotNil(t, restore)
			restore()
			require.Error(t, err)
			require.False(t, published)
			require.EqualValues(t, 2, calls.calls.Load(), "no additional original-DB Revalidate call")
		})
	}
}

func TestPortalWikiSnapshotLaterFreshCallbackCannotChangeEarlierTarget(t *testing.T) {
	f, ctx, targets, calls := portalWikiOperationFixture(t)
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var restore func()
	calls.onCall = func(call int32) {
		if call == 4 {
			restore = access.FaultPortalWikiTargetForTest(targets[0], "grant_documents")
		}
	}
	// Control the exact counterexample: the later private target's actual
	// Revalidate succeeds while mutating the already-checked public target.
	calls.calls.Store(3)
	require.NoError(t, targets[1].Revalidate(ctx))
	require.NotNil(t, restore)
	restore()
	restore = nil
	calls.calls.Store(0)
	err := access.WithPortalWikiSnapshot(ctx, f.DB, targets, func(context.Context, *gorm.DB,
		func(context.Context, *gorm.DB, *access.PortalKBTarget, func(context.Context, *gorm.DB) error) error,
	) error {
		return nil
	})
	require.NotNil(t, restore)
	restore()
	require.Error(t, err, "final ALL-target pass catches mutation after the earlier target's own post-check")
	require.EqualValues(t, 4, calls.calls.Load(), "each unchanged target still ran exactly one live completion")
}
