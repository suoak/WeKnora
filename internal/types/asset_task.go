package types

import (
	"context"
	"errors"
	"reflect"
)

// ErrAssetTaskSuperseded stops tasks admitted before a lifecycle transition.
var ErrAssetTaskSuperseded = errors.New("knowledge lifecycle task version is superseded")

// AssetTaskContext travels independently of tracing and caller audit identity.
// A legacy payload has version zero and cannot publish a restored asset.
type AssetTaskContext struct {
	LifecycleVersion int64 `json:"lifecycle_version,omitempty"`
}

// SetAssetTaskVersion stamps a server-derived lifecycle version.
func (p *AssetTaskContext) SetAssetTaskVersion(version int64) { p.LifecycleVersion = version }

type (
	assetTaskFenceKey struct{}
	assetTaskFence    struct {
		id      string
		version int64
	}
)

// WithAssetTaskFence is used only by validated task/recovery adapters. HTTP
// requests cannot create its private context key by supplying a version field.
func WithAssetTaskFence(ctx context.Context, id string, version int64) context.Context {
	return context.WithValue(ctx, assetTaskFenceKey{}, assetTaskFence{id, version})
}

// AssetTaskFence returns the exact worker snapshot, not a cleanup capability.
func AssetTaskFence(ctx context.Context) (string, int64, bool) {
	f, ok := ctx.Value(assetTaskFenceKey{}).(assetTaskFence)
	return f.id, f.version, ok
}

// StampAssetTask propagates the observed version before serializing a payload.
// Tasks without a knowledge identity are unaffected. Reflection reads only the
// identity field; lifecycle stamping never depends on telemetry being enabled.
func StampAssetTask(ctx context.Context, payload any) {
	carrier, ok := payload.(interface{ SetAssetTaskVersion(int64) })
	if !ok {
		return
	}
	v := reflect.ValueOf(payload)
	if v.Kind() != reflect.Pointer || v.IsNil() {
		return
	}
	v = v.Elem()
	if v.Kind() != reflect.Struct {
		return
	}
	id := v.FieldByName("KnowledgeID")
	if !id.IsValid() || id.Kind() != reflect.String || id.String() == "" {
		return
	}
	if taskID, version, fenced := AssetTaskFence(ctx); fenced && taskID == id.String() {
		carrier.SetAssetTaskVersion(version)
		return
	}
	if scope, ok := ctx.Value(legacyReadScopeContextKey).(*legacyReadScope); ok {
		scope.mu.Lock()
		version := scope.assetVersions[id.String()]
		scope.mu.Unlock()
		carrier.SetAssetTaskVersion(version.Version)
	}
}
