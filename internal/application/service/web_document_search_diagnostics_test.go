package service

import (
	"context"
	"errors"
	"testing"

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
