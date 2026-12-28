package types

import "context"

type reparseIdentityKey struct{}

// WithReparseIdentity narrows a processing lookup to ownership columns.
func WithReparseIdentity(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, reparseIdentityKey{}, id)
}

// IsReparseIdentity reports whether the context requests an identity-only lookup for id.
func IsReparseIdentity(ctx context.Context, id string) bool {
	return id != "" && ctx.Value(reparseIdentityKey{}) == id
}

// ReparseWorkCheck contains advisory metadata observations, never admission.
// Each field is independently unknown when its evidence cannot be read.
type ReparseWorkCheck struct {
	Normal     string `json:"normal_work"`
	Source     string `json:"kb_source_block"`
	Generation string `json:"generation"`
	Settlement string `json:"cleanup_settlement"`
}
