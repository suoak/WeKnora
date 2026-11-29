package access

import (
	"context"
	"errors"
	"reflect"

	"github.com/Tencent/WeKnora/internal/types"
)

type portalSetProofKey struct{}

// ErrPortalSetProofCapacity asks the caller to use the original complete
// per-KB proof path. A bounded optimization must not reduce authorized scope.
var ErrPortalSetProofCapacity = errors.New("portal set proof capacity exceeded")

// WithPortalSetProof enables the operator-controlled set-proof experiment. It
// is an in-process option; it is never derived from request headers or arguments.
func WithPortalSetProof(ctx context.Context) context.Context {
	return context.WithValue(ctx, portalSetProofKey{}, true)
}

// RevalidatePortalTargets starts a NEW output boundary. The candidate phase is
// unconditionally discarded, including for the control arm. Optional bulk
// metadata is obtained live here and only consumed by the original evaluators.
// This function returns no context or facts which could outlive this boundary.
func RevalidatePortalTargets(ctx context.Context, targets []*PortalKBTarget) error {
	ctx = WithPortalSnapshotReads(WithoutPortalSnapshotReads(ctx))
	enabled, _ := ctx.Value(portalSetProofKey{}).(bool)
	if enabled && len(targets) > 0 && len(targets) <= 128 {
		first := targets[0]
		if first == nil || first.resolver == nil {
			return ErrForbidden
		}
		r := first.resolver
		loader, supported := r.Store.(interface {
			LoadPublishedDocumentReadSnapshots(
				context.Context, string, uint64, []string,
			) (map[string]*types.EnterpriseReadSnapshot, error)
		})
		if supported && r.PublishedDefaults {
			ids := make([]string, 0, len(targets))
			for _, t := range targets {
				if t == nil || t.resolver != r {
					return ErrForbidden
				}
				if t.principal != first.principal || !reflect.DeepEqual(t.caller, types.CallerFromContext(ctx)) ||
					!reflect.DeepEqual(t.credential, normalizedReadCredential(ctx)) {
					return ErrUnauthorized
				}
				ids = append(ids, t.descriptor.ID)
			}
			key := normalizedReadCredential(ctx)
			if key == nil {
				return ErrUnauthorized
			}
			// Use the current identity, never an identity supplied by the loader.
			p, ok := ctx.Value(types.PrincipalContextKey).(types.Principal)
			if !ok || p != first.principal {
				return ErrUnauthorized
			}
			facts, err := loader.LoadPublishedDocumentReadSnapshots(ctx, p.ID, key.KeyID, ids)
			if err != nil && !errors.Is(err, ErrPortalSetProofCapacity) {
				return err
			}
			if err == nil {
				for _, id := range ids {
					s := facts[id]
					if s == nil || s.UserID != p.ID || s.KBID != id {
						return ErrForbidden
					}
					load := func() (*types.EnterpriseReadSnapshot, error) { return s, nil }
					if _, err := ReadPortalSnapshot(ctx, r.Store, p.ID, key.KeyID, id, false, true, load); err != nil {
						return err
					}
				}
			}
		}
	}
	for _, t := range targets {
		if err := t.Revalidate(ctx); err != nil {
			return err
		}
	}
	return nil
}
