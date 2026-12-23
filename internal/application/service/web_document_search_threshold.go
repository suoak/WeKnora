package service

import (
	"context"
	"math"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
)

type webVectorThresholdKey struct{}

// Keep one request-stage policy value for rank selection and concrete bodies.
// This is the caller tenant's established retrieval setting, not a new model
// setting or a caller-selected owner tenant's preference.
func (a *webDocumentAdapters) withVectorThreshold(ctx context.Context) (context.Context, error) {
	var config *types.RetrievalConfig
	if tenant, ok := types.TenantInfoFromContext(ctx); ok {
		config = tenant.RetrievalConfig
	}
	if a.tenants != nil {
		caller := types.CallerFromContext(ctx)
		tenant, err := a.tenants.GetTenantByID(ctx, caller.TenantID)
		if err != nil {
			return nil, err
		}
		if tenant == nil || tenant.ID != caller.TenantID || tenant.Status != "active" || tenant.DeletedAt.Valid {
			return nil, access.ErrForbidden
		}
		config = tenant.RetrievalConfig
	}
	threshold := config.GetEffectiveVectorThreshold()
	if math.IsNaN(threshold) || math.IsInf(threshold, 0) || threshold < 0 || threshold > 1 {
		return nil, access.ErrForbidden
	}
	return context.WithValue(ctx, webVectorThresholdKey{}, threshold), nil
}

func webVectorThreshold(ctx context.Context) float64 {
	if value, ok := ctx.Value(webVectorThresholdKey{}).(float64); ok {
		return value
	}
	return (*types.RetrievalConfig)(nil).GetEffectiveVectorThreshold()
}
