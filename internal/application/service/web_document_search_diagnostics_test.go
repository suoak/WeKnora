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

func TestWebDocumentDiagnosticsOnlyEmitFixedStageAndErrorClass(t *testing.T) {
	var observed []string
	ctx := WithWebDocumentSearchDiagnostics(context.Background(), func(stage, class string) {
		observed = append(observed, stage+":"+class)
	})
	observeWebSearchFailure(ctx, "chunk_page", syntheticWebSQLFailure{})
	observeWebSearchFailure(ctx, "retrieve", errors.New("private body and provider config"))
	require.Equal(t, []string{"chunk_page:sqlstate_42703", "retrieve:other"}, observed)
}
