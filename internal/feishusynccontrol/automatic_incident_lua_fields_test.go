package feishusynccontrol

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

// Protocol Lua unit matrix, not a real SDK/SQL publication attestation. The
// native publication/promote tests separately exercise the complete producer.
func TestIncidentMigrationLuaRejectsMissingProofAndForbiddenOriginalMarkers(t *testing.T) {
	for _, fault := range []string{
		"none", "proof_missing", "proof_number", "proof_short", "source_missing",
		"source_number", "source_short", "ack_canary_marker", "ack_scoped_marker", "ack_verified_hold",
	} {
		t.Run(fault, func(t *testing.T) {
			owned := miniredis.RunT(t)
			client := redis.NewClient(&redis.Options{Addr: owned.Addr(), MaxRetries: -1})
			t.Cleanup(func() { require.NoError(t, client.Close()) })
			ctx := context.Background()
			prefix := "feishu:safety:{" + uuid.NewString() + "}:"
			keys := []string{
				prefix + "workers", prefix + "leases", prefix + "membership_revision", prefix + "admitted",
				"asynq:servers", prefix + "trip", prefix + "system_service",
				prefix + "normal_service", prefix + "recovery",
				prefix + "observation_required", prefix + "inflight", "asynq:{approved_sync}:active",
				"asynq:{sync}:active", prefix + "system_journal", prefix + "audit", prefix + "control_audit",
				prefix + "recovery_required", prefix + "permit", "",
			}
			worker, server := "isolated:1", uuid.NewString()
			value := strings.Repeat("a", 64) + ":" + uuid.NewString()
			metadataKey := "asynq:servers:{" + worker + ":" + server + "}"
			now, err := client.Time(ctx).Result()
			require.NoError(t, err)
			require.NoError(t, client.HSet(ctx, keys[0], worker, value).Err())
			require.NoError(t, client.ZAdd(ctx, keys[1], redis.Z{
				Member: worker,
				Score:  float64(now.Add(time.Second).UnixMilli()),
			}).Err())
			require.NoError(t, client.Set(ctx, keys[2], "7", 0).Err())
			require.NoError(t, client.Set(ctx, metadataKey, "synthetic-protobuf", 10*time.Second).Err())
			require.NoError(t, client.ZAdd(ctx, keys[4], redis.Z{
				Member: metadataKey,
				Score:  float64(now.Add(10 * time.Second).Unix()),
			}).Err())
			proof := systemHealthProof{
				WorkerID: worker, WorkerValue: value, MembershipRevision: "7",
				ConsumerServerIDs: []string{server}, Metadata: map[string]string{
					metadataKey: redisCASDigest("synthetic-protobuf"),
				},
			}
			source := automaticIncidentTargetSource
			prior := systemServiceState{
				Version: 1, Namespace: prefix, Epoch: uuid.NewString(),
				RuntimeSHA: strings.Repeat("b", 40), WorkerID: worker, WorkerValue: value,
				MembershipRevision: "7", GuardFingerprint: strings.Repeat("c", 64), Phase: "blocked",
				ManualCanaryLocked: true, HoldAfterCanary: true, AllowedSourceIDs: []string{source},
				CanarySourceID: source, CanaryRunID: uuid.NewString(), CanaryProofSHA256: strings.Repeat("d", 64),
			}
			next := systemServiceState{
				Version: 1, Namespace: prefix, Epoch: uuid.NewString(),
				RuntimeSHA: prior.RuntimeSHA, WorkerID: worker, WorkerValue: value, MembershipRevision: "7",
				GuardFingerprint: prior.GuardFingerprint, Phase: "scoped_normal", AllowedSourceIDs: []string{source},
			}
			trip, operation := "operator_canary_verified_hold", "scoped_promote"
			bytes, err := json.Marshal(prior)
			require.NoError(t, err)
			var fields map[string]any
			require.NoError(t, json.Unmarshal(bytes, &fields))
			switch fault {
			case "proof_missing":
				delete(fields, "canary_proof_sha256")
			case "proof_number":
				fields["canary_proof_sha256"] = 64
			case "proof_short":
				fields["canary_proof_sha256"] = strings.Repeat("d", 63)
			case "source_missing":
				delete(fields, "canary_source_id")
			case "source_number":
				fields["canary_source_id"] = 36
			case "source_short":
				fields["canary_source_id"] = "short"
			case "ack_canary_marker":
				trip, operation = incidentCanaryMarker, "incident_ack"
			case "ack_scoped_marker":
				trip, operation = scopedServiceMarker, "incident_ack"
			case "ack_verified_hold":
				operation = "incident_ack"
			}
			if operation == "incident_ack" {
				next.Phase, next.ManualCanaryLocked, next.HoldAfterCanary = "canary", true, true
				next.CanarySourceID = source
			}
			priorBytes, err := json.Marshal(fields)
			require.NoError(t, err)
			nextBytes, err := json.Marshal(next)
			require.NoError(t, err)
			require.NoError(t, client.Set(ctx, keys[5], trip, 0).Err())
			require.NoError(t, client.Set(ctx, keys[6], priorBytes, 0).Err())
			require.NoError(t, client.XAdd(ctx, &redis.XAddArgs{
				Stream: keys[15], ID: "1-0",
				Values: map[string]any{"event": "bootstrap"},
			}).Err())
			incident, err := client.XAdd(ctx, &redis.XAddArgs{
				Stream: keys[14],
				Values: map[string]any{"event": "trip", "reason": "feishu_request_permit_unconfirmed"},
			}).Result()
			require.NoError(t, err)
			keys[18] = prefix + "system_commit:" + next.Epoch
			args, err := systemProofArgs(proof)
			require.NoError(t, err)
			args = append(args, trip, string(priorBytes), "", "", "", string(nextBytes), strings.Repeat("e", 64),
				`{"prior_guard_id":"","prior_control_id":"1-0"}`, incident, "1-0", "", "", incident,
				operation, source)
			err = migrateSystemService.Eval(ctx, client, keys, args...).Err()
			if fault == "none" {
				require.NoError(t, err)
				require.Equal(t, scopedServiceMarker, client.Get(ctx, keys[5]).Val())
			} else {
				require.Error(t, err)
				require.Equal(t, trip, client.Get(ctx, keys[5]).Val())
				require.Equal(t, string(priorBytes), client.Get(ctx, keys[6]).Val())
				require.Zero(t, client.Exists(ctx, keys[18]).Val())
			}
			require.Zero(t, client.Exists(ctx, keys[17]).Val())
		})
	}
}
