package access

import (
	"context"
	"reflect"

	"github.com/Tencent/WeKnora/internal/types"
)

type webTextCanonicalKey struct{}

// WebTextCanonicalBindingRequired is a restriction on member/shared text
// contexts. It never issues a profile or authenticates a retrieval engine.
func WebTextCanonicalBindingRequired(ctx context.Context) bool {
	return ctx != nil && ctx.Value(webTextTargetKey{}) != nil
}

// WebTextCanonicalProfile is issued only at a native driver boundary for a
// live member/shared target and that driver's exact policy-store namespace.
// Its zero value grants nothing. Public and MCP grants cannot mint this type.
type WebTextCanonicalProfile struct {
	target    *WebTextTarget
	namespace any
}

// BindWebTextCanonicalProfile binds a live sealed target to the native driver namespace.
func BindWebTextCanonicalProfile(ctx context.Context, namespace any) (context.Context, error) {
	value := ctx.Value(webTextTargetKey{})
	if value == nil {
		if ctx.Value(webTextCanonicalKey{}) != nil {
			return nil, ErrDocumentFilterDenied
		}
		return ctx, nil
	}
	target, ok := value.(*WebTextTarget)
	if !ok || target == nil || target.public != nil || target.member == nil && target.shared == nil {
		return nil, ErrDocumentFilterDenied
	}
	source, ok := target.store.(interface{ WebTextReadNamespace() any })
	if !ok || namespace == nil {
		return nil, ErrDocumentFilterDenied
	}
	expected := source.WebTextReadNamespace()
	if expected == nil || !reflect.TypeOf(expected).Comparable() || expected != namespace {
		return nil, ErrDocumentFilterDenied
	}
	if err := target.Revalidate(ctx); err != nil {
		return nil, err
	}
	active, ok := types.TenantIDFromContext(ctx)
	if !ok || active != target.descriptor.TenantID {
		return nil, ErrDocumentFilterDenied
	}
	return context.WithValue(ctx, webTextCanonicalKey{}, &WebTextCanonicalProfile{target, namespace}), nil
}

// WebTextCanonicalProfileFromContext returns only the sealed native binding.
// A scoped request missing its native binding is a refusal, never a default.
func WebTextCanonicalProfileFromContext(ctx context.Context) (*WebTextCanonicalProfile, error) {
	value := ctx.Value(webTextCanonicalKey{})
	if value == nil {
		if ctx.Value(webTextTargetKey{}) != nil {
			return nil, ErrDocumentFilterDenied
		}
		return nil, nil
	}
	profile, ok := value.(*WebTextCanonicalProfile)
	if !ok || profile == nil || profile.target == nil || profile.namespace == nil ||
		ctx.Value(webTextTargetKey{}) != profile.target || profile.target.public != nil {
		return nil, ErrDocumentFilterDenied
	}
	if err := profile.target.Revalidate(ctx); err != nil {
		return nil, err
	}
	active, ok := types.TenantIDFromContext(ctx)
	if !ok || active != profile.target.descriptor.TenantID {
		return nil, ErrDocumentFilterDenied
	}
	source, ok := profile.target.store.(interface{ WebTextReadNamespace() any })
	if !ok {
		return nil, ErrDocumentFilterDenied
	}
	expected := source.WebTextReadNamespace()
	if expected == nil || !reflect.TypeOf(expected).Comparable() || expected != profile.namespace {
		return nil, ErrDocumentFilterDenied
	}
	return profile, nil
}
