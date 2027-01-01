package feishusafety

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

// Never inherit a shared Redis address. fixture owns a miniredis by default;
// FEISHU_SAFETY_REDIS_EXECUTABLE selects its private-socket real Redis process.
// Production acceptance must run this same matrix against the owned real server.
func managedMarkerFixture(t *testing.T) (*Guard, *redis.Client) {
	t.Helper()
	t.Setenv("FEISHU_SAFETY_REDIS_ADDR", "")
	t.Setenv("FEISHU_APPROVED_SYNC_LANE_ENABLED", "1")
	return fixture(t, Config{})
}

func seedManagedMarkerHistory(t *testing.T, g *Guard, r *redis.Client, marker string) string {
	t.Helper()
	ctx := context.Background()
	if marker != "" {
		require.NoError(t, r.Set(ctx, g.key("trip"), marker, 0).Err())
	}
	// Retained historical bytes are sentinels, not a fabricated executable epoch.
	require.NoError(t, r.Set(ctx, g.key("system_service"), "retained-epoch-bytes", 0).Err())
	require.NoError(t, r.HSet(ctx, g.key("inflight"), "prior", "retained-charge").Err())
	require.NoError(t, r.XAdd(ctx, &redis.XAddArgs{
		Stream: g.key("system_journal"), Values: map[string]any{"event": "retained_incident"},
	}).Err())
	id, err := r.XAdd(ctx, &redis.XAddArgs{
		Stream: g.key("audit"), ID: "1-0",
		Values: map[string]any{"event": "trip", "reason": "original_historical_incident"},
	}).Result()
	require.NoError(t, err)
	return id
}

func requireManagedMarkerHistory(t *testing.T, g *Guard, r *redis.Client, original string) {
	t.Helper()
	ctx := context.Background()
	rows, err := r.XRange(ctx, g.key("audit"), original, original).Result()
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, map[string]any{
		"event": "trip", "reason": "original_historical_incident",
	}, rows[0].Values)
	require.Equal(t, "retained-epoch-bytes", r.Get(ctx, g.key("system_service")).Val())
	require.EqualValues(t, 1, r.XLen(ctx, g.key("system_journal")).Val())
	require.Equal(t, "retained-charge", r.HGet(ctx, g.key("inflight"), "prior").Val())
}

func TestManagedMarkerHardTripReplacesOnlyActiveMarkers(t *testing.T) {
	for _, marker := range []string{"operator_incident_canary_active", "operator_scoped_service_active"} {
		for _, reason := range []string{
			"feishu_request_permit_unconfirmed", "sync_execution_panicked", "system_consumer_identity_conflict",
		} {
			t.Run(marker+"/"+reason, func(t *testing.T) {
				g, r := managedMarkerFixture(t)
				ctx := context.Background()
				original := seedManagedMarkerHistory(t, g, r, marker)
				evidence := `{"Family":"feishu","Status":503}`
				require.NoError(t, g.tripUsingDetails(ctx, r, reason, evidence, "permit_unconfirmed_closed"))
				require.Equal(t, reason, r.Get(ctx, g.key("trip")).Val())
				require.Zero(t, r.Exists(ctx, g.PermitKey()).Val())
				require.True(t, g.localClosed.Load())
				require.Error(t, g.Check(ctx))
				rows, err := r.XRevRangeN(ctx, g.key("audit"), "+", "-", 1).Result()
				require.NoError(t, err)
				require.Len(t, rows, 1)
				require.Equal(t, "trip", rows[0].Values["event"])
				require.Equal(t, reason, rows[0].Values["reason"])
				require.Equal(t, marker, rows[0].Values["replaced_managed_marker"])
				require.Equal(t, evidence, rows[0].Values["http_evidence"])
				require.Equal(t, "permit_unconfirmed_closed", rows[0].Values["admission_code"])
				require.NoError(t, g.TripUsing(ctx, r, "later_unknown_failure"))
				require.Equal(t, reason, r.Get(ctx, g.key("trip")).Val())
				require.EqualValues(t, 2, r.XLen(ctx, g.key("audit")).Val())
				requireManagedMarkerHistory(t, g, r, original)
			})
		}
	}
}

func TestManagedMarkerTripPreservesAllOtherFirstCauses(t *testing.T) {
	for _, first := range []string{
		"", "feishu_request_permit_unconfirmed", "new_unknown_failure", "operator_emergency_stop",
		"operator_canary_verified_hold", "operator_manual_canary_closed",
		"operator_scoped_service_active_suffix", "operator_incident_canary_active_suffix",
	} {
		t.Run("first_"+first, func(t *testing.T) {
			g, r := managedMarkerFixture(t)
			ctx := context.Background()
			original := seedManagedMarkerHistory(t, g, r, first)
			require.NoError(t, g.Trip(ctx, "sync_execution_panicked"))
			expected, count := first, int64(1)
			if first == "" {
				expected, count = "sync_execution_panicked", 2
			}
			require.Equal(t, expected, r.Get(ctx, g.key("trip")).Val())
			require.Equal(t, count, r.XLen(ctx, g.key("audit")).Val())
			require.Zero(t, r.Exists(ctx, g.PermitKey()).Val())
			// A later operator stop remains independently visible without erasing first cause.
			require.NoError(t, g.Trip(ctx, "operator_emergency_stop"))
			require.Equal(t, expected, r.Get(ctx, g.key("trip")).Val())
			rows, err := r.XRevRangeN(ctx, g.key("audit"), "+", "-", 1).Result()
			require.NoError(t, err)
			require.Len(t, rows, 1)
			require.Equal(t, "emergency_stop", rows[0].Values["event"])
			require.Equal(t, "operator_emergency_stop", rows[0].Values["reason"])
			requireManagedMarkerHistory(t, g, r, original)
		})
	}
}

func TestManagedMarkersCannotBeInstalledThroughStopAPI(t *testing.T) {
	for _, marker := range []string{"operator_incident_canary_active", "operator_scoped_service_active"} {
		for _, first := range []string{"", marker} {
			for _, using := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/first=%s/using=%v", marker, first, using), func(t *testing.T) {
					g, r := managedMarkerFixture(t)
					ctx := context.Background()
					original := seedManagedMarkerHistory(t, g, r, first)
					if using {
						require.NoError(t, g.TripUsing(ctx, r, marker))
					} else {
						require.NoError(t, g.Trip(ctx, marker))
					}
					require.Equal(t, "unspecified_safety_stop", r.Get(ctx, g.key("trip")).Val())
					require.Zero(t, r.Exists(ctx, g.PermitKey()).Val())
					rows, err := r.XRevRangeN(ctx, g.key("audit"), "+", "-", 1).Result()
					require.NoError(t, err)
					require.Len(t, rows, 1)
					require.Equal(t, first, rows[0].Values["replaced_managed_marker"])
					requireManagedMarkerHistory(t, g, r, original)
				})
			}
		}
	}
}

func TestManagedMarkerTripUsingEmergencyRecordsReplacementAndRepeat(t *testing.T) {
	for _, marker := range []string{"operator_incident_canary_active", "operator_scoped_service_active"} {
		t.Run(marker, func(t *testing.T) {
			g, r := managedMarkerFixture(t)
			ctx := context.Background()
			original := seedManagedMarkerHistory(t, g, r, marker)
			require.NoError(t, g.TripUsing(ctx, r, "operator_emergency_stop"))
			require.NoError(t, g.TripUsing(ctx, r, "operator_emergency_stop"))
			rows, err := r.XRange(ctx, g.key("audit"), "-", "+").Result()
			require.NoError(t, err)
			require.Len(t, rows, 3)
			require.Equal(t, "trip", rows[1].Values["event"])
			require.Equal(t, marker, rows[1].Values["replaced_managed_marker"])
			require.Equal(t, "operator_emergency_stop", rows[1].Values["reason"])
			require.Equal(t, "emergency_stop", rows[2].Values["event"])
			require.Equal(t, "operator_emergency_stop", rows[2].Values["reason"])
			require.Equal(t, "operator_emergency_stop", r.Get(ctx, g.key("trip")).Val())
			require.Zero(t, r.Exists(ctx, g.PermitKey()).Val())
			requireManagedMarkerHistory(t, g, r, original)
		})
	}
}

func TestManagedMarkerEmergencyPreservesPauseOwnershipAndFirstCause(t *testing.T) {
	for _, first := range []string{
		"", "operator_incident_canary_active", "operator_scoped_service_active",
		"feishu_request_permit_unconfirmed", "operator_canary_verified_hold", "new_unknown_failure",
	} {
		t.Run("first_"+first, func(t *testing.T) {
			g, r := managedMarkerFixture(t)
			ctx := context.Background()
			original := seedManagedMarkerHistory(t, g, r, first)
			require.NoError(t, r.Set(ctx, "asynq:{approved_sync}:paused", "operator_maintenance", 0).Err())
			require.NoError(t, r.RPush(ctx, "asynq:{sync}:pending", "unrelated-job").Err())
			require.NoError(t, EmergencyBlock(ctx, r, g.config.Namespace))
			expected, replaced := first, ""
			if first == "" || first == "operator_incident_canary_active" || first == "operator_scoped_service_active" {
				expected = "operator_emergency_stop"
			}
			if first == "operator_incident_canary_active" || first == "operator_scoped_service_active" {
				replaced = first
			}
			require.Equal(t, expected, r.Get(ctx, g.key("trip")).Val())
			require.Zero(t, r.Exists(ctx, g.PermitKey()).Val())
			require.Error(t, g.Check(ctx))
			rows, err := r.XRevRangeN(ctx, g.key("audit"), "+", "-", 1).Result()
			require.NoError(t, err)
			require.Len(t, rows, 1)
			require.Equal(t, "emergency_stop", rows[0].Values["event"])
			require.Equal(t, "operator_emergency_stop", rows[0].Values["reason"])
			require.Equal(t, replaced, rows[0].Values["replaced_managed_marker"])
			require.NoError(t, EmergencyBlock(ctx, r, g.config.Namespace))
			require.Equal(t, expected, r.Get(ctx, g.key("trip")).Val())
			require.EqualValues(t, 3, r.XLen(ctx, g.key("audit")).Val())
			require.Equal(t, "operator_maintenance", r.Get(ctx, "asynq:{approved_sync}:paused").Val())
			require.Zero(t, r.Exists(ctx, "asynq:{sync}:paused").Val())
			require.Equal(t, []string{"unrelated-job"}, r.LRange(ctx, "asynq:{sync}:pending", 0, -1).Val())
			requireManagedMarkerHistory(t, g, r, original)
		})
	}
}

func TestManagedMarkerConcurrentHardTripsKeepExactlyOneFirstCause(t *testing.T) {
	for _, marker := range []string{"operator_incident_canary_active", "operator_scoped_service_active"} {
		t.Run(marker, func(t *testing.T) {
			g, r := managedMarkerFixture(t)
			ctx := context.Background()
			original := seedManagedMarkerHistory(t, g, r, marker)
			start := make(chan struct{})
			failures := make(chan error, 8)
			var workers sync.WaitGroup
			for i := 0; i < 8; i++ {
				reason := fmt.Sprintf("injected_hard_failure_%d", i)
				workers.Add(1)
				go func() {
					defer workers.Done()
					<-start
					failures <- g.TripUsing(ctx, r, reason)
				}()
			}
			close(start)
			workers.Wait()
			close(failures)
			for err := range failures {
				require.NoError(t, err)
			}
			rows, err := r.XRevRangeN(ctx, g.key("audit"), "+", "-", 1).Result()
			require.NoError(t, err)
			require.Len(t, rows, 1)
			require.Equal(t, rows[0].Values["reason"], r.Get(ctx, g.key("trip")).Val())
			require.Equal(t, marker, rows[0].Values["replaced_managed_marker"])
			require.EqualValues(t, 2, r.XLen(ctx, g.key("audit")).Val())
			require.Zero(t, r.Exists(ctx, g.PermitKey()).Val())
			requireManagedMarkerHistory(t, g, r, original)
		})
	}
}

func TestManagedMarkerConcurrentEmergencyAndHardTripPreserveWinner(t *testing.T) {
	for _, marker := range []string{"operator_incident_canary_active", "operator_scoped_service_active"} {
		t.Run(marker, func(t *testing.T) {
			g, r := managedMarkerFixture(t)
			ctx := context.Background()
			original := seedManagedMarkerHistory(t, g, r, marker)
			start := make(chan struct{})
			results := make(chan error, 2)
			var workers sync.WaitGroup
			workers.Add(2)
			go func() {
				defer workers.Done()
				<-start
				results <- g.TripUsing(ctx, r, "sync_execution_panicked")
			}()
			go func() {
				defer workers.Done()
				<-start
				results <- EmergencyBlock(ctx, r, g.config.Namespace)
			}()
			close(start)
			workers.Wait()
			close(results)
			for err := range results {
				require.NoError(t, err)
			}
			rows, err := r.XRange(ctx, g.key("audit"), "-", "+").Result()
			require.NoError(t, err)
			require.GreaterOrEqual(t, len(rows), 2)
			require.LessOrEqual(t, len(rows), 3)
			require.Equal(t, rows[1].Values["reason"], r.Get(ctx, g.key("trip")).Val())
			replacements, emergencies := 0, 0
			for _, row := range rows[1:] {
				if row.Values["replaced_managed_marker"] == marker {
					replacements++
				}
				if row.Values["event"] == "emergency_stop" {
					emergencies++
				}
			}
			require.Equal(t, 1, replacements)
			require.Equal(t, 1, emergencies)
			require.Zero(t, r.Exists(ctx, g.PermitKey()).Val())
			requireManagedMarkerHistory(t, g, r, original)
		})
	}
}

func TestManagedMarkerStopsDoNotProbeScriptCache(t *testing.T) {
	for _, emergency := range []bool{false, true} {
		t.Run(fmt.Sprint(emergency), func(t *testing.T) {
			g, r := managedMarkerFixture(t)
			ctx := context.Background()
			seedManagedMarkerHistory(t, g, r, "operator_scoped_service_active")
			hook := &unavailableScriptCache{}
			r.AddHook(hook)
			expected := "sync_execution_panicked"
			if emergency {
				expected = "operator_emergency_stop"
				require.NoError(t, EmergencyBlock(ctx, r, g.config.Namespace))
			} else {
				require.NoError(t, g.TripUsing(ctx, r, expected))
			}
			require.Zero(t, hook.attempts.Load())
			require.Equal(t, expected, r.Get(ctx, g.key("trip")).Val())
			require.Zero(t, r.Exists(ctx, g.PermitKey()).Val())
		})
	}
}

func TestManagedMarkerAuditFailureStillRevokesPermission(t *testing.T) {
	for _, emergency := range []bool{false, true} {
		t.Run(fmt.Sprint(emergency), func(t *testing.T) {
			g, r := managedMarkerFixture(t)
			ctx := context.Background()
			require.NoError(t, r.Set(ctx, g.key("trip"), "operator_incident_canary_active", 0).Err())
			require.NoError(t, r.Set(ctx, g.key("audit"), "wrong-type", 0).Err())
			expected := "sync_execution_panicked"
			if emergency {
				expected = "operator_emergency_stop"
				require.Error(t, EmergencyBlock(ctx, r, g.config.Namespace))
				require.Equal(t, "feishu_emergency_stop", r.Get(ctx, "asynq:{approved_sync}:paused").Val())
				require.Zero(t, r.Exists(ctx, "asynq:{sync}:paused").Val())
			} else {
				require.Error(t, g.TripUsing(ctx, r, expected))
				require.True(t, g.localClosed.Load())
			}
			// Redis script errors do not roll back earlier writes; denial precedes XADD.
			require.Equal(t, expected, r.Get(ctx, g.key("trip")).Val())
			require.Zero(t, r.Exists(ctx, g.PermitKey()).Val())
			require.Error(t, g.Check(ctx))
		})
	}
}

func TestManagedMarkerTripWrongTypeStillRevokesPermission(t *testing.T) {
	for _, emergency := range []bool{false, true} {
		t.Run(fmt.Sprint(emergency), func(t *testing.T) {
			g, r := managedMarkerFixture(t)
			ctx := context.Background()
			require.NoError(t, r.HSet(ctx, g.key("trip"), "invalid", "type").Err())
			if emergency {
				require.Error(t, EmergencyBlock(ctx, r, g.config.Namespace))
				require.Equal(t, "feishu_emergency_stop", r.Get(ctx, "asynq:{approved_sync}:paused").Val())
				require.Zero(t, r.Exists(ctx, "asynq:{sync}:paused").Val())
			} else {
				require.Error(t, g.TripUsing(ctx, r, "sync_execution_panicked"))
				require.True(t, g.localClosed.Load())
			}
			require.Zero(t, r.Exists(ctx, g.PermitKey()).Val())
			require.Equal(t, "type", r.HGet(ctx, g.key("trip"), "invalid").Val())
			require.Error(t, g.Check(ctx))
		})
	}
}
