package access

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestWebKnowledgeSearchTimeoutConfig(t *testing.T) {
	t.Run("default and env override are bounded", func(t *testing.T) {
		t.Setenv(WebKnowledgeSearchTimeoutEnv, "")
		require.Equal(t, DefaultWebKnowledgeSearchTimeout, WebKnowledgeSearchTimeout())
		t.Setenv(WebKnowledgeSearchTimeoutEnv, "45")
		require.Equal(t, 45*time.Second, WebKnowledgeSearchTimeout())
		t.Setenv(WebKnowledgeSearchTimeoutEnv, "0")
		require.Equal(t, DefaultWebKnowledgeSearchTimeout, WebKnowledgeSearchTimeout())
		t.Setenv(WebKnowledgeSearchTimeoutEnv, "-3")
		require.Equal(t, DefaultWebKnowledgeSearchTimeout, WebKnowledgeSearchTimeout())
		t.Setenv(WebKnowledgeSearchTimeoutEnv, "not-a-number")
		require.Equal(t, DefaultWebKnowledgeSearchTimeout, WebKnowledgeSearchTimeout())
		t.Setenv(WebKnowledgeSearchTimeoutEnv, "100000")
		require.Equal(t, MaxWebKnowledgeSearchTimeout, WebKnowledgeSearchTimeout())
	})
	t.Run("shorter parent deadline always wins", func(t *testing.T) {
		t.Setenv(WebKnowledgeSearchTimeoutEnv, "90")
		parent, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		derived, derivedCancel := context.WithTimeout(parent, WebKnowledgeSearchTimeout())
		defer derivedCancel()
		deadline, ok := derived.Deadline()
		require.True(t, ok)
		require.LessOrEqual(t, time.Until(deadline), 20*time.Millisecond)
	})
}

func TestWebKnowledgeCoverageTimeoutErrorSemantics(t *testing.T) {
	require.False(t, IsWebKnowledgeCoverageTimeout(nil))
	require.False(t, IsWebKnowledgeCoverageFailure(nil))
	require.True(t, IsWebKnowledgeCoverageTimeout(
		NewWebKnowledgeCoverageTimeoutError(context.DeadlineExceeded)))
	require.True(t, IsWebKnowledgeCoverageTimeout(
		NewWebKnowledgeCoverageTimeoutError(errors.New("search time budget expired"))))
	require.False(t, IsWebKnowledgeCoverageTimeout(context.DeadlineExceeded),
		"a bare generic deadline is not a strict Web coverage timeout")
	require.True(t, IsWebKnowledgeCoverageTimeout(
		errors.Join(context.DeadlineExceeded, ErrWebKnowledgeCoverageIncomplete)))
	require.False(t, IsWebKnowledgeCoverageTimeout(ErrWebKnowledgeCoverageIncomplete))
	require.False(t, IsWebKnowledgeCoverageTimeout(ErrForbidden))
	require.True(t, IsWebKnowledgeCoverageFailure(ErrWebKnowledgeCoverageIncomplete))
	require.True(t, IsWebKnowledgeCoverageFailure(
		NewWebKnowledgeCoverageTimeoutError(nil)))

	timeoutErr := NewWebKnowledgeCoverageTimeoutError(context.DeadlineExceeded)
	// The timeout failure remains fail-closed: it matches the generic
	// incomplete-coverage sentinel too, while typed checks separate the cause.
	require.ErrorIs(t, timeoutErr, ErrWebKnowledgeCoverageIncomplete)
	require.ErrorIs(t, timeoutErr, ErrWebKnowledgeCoverageTimeout)
	require.ErrorIs(t, timeoutErr, context.DeadlineExceeded)
	require.Contains(t, timeoutErr.Error(), ErrWebKnowledgeCoverageTimeout.Error())
	require.Equal(t, ErrWebKnowledgeCoverageTimeout.Error(),
		NewWebKnowledgeCoverageTimeoutError(nil).Error())
	require.Contains(t, WebKnowledgeCoverageErrorMessage(timeoutErr), "timed out")
	require.Equal(t, ErrWebKnowledgeCoverageIncomplete.Error(),
		WebKnowledgeCoverageErrorMessage(ErrWebKnowledgeCoverageIncomplete))
}

func TestWebKnowledgeReadScopeRecordsTimeoutAsCoverageFailure(t *testing.T) {
	newScope := func(t *testing.T, timeout bool) *WebKnowledgeReadScope {
		t.Helper()
		resolver, _, _, _ := newWebWorkspaceFixture()
		ctx := webUserContext("user-a", 1, types.TenantRoleAdmin)
		ws, err := resolver.Resolve(ctx, &types.KnowledgeScope{Mode: types.KnowledgeScopeModeCurrentWorkspace})
		require.NoError(t, err)
		scope, err := NewWebKnowledgeReadScope(ctx, ws, nil, webKBLookup{}, nil)
		require.NoError(t, err)
		if timeout {
			scope.RecordCoverageTimeout(context.DeadlineExceeded)
		} else {
			scope.RecordCoverageFailure()
		}
		return scope
	}
	for _, tc := range []struct {
		name    string
		timeout bool
		want    error
	}{
		{name: "coverage timeout", timeout: true, want: ErrWebKnowledgeCoverageTimeout},
		{name: "authorization coverage failure", timeout: false, want: ErrWebKnowledgeCoverageIncomplete},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scope := newScope(t, tc.timeout)
			ctx := context.Background()
			require.ErrorIs(t, scope.ValidateOutput(ctx), tc.want)
			// Both causes stay fail-closed under the generic coverage sentinel.
			require.ErrorIs(t, scope.ValidateOutput(ctx), ErrWebKnowledgeCoverageIncomplete)
			_, err := scope.EvidenceSnapshot(ctx)
			require.ErrorIs(t, err, tc.want)
			require.ErrorIs(t, err, ErrWebKnowledgeCoverageIncomplete)
			require.Equal(t, tc.timeout, IsWebKnowledgeCoverageTimeout(err))
		})
	}
}

func TestWebKnowledgeCoverageDenialWinsOverEarlierTimeout(t *testing.T) {
	newScope := func(t *testing.T) *WebKnowledgeReadScope {
		t.Helper()
		resolver, _, _, _ := newWebWorkspaceFixture()
		ctx := webUserContext("user-a", 1, types.TenantRoleAdmin)
		ws, err := resolver.Resolve(ctx, &types.KnowledgeScope{Mode: types.KnowledgeScopeModeCurrentWorkspace})
		require.NoError(t, err)
		scope, err := NewWebKnowledgeReadScope(ctx, ws, nil, webKBLookup{}, nil)
		require.NoError(t, err)
		return scope
	}
	t.Run("timeout then real coverage denial keeps authorization failure", func(t *testing.T) {
		scope := newScope(t)
		scope.RecordCoverageTimeout(context.DeadlineExceeded)
		require.ErrorIs(t, scope.ValidateOutput(context.Background()), ErrWebKnowledgeCoverageTimeout)
		scope.RecordCoverageFailure()
		err := scope.ValidateOutput(context.Background())
		require.ErrorIs(t, err, ErrWebKnowledgeCoverageIncomplete)
		require.False(t, IsWebKnowledgeCoverageTimeout(err),
			"a recorded non-timeout denial must win over an earlier timeout")
		_, snapErr := scope.EvidenceSnapshot(context.Background())
		require.ErrorIs(t, snapErr, ErrWebKnowledgeCoverageIncomplete)
		require.False(t, IsWebKnowledgeCoverageTimeout(snapErr))
	})
	t.Run("denial then timeout keeps authorization failure", func(t *testing.T) {
		scope := newScope(t)
		scope.RecordCoverageFailure()
		scope.RecordCoverageTimeout(context.DeadlineExceeded)
		err := scope.ValidateOutput(context.Background())
		require.ErrorIs(t, err, ErrWebKnowledgeCoverageIncomplete)
		require.False(t, IsWebKnowledgeCoverageTimeout(err))
	})
}

func TestWebKnowledgeFailurePrecedenceHelpers(t *testing.T) {
	require.False(t, IsWebKnowledgeAuthorizationDenial(nil))
	require.True(t, IsWebKnowledgeAuthorizationDenial(ErrForbidden))
	require.True(t, IsWebKnowledgeAuthorizationDenial(ErrUnauthorized))
	require.False(t, IsWebKnowledgeAuthorizationDenial(ErrWebKnowledgeCoverageTimeout))
	require.True(t, IsWebKnowledgeAuthorizationDenial(errors.Join(ErrForbidden, ErrWebKnowledgeCoverageTimeout)))

	timeoutErr := NewWebKnowledgeCoverageTimeoutError(context.DeadlineExceeded)
	require.False(t, IsNonTimeoutWebKnowledgeCoverageFailure(timeoutErr),
		"a timeout error also matches the incomplete sentinel and must not count as non-timeout")
	require.True(t, IsNonTimeoutWebKnowledgeCoverageFailure(ErrWebKnowledgeCoverageIncomplete))
	require.False(t, IsNonTimeoutWebKnowledgeCoverageFailure(ErrForbidden))
	require.True(t, IsNonTimeoutWebKnowledgeCoverageFailure(
		errors.Join(ErrWebKnowledgeCoverageIncomplete, timeoutErr)))
	require.False(t, IsNonTimeoutWebKnowledgeCoverageFailure(
		errors.Join(ErrForbidden, timeoutErr)))
}
