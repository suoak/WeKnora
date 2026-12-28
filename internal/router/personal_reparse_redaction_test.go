package router

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	apperrors "github.com/Tencent/WeKnora/internal/errors"
	"github.com/Tencent/WeKnora/internal/middleware"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type reparseAdmissionProbe struct {
	interfaces.KnowledgeService
	rejection error
	trace     []string
}

func (p *reparseAdmissionProbe) ValidateKnowledgeReparse(_ context.Context, id string) error {
	p.trace = append(p.trace, "post:"+id)
	return p.rejection
}

func (p *reparseAdmissionProbe) ValidateKnowledgeReparseCheck(_ context.Context, id string) error {
	p.trace = append(p.trace, "check:"+id)
	return p.rejection
}

func TestPersonalReparseAdmissionRedaction(t *testing.T) {
	const marker = "synthetic-private-source"
	managed := apperrors.NewConflictError("private synchronization failure").WithDetails(map[string]any{
		"reason": "feishu_source_sync_required", "data_source_id": marker, "destructive_reparse_allowed": false,
	})
	for _, tc := range []struct {
		name   string
		method string
		err    error
		status int
		code   any
	}{
		{"ordinary", http.MethodPost, nil, 200, nil},
		{"managed", http.MethodPost, managed, 409, apperrors.ErrConflict},
		{"forbidden", http.MethodPost, apperrors.NewForbiddenError(marker), 403, apperrors.ErrForbidden},
		{"unavailable", http.MethodPost, apperrors.
			NewServiceUnavailableError(marker), 503, apperrors.ErrServiceUnavailable},
		{
			"restricted", http.MethodPost, fmt.Errorf("%s: %w", marker, types.ErrLegacySourceRestricted), 403,
			"source_access_restricted",
		},
		{"unexpected", http.MethodPost, errors.New(marker), 500, apperrors.ErrInternalServer},
		{"check_managed", http.MethodGet, managed, 409, apperrors.ErrConflict},
		{"check_ordinary", http.MethodGet, nil, 200, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probe := &reparseAdmissionProbe{rejection: tc.err}
			g := &rbacGuards{knowledgeService: probe}
			r := gin.New()
			r.Use(middleware.ErrorHandler())
			calls := 0
			next := func(c *gin.Context) {
				probe.trace = append(probe.trace, "handler:"+c.Param("id"))
				calls++
				c.JSON(http.StatusOK, gin.H{"success": true})
			}
			want := []string{"post:doc"}
			path := "/api/v1/knowledge/doc/reparse"
			if tc.method == http.MethodGet {
				want = []string{"check:doc"}
				path += "-check"
				r.GET("/api/v1/knowledge/:id/reparse-check", reparseCheckErrors,
					g.PersonalReparseCheckAdmission("id"), next)
			} else {
				r.POST("/api/v1/knowledge/:id/reparse", g.PersonalReparseAdmission("id"), next)
			}
			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest(tc.method, path, nil))
			if tc.err == nil {
				want = append(want, "handler:doc")
			}
			require.Equal(t, want, probe.trace)
			require.Equal(t, tc.status, w.Code)
			if tc.method == http.MethodGet {
				require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
			}
			if tc.err == nil {
				require.Equal(t, 1, calls)
				require.JSONEq(t, `{"success":true}`, w.Body.String())
				return
			}
			require.Zero(t, calls)
			var body struct {
				Success *bool `json:"success"`
				Error   struct {
					Code    json.RawMessage `json:"code"`
					Message string          `json:"message"`
					Details any             `json:"details"`
				} `json:"error"`
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
			require.NotNil(t, body.Success)
			require.False(t, *body.Success)
			code, err := json.Marshal(tc.code)
			require.NoError(t, err)
			require.JSONEq(t, string(code), string(body.Error.Code))
			require.NotContains(t, w.Body.String(), marker)
			require.NotContains(t, w.Body.String(), "data_source_id")
			require.NotContains(t, w.Body.String(), "private synchronization failure")
			require.NotContains(t, w.Body.String(), "feishu_source_sync_required")
			require.NotContains(t, w.Body.String(), "destructive_reparse_allowed")
			if tc.method == http.MethodGet && tc.status == http.StatusConflict {
				require.Equal(t, map[string]any{"reason": "source_protocol_blocked"}, body.Error.Details)
				require.Equal(t, "Reparse check denied", body.Error.Message)
			} else {
				require.Nil(t, body.Error.Details)
			}
			require.NotEmpty(t, body.Error.Message)
			require.Equal(t, "private synchronization failure", managed.Message)
			require.Equal(t, marker, managed.Details.(map[string]any)["data_source_id"])
		})
	}
}
