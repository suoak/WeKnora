package service

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestWebDocumentVectorThresholdUsesExistingTenantPolicy(t *testing.T) {
	a := &webDocumentAdapters{}
	ctx, err := a.withVectorThreshold(context.Background())
	require.NoError(t, err)
	require.Equal(t, (*types.RetrievalConfig)(nil).GetEffectiveVectorThreshold(), webVectorThreshold(ctx))
	ctx = context.WithValue(context.Background(), types.TenantInfoContextKey, &types.Tenant{
		RetrievalConfig: &types.RetrievalConfig{VectorThreshold: 0.72},
	})
	ctx, err = a.withVectorThreshold(ctx)
	require.NoError(t, err)
	require.Equal(t, 0.72, webVectorThreshold(ctx))
}
