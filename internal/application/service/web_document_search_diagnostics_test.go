package service

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/stretchr/testify/require"
)

type syntheticWebSQLFailure struct{}

func (syntheticWebSQLFailure) Error() string    { return "secret body and connection credentials" }
func (syntheticWebSQLFailure) SQLState() string { return "42703" }

type malformedWebSQLFailure struct{ code string }

func (e malformedWebSQLFailure) Error() string    { return "private metadata" }
func (e malformedWebSQLFailure) SQLState() string { return e.code }

func TestWebDocumentDiagnosticsOnlyEmitFixedStageAndErrorClass(t *testing.T) {
	var observed []string
	ctx := WithWebDocumentSearchDiagnostics(context.Background(), func(stage, class string) {
		observed = append(observed, stage+":"+class)
	})
	observeWebSearchFailure(ctx, "chunk_page", syntheticWebSQLFailure{})
	observeWebSearchFailure(ctx, "retrieve", errors.New("private body and provider config"))
	require.Equal(t, []string{"chunk_page:sqlstate_42703", "retrieve:other"}, observed)
	for _, code := range []string{"secret provider config", "42a03", "4270", "427030", "42界03"} {
		observeWebSearchFailure(ctx, "retrieve", malformedWebSQLFailure{code})
		require.Equal(t, "retrieve:other", observed[len(observed)-1])
	}
}

func TestWebDocumentDiagnosticsMixedErrorChainDenialPriority(t *testing.T) {
	for _, denial := range []struct {
		name string
		err  error
	}{
		{"forbidden", access.ErrForbidden},
		{"unauthorized", access.ErrUnauthorized},
		{"filter", access.ErrDocumentFilterDenied},
	} {
		for _, cause := range []struct {
			name string
			err  error
		}{
			{"deadline", context.DeadlineExceeded}, {"canceled", context.Canceled},
		} {
			for _, canceled := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/parent_canceled_%t", denial.name, cause.name, canceled), func(t *testing.T) {
					ctx := context.Background()
					if canceled {
						current, cancel := context.WithCancel(ctx)
						cancel()
						ctx = current
					}
					var observed []string
					ctx = WithWebDocumentSearchDiagnostics(ctx, func(stage, class string) {
						observed = append(observed, stage+":"+class)
					})
					for _, mixed := range []error{
						errors.Join(denial.err, cause.err), errors.Join(cause.err, denial.err),
						fmt.Errorf("synthetic: %w; %w", denial.err, cause.err),
						fmt.Errorf("synthetic: %w; %w", cause.err, denial.err),
					} {
						observeWebSearchFailure(ctx, "rank_query", mixed)
					}
					require.Equal(t, []string{
						"rank_query:policy_denied", "rank_query:policy_denied",
						"rank_query:policy_denied", "rank_query:policy_denied",
					}, observed)
					observeWebSearchFailure(ctx, "rank_query", cause.err)
					require.Equal(t, "rank_query:context_expired", observed[len(observed)-1])
				})
			}
		}
	}
}
