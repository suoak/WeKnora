package router

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/application/service"
	"github.com/Tencent/WeKnora/internal/config"
	"github.com/Tencent/WeKnora/internal/handler"
	"github.com/Tencent/WeKnora/internal/middleware"
	fixture "github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type reparseRouteKB struct {
	interfaces.KnowledgeBaseService
	rows interfaces.KnowledgeBaseRepository
}

func (k reparseRouteKB) GetKnowledgeBaseByID(ctx context.Context, id string) (*types.KnowledgeBase, error) {
	return k.rows.GetKnowledgeBaseByID(ctx, id)
}

type reparseRouteRows interface {
	interfaces.KnowledgeRepository
	GetKnowledgeReparseIdentity(context.Context, string) (*types.Knowledge, error)
	GetKnowledgeReparseMetadata(context.Context, uint64, string) (*types.Knowledge, error)
	CheckReparseWork(context.Context, *types.Knowledge) (*types.ReparseWorkCheck, error)
	LoadPersonalReparseMetadata(context.Context, string) (*repository.PersonalReparseMetadata, error)
}

// Keep the very same approved ACL snapshot in both protocol cases. Only the
// managed-source classification is injected, after actual identity resolution.
type reparseRouteRepo struct {
	reparseRouteRows
	managed       bool
	protocolReads int
}

func (r *reparseRouteRepo) LoadPersonalReparseMetadata(
	ctx context.Context, id string,
) (*repository.PersonalReparseMetadata, error) {
	r.protocolReads++
	if r.managed {
		return &repository.PersonalReparseMetadata{
			ID: id, TenantID: 99, KnowledgeBaseID: "private-kb",
			LegacySourceManaged: true, DataSourceID: "private-source-marker",
		}, nil
	}
	return r.reparseRouteRows.LoadPersonalReparseMetadata(ctx, id)
}

func (*reparseRouteRepo) GetKnowledgeProcessingMetadata(context.Context, string) (*types.Knowledge, error) {
	panic("check route reached the progress projection")
}

// Observe the real knowledge repository separately from the ACL verifier's
// internal snapshot. No staging, status or locator read may precede permission.
type reparseRouteTrace struct {
	logger.Interface
	identities, progress int
}

func (l *reparseRouteTrace) Trace(_ context.Context, _ time.Time, query func() (string, int64), _ error) {
	sql, _ := query()
	sql = strings.ToLower(sql)
	if strings.Contains(sql, "select id,tenant_id,knowledge_base_id from") {
		l.identities++
	}
	for _, field := range []string{
		"parse_status", "summary_status", "pending_subtasks_count", "file_path",
		"knowledge_processing_spans", "knowledge_reparse_cleanups", "select * from",
	} {
		if strings.Contains(sql, field) {
			l.progress++
			return
		}
	}
}

func TestReparseCheckRegisteredDocumentACL(t *testing.T) {
	f := fixture.New(t)
	require.NoError(t, f.DB.Exec(
		"UPDATE tenant_members SET role='contributor' WHERE tenant_id=99 AND user_id IN ('C','D')",
	).Error)
	for _, tc := range []struct {
		name, user string
		managed    bool
		status     int
	}{
		{"denied_ordinary", "C", false, http.StatusForbidden},
		{"denied_managed", "C", true, http.StatusForbidden},
		{"allowed_ordinary", "D", false, http.StatusOK},
		{"allowed_managed", "D", true, http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			trace := &reparseRouteTrace{Interface: logger.Default}
			rows, ok := repository.NewKnowledgeRepository(f.DB.Session(&gorm.Session{Logger: trace})).(reparseRouteRows)
			require.True(t, ok)
			repo := &reparseRouteRepo{reparseRouteRows: rows, managed: tc.managed}
			kb := reparseRouteKB{rows: repository.NewKnowledgeBaseRepository(f.DB)}
			enabled := true
			cfg := &config.Config{Tenant: &config.TenantConfig{EnableRBAC: &enabled}}
			ks, err := service.NewKnowledgeService(
				cfg, repo, nil, kb, nil, nil, nil, nil, nil, nil,
				nil, nil, nil, nil, nil, nil, nil, nil, nil, nil,
				nil, nil, nil, nil, nil, nil, nil,
			)
			require.NoError(t, err)
			ks, err = service.ConfigureKnowledgeDocumentReads(ks, service.NewDocumentReadPolicy(true, f.Reader))
			require.NoError(t, err)
			h := handler.NewKnowledgeHandler(cfg, ks, kb, nil, nil, nil, nil, nil, nil, nil, nil)
			g := &rbacGuards{cfg: cfg, knowledgeService: ks, kbService: kb}
			r := gin.New()
			r.Use(middleware.ErrorHandler(), func(c *gin.Context) {
				ctx := types.WithExecutionTenant(c.Request.Context(), 99)
				ctx = context.WithValue(ctx, types.UserIDContextKey, tc.user)
				ctx = context.WithValue(ctx, types.TenantRoleContextKey, types.TenantRoleContributor)
				ctx = types.WithCaller(ctx, types.Caller{
					TenantID: 99, UserID: tc.user, Role: types.TenantRoleContributor,
				})
				ctx = types.WithPrincipal(ctx, types.Principal{Type: types.PrincipalWebUser, ID: tc.user})
				c.Request = c.Request.WithContext(ctx)
				c.Next()
			})
			RegisterKnowledgeRoutes(r.Group("/api/v1"), h, g)
			trace.identities, trace.progress = 0, 0
			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/knowledge/sensitive/reparse-check", nil))
			require.Equal(t, tc.status, w.Code, w.Body.String())
			require.Positive(t, trace.identities)
			require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
			body := w.Body.String()
			require.NotContains(t, body, "private-source-marker")
			require.NotContains(t, body, fixture.Canary)
			require.Equal(t, tc.status == http.StatusConflict, strings.Contains(body, "source_protocol_blocked"))
			require.Equal(t, tc.status == http.StatusOK, strings.Contains(body, "check_only"))
			if tc.status == http.StatusForbidden {
				require.Zero(t, repo.protocolReads)
			} else {
				require.Positive(t, repo.protocolReads)
			}
			if tc.status == http.StatusOK {
				require.Positive(t, trace.progress)
			} else {
				require.Zero(t, trace.progress)
			}
		})
	}
}
