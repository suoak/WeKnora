package session

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/stream"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/require"
)

func TestPendingInputClaimsExactExplicitKBSnapshot(t *testing.T) {
	for _, backend := range []string{"memory", "redis"} {
		for _, mode := range []string{"unchanged", "stored_scope_changed", "snapshot_scope_changed"} {
			t.Run(backend+"/"+mode, func(t *testing.T) {
				var manager interfaces.StreamManager = stream.NewMemoryStreamManager()
				if backend == "redis" {
					mini := miniredis.RunT(t)
					redis, err := stream.NewRedisStreamManager(mini.Addr(), "", "", 0, "snapshot-test", time.Hour)
					require.NoError(t, err)
					t.Cleanup(func() { _ = redis.Close() })
					manager = redis
				}
				ctx := webPrincipalContext("user-a", 1, types.TenantRoleOwner)
				key := interfaces.PendingInputKey{
					TenantID: 1, OwnerID: "user-a", SessionID: "sess-1", SourceMessage: "assistant", SourceRun: "run",
					EventID: "3597bdf0-d47a-4e49-bfd4-5cf161824982",
				}
				require.NoError(t, manager.SetLiveRun(ctx, key.SessionID, key.SourceMessage, key.SourceRun))
				h, _ := webScopeFixture()
				h.sessionService = &steerOwnedSessionStub{}
				h.messageService = &steerMessageLookupStub{msg: &types.Message{
					ID: key.SourceMessage, SessionID: key.SessionID, RequestID: key.SourceRun, Role: "assistant",
				}}
				h.streamManager = manager

				body := `{"query":"queued question","delivery":"after","steer_id":"` + key.EventID + `",` +
					`"knowledge_scope":{"mode":"selected","tenant_ids":[2],"knowledge_base_ids":["kb-b1"]}}`
				req := httptest.NewRequest(http.MethodPost, "/sessions/sess-1/steer", strings.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				response := httptest.NewRecorder()
				newSteerLiveRunRouter(h).ServeHTTP(response, req.WithContext(ctx))
				require.Equal(t, http.StatusOK, response.Code, response.Body.String())
				require.Contains(t, response.Body.String(), `"status":"queued"`)

				reader := manager.(interface {
					ReadSteerEventsStrict(context.Context, string, string) ([]interfaces.StreamEvent, error)
				})
				snapshot, err := reader.ReadSteerEventsStrict(ctx, key.SessionID, key.SourceMessage)
				require.NoError(t, err)
				require.Len(t, snapshot, 1)
				require.Equal(t, key.EventID, snapshot[0].ID)
				scope, err := steerKnowledgeScope(snapshot[0].Data)
				require.NoError(t, err)
				require.NotNil(t, scope)
				require.Equal(t, []string{"kb-b1"}, scope.KnowledgeBaseIDs)
				if mode == "stored_scope_changed" {
					scope.KnowledgeBaseIDs = []string{"kb-other"}
					updated, err := manager.UpdateSteerEventData(ctx, key.SessionID, key.SourceMessage, key.EventID,
						map[string]interface{}{"knowledge_scope": scope})
					require.NoError(t, err)
					require.True(t, updated)
				} else if mode == "snapshot_scope_changed" {
					scope.KnowledgeBaseIDs = []string{"kb-other"}
					snapshot[0].Data["knowledge_scope"] = scope
				}

				claim := manager.(interfaces.PendingInputClaimer)
				won, err := claim.ClaimPendingInput(ctx, key, snapshot, snapshot)
				if mode == "snapshot_scope_changed" {
					require.Error(t, err, "the authorized view must match the original snapshot")
				} else {
					require.NoError(t, err)
				}
				_, target, targetRequest := key.IDs()
				live, request, err := manager.GetLiveRun(ctx, key.SessionID)
				require.NoError(t, err)
				old, err := reader.ReadSteerEventsStrict(ctx, key.SessionID, key.SourceMessage)
				require.NoError(t, err)
				require.Len(t, old, 1)
				moved, err := reader.ReadSteerEventsStrict(ctx, key.SessionID, target)
				require.NoError(t, err)

				if mode != "unchanged" {
					require.False(t, won)
					require.Equal(t, key.SourceMessage, live)
					require.Equal(t, key.SourceRun, request)
					require.False(t, steerEventConsumed(old[0]))
					require.Empty(t, moved)
					return
				}
				require.True(t, won, "an unchanged POST snapshot must survive nested scope decoding")
				require.Equal(t, target, live)
				require.Equal(t, targetRequest, request)
				require.True(t, steerEventConsumed(old[0]))
				require.Len(t, moved, 1)
				require.Equal(t, key.EventID, moved[0].ID)
				require.True(t, steerEventConsumed(moved[0]))
				movedScope, err := steerKnowledgeScope(moved[0].Data)
				require.NoError(t, err)
				require.True(t, knowledgeScopesEquivalent(scope, movedScope))
			})
		}
	}
}
