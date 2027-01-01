package core

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/datasource"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

type approvedRetryTestHandler struct {
	documentFailureHandler
	allow                             bool
	denial                            error
	used                              atomic.Bool
	calls                             int
	resource, external, code, version string
	attempts                          int
}

func (h *approvedRetryTestHandler) AllowApprovedFailedDocumentRetry(_ context.Context,
	resource, external, code, version string, attempts int,
) (bool, error) {
	h.calls++
	h.resource, h.external, h.code, h.version, h.attempts = resource, external, code, version, attempts
	if h.denial != nil {
		return false, h.denial
	}
	return h.allow && h.used.CompareAndSwap(false, true), nil
}

func approvedRetryCursor(ops *deferralTestOps) *types.SyncCursor {
	identity := types.SyncDocumentDeferral{SourceResourceID: "root", ExternalID: "bad"}
	plan := &documentPlan{failed: map[string]failedDocument{identity.Key(): {
		SourceResourceID: "root", ExternalID: "bad", Code: "feishu_document_permission_denied",
		SourceVersion: "new", Attempts: 1,
	}}}
	return plan.cursor(ops.EncodeCursor(map[string]map[string]string{
		"root": {"bad": "old", "good": "new"}, "overlap": {"bad": "old", "good": "new"},
	}, time.Now()))
}

func TestApprovedRetrySharedEngineFetchesExactExhaustedObjectOnceAndKeepsSiblingsIncremental(t *testing.T) {
	for _, allowed := range []bool{false, true} {
		t.Run(map[bool]string{false: "denied", true: "approved"}[allowed], func(t *testing.T) {
			ops := &deferralTestOps{nodes: []string{"bad", "good"}}
			h := &approvedRetryTestHandler{allow: allowed}
			cursor := approvedRetryCursor(ops)
			next, err := runSync(context.Background(), &Client{}, &types.DataSourceConfig{},
				[]string{"root", "overlap"}, cursor, h, ops)
			require.NoError(t, err)
			require.Equal(t, 1, h.calls)
			require.Equal(t, "root", h.resource)
			require.Equal(t, "bad", h.external)
			require.Equal(t, "feishu_document_permission_denied", h.code)
			require.Equal(t, "new", h.version)
			require.Equal(t, 1, h.attempts)
			if allowed {
				require.Equal(t, []string{"bad"}, ops.fetched, "existing Fetch executes, no full-sync sibling export")
				require.Len(t, h.items, 1)
				require.NotContains(t, next.ConnectorCursor, failedDocumentCursorKey)
			} else {
				require.Empty(t, ops.fetched)
				require.Contains(t, next.ConnectorCursor, failedDocumentCursorKey)
			}
		})
	}
}

func TestApprovedRetryRemotePermissionFailureRemainsFailedAndDoesNotAcknowledge(t *testing.T) {
	ops := &deferralTestOps{nodes: []string{"bad", "good"}, fail: "bad"}
	h := &approvedRetryTestHandler{allow: true, documentFailureHandler: documentFailureHandler{
		failure: &datasource.DocumentFailureError{Code: "feishu_document_permission_denied"},
	}}
	next, err := runSync(context.Background(), &Client{}, &types.DataSourceConfig{},
		[]string{"root"}, approvedRetryCursor(ops), h, ops)
	require.NoError(t, err, "one typed document failure remains isolated from siblings")
	require.Equal(t, []string{"bad"}, ops.fetched)
	require.Empty(t, h.items)
	plan, err := prepareDocumentPlan(context.Background(), next, []string{"root"}, h)
	require.NoError(t, err)
	failed := plan.failed[(types.SyncDocumentDeferral{SourceResourceID: "root", ExternalID: "bad"}).Key()]
	require.Equal(t, "feishu_document_permission_denied", failed.Code)
	require.Equal(t, 2, failed.Attempts)
	require.Equal(t, "old", ops.DecodeCursorTimes(next.ConnectorCursor)["root"]["bad"])
}

func TestApprovedRetryForeignRootAndLostFenceNeverReachFetch(t *testing.T) {
	for _, foreign := range []bool{false, true} {
		t.Run(map[bool]string{false: "stale_claim", true: "other_root"}[foreign], func(t *testing.T) {
			ops := &deferralTestOps{nodes: []string{"bad", "good"}}
			h := &approvedRetryTestHandler{allow: true, denial: types.ErrStaleSyncExecution}
			roots := []string{"root"}
			if foreign {
				roots = []string{"other"}
			}
			_, err := runSync(context.Background(), &Client{}, &types.DataSourceConfig{},
				roots, approvedRetryCursor(ops), h, ops)
			if foreign {
				// The unrelated nonfailed sibling may be fetched under the
				// selected root, but the exhausted failed identity never is.
				require.NotContains(t, ops.fetched, "bad")
				require.Zero(t, h.calls)
			} else {
				require.ErrorIs(t, err, types.ErrStaleSyncExecution)
				require.Empty(t, ops.fetched)
				require.Empty(t, h.checkpoints)
			}
		})
	}
}
