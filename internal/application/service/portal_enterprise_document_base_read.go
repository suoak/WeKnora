package service

import (
	"context"

	"github.com/Tencent/WeKnora/internal/application/access"
)

// Fixed ordinary composition only; this object authenticates no owned scope.
type portalEnterpriseDocumentBaseRead struct {
	public *access.EnterprisePublicReader
}

func (r *portalEnterpriseDocumentBaseRead) CheckEnterpriseDocumentBase(ctx context.Context, tenant uint64, kb string) error {
	if r == nil || r.public == nil {
		return access.ErrForbidden
	}
	grant, err := r.public.Authorize(ctx, kb)
	if err != nil {
		return err
	}
	if !grant.ResourceMatches(tenant, kb) {
		return access.ErrForbidden
	}
	return nil
}
