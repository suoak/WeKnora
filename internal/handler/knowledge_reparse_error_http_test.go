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

type reparseErrorHTTPService struct {
	*mutationAdmissionKnowledge
	err error
}

func (s *reparseErrorHTTPService) ReparseKnowledge(
	ctx context.Context,
	_ string,
	_ *types.KnowledgeProcessOverrides,
) (*types.Knowledge, error) {
	s.writeGrant = access.RequireKBWrite(ctx, &types.KnowledgeBase{ID: "kb", TenantID: 7}) == nil
	return nil, s.err
}

func TestReparseCleanupReviewAndBusyHTTPMapped(t *testing.T) {
	for _, test := range []struct {
		name   string
		err    error
		status int
		reason string
		raw    string
	}{
		{
			name: "review", err: types.ErrReparseCleanupReview, status: http.StatusConflict,
			reason: "reparse_review_required", raw: "reparse cleanup requires review",
		},
		{
			name: "busy", err: types.ErrReparseCleanupBusy, status: http.StatusConflict,
			reason: "reparse_busy", raw: "reparse cleanup busy",
		},
		{
			name: "wrapped_review", err: errors.Join(errors.New("private-detail"), types.ErrReparseCleanupReview),
			status: http.StatusConflict, reason: "reparse_review_required", raw: "private-detail",
		},
		{
			name: "unknown", err: errors.New("synthetic_scrub_refused"), status: http.StatusInternalServerError,
			raw: "synthetic_scrub_refused",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			kg := &reparseErrorHTTPService{
				mutationAdmissionKnowledge: &mutationAdmissionKnowledge{
					rows: []*types.Knowledge{admissionKnowledge(false)},
				},
				err: test.err,
			}
			h := &KnowledgeHandler{cfg: transferHandlerConfig(), kbService: admissionKB("user"), kgService: kg}
			r := documentHandlerRouter()
			r.POST("/knowledge/:id/reparse", h.ReparseKnowledge)
			w := mutationRequest(r, http.MethodPost, "/knowledge/doc/reparse", "")
			require.Equal(t, test.status, w.Code, w.Body.String())
			require.Contains(t, w.Body.String(), `"success":false`)
			require.Contains(t, w.Body.String(), `"message":"Knowledge reparse`)
			require.NotContains(t, w.Body.String(), test.raw)
			if test.reason != "" {
				require.Contains(t, w.Body.String(), `"reason":"`+test.reason+`"`)
			}
		})
	}
}
