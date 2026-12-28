package handler

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

type reparseScrubHTTPService struct {
	*mutationAdmissionKnowledge
	calls int
}

func (s *reparseScrubHTTPService) ReparseKnowledge(
	ctx context.Context,
	_ string,
	_ *types.KnowledgeProcessOverrides,
) (*types.Knowledge, error) {
	s.calls++
	s.writeGrant = access.RequireKBWrite(ctx, &types.KnowledgeBase{ID: "kb", TenantID: 7}) == nil
	return nil, errors.New("synthetic_scrub_refused")
}

func TestReparseCleanupErrorRedactedHTTP(t *testing.T) {
	kg := &reparseScrubHTTPService{mutationAdmissionKnowledge: &mutationAdmissionKnowledge{
		rows: []*types.Knowledge{admissionKnowledge(false)},
	}}
	h := &KnowledgeHandler{cfg: transferHandlerConfig(), kbService: admissionKB("user"), kgService: kg}
	r := documentHandlerRouter()
	r.POST("/knowledge/:id/reparse", h.ReparseKnowledge)
	w := mutationRequest(r, http.MethodPost, "/knowledge/doc/reparse", "")
	t.Logf("service_calls=%d editor=%t status=%d", kg.calls, kg.writeGrant, w.Code)
	require.Equal(t, 1, kg.calls)
	require.True(t, kg.writeGrant)
	require.Contains(t, []int{http.StatusInternalServerError, http.StatusServiceUnavailable}, w.Code)
	require.Contains(t, w.Body.String(), `"success":false`)
	require.NotContains(t, w.Body.String(), "synthetic_scrub_refused")
}
