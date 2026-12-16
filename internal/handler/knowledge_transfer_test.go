package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/config"
	"github.com/Tencent/WeKnora/internal/middleware"
	"github.com/Tencent/WeKnora/internal/testutil/syncdb"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type transferHandlerKnowledge struct {
	interfaces.KnowledgeService
	repo interfaces.KnowledgeRepository
}

func (s *transferHandlerKnowledge) GetRepository() interfaces.KnowledgeRepository { return s.repo }

func transferHandlerSnapshotRepository(t *testing.T) interfaces.KnowledgeRepository {
	t.Helper()
	db := syncdb.Open(t, "sqlite")
	for _, statement := range []string{
		`CREATE TABLE knowledge_bases(id text PRIMARY KEY,tenant_id bigint,deleted_at timestamp)`,
		`CREATE TABLE knowledges(id text PRIMARY KEY,tenant_id bigint,knowledge_base_id text,
metadata text,deleted_at timestamp)`,
		`CREATE TABLE knowledge_asset_lifecycles(tenant_id bigint,knowledge_id text,state text,version bigint)`,
		`INSERT INTO knowledge_bases(id,tenant_id) VALUES('source',7),('target',7)`,
		`INSERT INTO knowledges VALUES('doc',7,'source','{}',NULL)`,
		`INSERT INTO knowledge_asset_lifecycles VALUES(7,'doc','active',4)`,
	} {
		require.NoError(t, db.Exec(statement).Error)
	}
	guarded, err := types.EnableAssetLifecycleGuards(db)
	require.NoError(t, err)
	return repository.NewKnowledgeRepository(guarded)
}

func (*transferHandlerKnowledge) SaveKBCloneProgress(context.Context, *types.KBCloneProgress) error {
	return nil
}

func (*transferHandlerKnowledge) SaveKnowledgeMoveProgress(context.Context, *types.KnowledgeMoveProgress) error {
	return nil
}

func (*transferHandlerKnowledge) GetKnowledgeByID(_ context.Context, id string) (*types.Knowledge, error) {
	return &types.Knowledge{
		ID:              id,
		TenantID:        7,
		KnowledgeBaseID: "source",
		ParseStatus:     types.ParseStatusCompleted,
	}, nil
}

func transferHandlerRouter(scope *types.TenantAPIKeyScope) *gin.Engine {
	r := gin.New()
	r.Use(middleware.ErrorHandler(), func(c *gin.Context) {
		ctx := types.WithCaller(
			c.Request.Context(),
			types.Caller{TenantID: 7, UserID: "user", Role: types.TenantRoleContributor},
		)
		ctx = types.WithExecutionTenant(ctx, 7)
		if scope != nil {
			ctx = types.WithTenantAPIKeyScope(ctx, *scope)
		}
		c.Set(types.TenantIDContextKey.String(), uint64(7))
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	})
	return r
}

func transferHandlerConfig() *config.Config {
	enabled := true
	return &config.Config{Tenant: &config.TenantConfig{EnableRBAC: &enabled}}
}

func transferHandlerKB() *stubKBService {
	return &stubKBService{get: func(_ context.Context, id string) (*types.KnowledgeBase, error) {
		return &types.KnowledgeBase{ID: id, TenantID: 7, CreatorID: "user"}, nil
	}}
}

func transferRequest(r *gin.Engine, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/transfer", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestCopyAdmissionReservesDestinationAndPreservesCreator(t *testing.T) {
	q := &documentDeleteEnqueuer{}
	h := &KnowledgeBaseHandler{
		cfg:              transferHandlerConfig(),
		service:          transferHandlerKB(),
		knowledgeService: &transferHandlerKnowledge{},
		asynqClient:      q,
	}
	r := transferHandlerRouter(nil)
	r.POST("/transfer", h.CopyKnowledgeBase)
	w := transferRequest(r, `{"source_id":"source"}`)
	require.Equal(t, 200, w.Code, w.Body.String())
	require.NotNil(t, q.task)
	var payload types.KBClonePayload
	require.NoError(t, json.Unmarshal(q.task.Payload(), &payload))
	require.NotEmpty(t, payload.TargetID)
	require.NotEqual(t, "source", payload.TargetID)
	require.True(t, payload.CreateTarget)
	require.Equal(t, "user", payload.CreatorID)
	require.Equal(t, uint64(7), payload.TenantID)
	require.Contains(t, w.Body.String(), payload.TargetID)
}

func TestCopyAdmissionRequiresExistingDestinationOwnership(t *testing.T) {
	q := &documentDeleteEnqueuer{}
	kb := &stubKBService{get: func(_ context.Context, id string) (*types.KnowledgeBase, error) {
		return &types.KnowledgeBase{ID: id, TenantID: 7, CreatorID: "someone-else"}, nil
	}}
	h := &KnowledgeBaseHandler{
		cfg:              transferHandlerConfig(),
		service:          kb,
		knowledgeService: &transferHandlerKnowledge{},
		asynqClient:      q,
	}
	r := transferHandlerRouter(nil)
	r.POST("/transfer", h.CopyKnowledgeBase)
	w := transferRequest(r, `{"source_id":"source","target_id":"target"}`)
	require.Equal(t, 403, w.Code, w.Body.String())
	require.Nil(t, q.task)
}

func TestCopyAdmissionKeepsManageCapabilityForNewDestination(t *testing.T) {
	for _, capability := range []string{"manage_kbs", "ingest"} {
		t.Run(capability, func(t *testing.T) {
			q := &documentDeleteEnqueuer{}
			h := &KnowledgeBaseHandler{
				cfg:              transferHandlerConfig(),
				service:          transferHandlerKB(),
				knowledgeService: &transferHandlerKnowledge{},
				asynqClient:      q,
			}
			r := transferHandlerRouter(
				&types.TenantAPIKeyScope{
					Capabilities:     types.StringArray{capability},
					KnowledgeBaseIDs: types.StringArray{"source"},
				},
			)
			r.POST("/transfer", h.CopyKnowledgeBase)
			w := transferRequest(r, `{"source_id":"source"}`)
			if capability == "manage_kbs" {
				require.Equal(t, 200, w.Code, w.Body.String())
				require.NotNil(t, q.task)
			} else {
				require.Equal(t, 403, w.Code, w.Body.String())
				require.Nil(t, q.task)
			}
		})
	}
}

func TestMoveAdmissionDeduplicatesIDsAndRequiresBothKBs(t *testing.T) {
	for _, both := range []bool{true, false} {
		ids := types.StringArray{"source"}
		if both {
			ids = append(ids, "target")
		}
		q := &documentDeleteEnqueuer{}
		h := &KnowledgeHandler{
			cfg:         transferHandlerConfig(),
			kbService:   transferHandlerKB(),
			kgService:   &transferHandlerKnowledge{repo: transferHandlerSnapshotRepository(t)},
			asynqClient: q,
		}
		r := transferHandlerRouter(
			&types.TenantAPIKeyScope{Capabilities: types.StringArray{"ingest"}, KnowledgeBaseIDs: ids},
		)
		r.POST("/transfer", h.MoveKnowledge)
		w := transferRequest(
			r,
			`{"source_kb_id":"source","target_kb_id":"target","knowledge_ids":["doc","doc"],"mode":"reuse_vectors"}`,
		)
		if !both {
			require.Equal(t, 403, w.Code, w.Body.String())
			require.Nil(t, q.task)
			continue
		}
		require.Equal(t, 200, w.Code, w.Body.String())
		var payload types.KnowledgeMovePayload
		require.NoError(t, json.Unmarshal(q.task.Payload(), &payload))
		require.Equal(t, []string{"doc"}, payload.KnowledgeIDs)
		require.Len(t, payload.Resources, 1, "production snapshot producer must pin the deduplicated resource")
		proof := payload.Resources["doc"]
		require.EqualValues(t, 7, proof.TenantID)
		require.Equal(t, "source", proof.KBID)
		require.EqualValues(t, 4, proof.Version)
		require.Equal(t, payload.TaskID, proof.TaskID)
		require.Equal(t, "target", proof.TargetKBID)
		require.Equal(t, "reuse_vectors", proof.Mode)
	}
}
