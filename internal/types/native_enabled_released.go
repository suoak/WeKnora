package types

import (
	"context"

	"gorm.io/gorm"
)

// Enabled-only released observation validation sub-mode.
//
// The original CheckReleased contract (scratch union + PrivateKBOwner walk +
// CheckLegacyReadScope) runs after the fresh lease released the frame. On the
// enabled terminal it must run on the fresh lease's own bounded transaction
// instead of the original root handle. These types provide the exact sealed
// scratch token bound to the fresh lease marker, the original binding and the
// original+fork union; the pool's released admission accepts only this token.
type nativeEnabledReleasedToken struct {
	binding  *NativeDefaultLegacyObservationBinding
	union    nativeDefaultLegacyData
	scratch  *legacyReadScope
	frameCtx context.Context
}

type nativeEnabledReleasedTokenKey struct{}

// NativeEnabledReleasedToken is the sealed released-scratch identity. It
// carries no authority and is not reusable outside the exact fresh lease walk.
type NativeEnabledReleasedToken = nativeEnabledReleasedToken

// BuildNativeEnabledReleasedContext prepares the exact original+fork union
// scratch context for the released walk on the fresh enabled lease frame. The
// original context must carry the binding's original legacy scope; the fresh
// frame must be the enrolled enabled frame (PhaseFrame, no released marker
// yet). It never mutates the original observations.
func BuildNativeEnabledReleasedContext(frame *gorm.DB, original context.Context, b *NativeDefaultLegacyObservationBinding) (context.Context, *NativeEnabledReleasedToken, error) {
	if frame == nil || frame.Statement == nil || frame.Statement.Context == nil || original == nil || b == nil || b.original == nil || b.fork == nil {
		return nil, nil, ErrLegacySourceRestricted
	}
	if original.Value(legacyReadScopeContextKey) != b.original {
		return nil, nil, ErrLegacySourceRestricted
	}
	if err := b.Check(); err != nil {
		return nil, nil, err
	}
	frameCtx := frame.Statement.Context
	m, ok := frameCtx.Value(nativeNContextKey{}).(*nativeNMarker)
	if !ok || m == nil || m.enabled == nil || m.pool == nil || m.d1Released != nil || m.d1 != NativeWikiNamespaceD1PhaseFrame {
		return nil, nil, ErrNativeWikiNamespaceD1
	}
	b.fork.mu.Lock()
	fork := b.fork.nativeDefaultDataLocked()
	bad := b.fork.assetConflict || b.fork.excluded
	b.fork.mu.Unlock()
	if bad {
		return nil, nil, ErrLegacySourceRestricted
	}
	union, err := nativeDefaultUnion(b.originalData, fork)
	if err != nil {
		return nil, nil, err
	}
	if len(union.wiki) != 0 {
		return nil, nil, ErrNativeWikiNamespaceD1
	}
	scratch := union.scope()
	tok := &nativeEnabledReleasedToken{binding: b, union: union, scratch: scratch, frameCtx: frameCtx}
	ctx := context.WithValue(frameCtx, legacyReadScopeContextKey, scratch)
	ctx = context.WithValue(ctx, nativeEnabledReleasedTokenKey{}, tok)
	return ctx, tok, nil
}

// Binds reports whether this token was built for the exact legacy
// observation binding. Pointer identity only.
func (t *NativeEnabledReleasedToken) Binds(b *NativeDefaultLegacyObservationBinding) bool {
	return t != nil && b != nil && t.binding == b
}

// Frame returns the exact enabled fresh frame context the token was built
// against. Pointer identity only; it is not a capability.
func (t *NativeEnabledReleasedToken) Frame() context.Context {
	if t == nil {
		return nil
	}
	return t.frameCtx
}

// ScratchScope returns the private scratch legacy scope only for the fully
// matching released context; never authority, and never the original scope.
func (t *NativeEnabledReleasedToken) ScratchIs(scope any) bool {
	if t == nil || scope == nil || t.scratch == nil {
		return false
	}
	s, ok := scope.(*legacyReadScope)
	return ok && s == t.scratch
}

// NativeEnabledReleasedTokenOf returns the sealed released token on ctx, or
// nil when ctx is not an enabled released scratch context.
func NativeEnabledReleasedTokenOf(ctx context.Context) *NativeEnabledReleasedToken {
	if ctx == nil {
		return nil
	}
	tok, _ := ctx.Value(nativeEnabledReleasedTokenKey{}).(*nativeEnabledReleasedToken)
	return tok
}

// NativeEnabledReleasedTokenMatches reports whether tok was produced for the
// exact binding and frame context (pointer identity only, never values).
func NativeEnabledReleasedTokenMatches(tok *NativeEnabledReleasedToken, b *NativeDefaultLegacyObservationBinding, frameCtx context.Context) bool {
	return tok != nil && b != nil && tok.binding == b && tok.frameCtx == frameCtx && tok.scratch != nil
}

// CheckNativeEnabledReleased runs the original released walk (PrivateKBOwner
// loop, CheckLegacyReadScope and b.Check) against the fresh enabled lease
// frame using ctx produced by BuildNativeEnabledReleasedContext. Every guard
// query inside is admitted only through the token-authenticated enabled
// released call on the fresh lease transaction; the original root is never
// used and the original observations are never written.
func CheckNativeEnabledReleased(frame *gorm.DB, ctx context.Context, b *NativeDefaultLegacyObservationBinding) error {
	if frame == nil || frame.Statement == nil || frame.Statement.Context == nil || ctx == nil || b == nil {
		return ErrLegacySourceRestricted
	}
	tok := NativeEnabledReleasedTokenOf(ctx)
	if !NativeEnabledReleasedTokenMatches(tok, b, frame.Statement.Context) || ctx.Value(legacyReadScopeContextKey) != tok.scratch {
		return ErrNativeWikiNamespaceD1
	}
	if err := b.Check(); err != nil {
		return err
	}
	if len(tok.union.wiki) != 0 {
		return ErrNativeWikiNamespaceD1
	}
	if err := checkNativeEnabledReleasedMarker(frame.Statement.Context, tok); err != nil {
		return err
	}
	m, _ := frame.Statement.Context.Value(nativeNContextKey{}).(*nativeNMarker)
	copy := *m
	copy.legacy, copy.d1Origin, copy.d1Released, copy.d1ReleasedData = tok.scratch, m, b, &tok.union
	checkContext := context.WithValue(frame.Statement.Context, legacyReadScopeContextKey, tok.scratch)
	checkContext = context.WithValue(checkContext, nativeNContextKey{}, &copy)
	checkContext = context.WithValue(checkContext, nativeEnabledReleasedTokenKey{}, tok)
	check := frame.WithContext(checkContext)
	for key, binding := range tok.union.bindings {
		if key.Kind == NativeWikiNamespaceNKBRecord || key.Kind == NativeWikiNamespaceNPrivateRecord {
			owner, err := PrivateKBOwner(check, binding.KB)
			if err != nil {
				return err
			}
			if owner != binding.Owner {
				return ErrAssetTaskSuperseded
			}
		}
	}
	if err := CheckLegacyReadScope(check); err != nil {
		return err
	}
	return b.Check()
}

func checkNativeEnabledReleasedMarker(frameCtx context.Context, tok *NativeEnabledReleasedToken) error {
	m, _ := frameCtx.Value(nativeNContextKey{}).(*nativeNMarker)
	if m == nil || m.enabled == nil || m.pool == nil || m.d1Released != nil || m.d1 != NativeWikiNamespaceD1PhaseFrame {
		return ErrNativeWikiNamespaceD1
	}
	return nil
}

// nativeEnabledReleasedMarkerOK reports whether a copied N marker is an
// enabled released-scratch marker for the exact token on ctx. Ordinary
// (non-enabled) markers keep their separate Prefix/Fresh requirement.
func nativeEnabledReleasedMarkerOK(ctx context.Context, m, carrier *nativeNMarker) bool {
	if m == nil || carrier == nil || m.enabled == nil || m.d1Released == nil || m.d1Origin != carrier || m.d1 != NativeWikiNamespaceD1PhaseFrame {
		return false
	}
	return NativeEnabledReleasedTokenOf(ctx) != nil
}

// CheckNativeEnabledReleasedScalar authenticates the exact fixed scalar EXISTS
// body of the three released scalar kinds (Alive/Invalid/Denied) before the
// driver call. These bodies project a single numeric 0/1 row with no variable
// material; the pool admission pre-reserves the fixed 1024+64+8 raw / 1 row
// and 256 encoded bytes. Exact SQL text and placeholder/arg counts are
// compared against the original bodies verbatim; any other SQL on these kinds
// is refused.
func CheckNativeEnabledReleasedScalar(kind NativeWikiNamespaceD1Released, query string, argc int) bool {
	inList := func(n int) string {
		if n <= 0 {
			return ""
		}
		out := make([]byte, 0, 2*n-1)
		for i := 0; i < n; i++ {
			if i > 0 {
				out = append(out, ',')
			}
			out = append(out, '?')
		}
		return string(out)
	}
	switch kind {
	case NativeWikiNamespaceD1ReleasedAlive:
		return argc == 1 && query == `SELECT EXISTS(SELECT 1 FROM knowledge_bases WHERE id=? AND deleted_at IS NULL)`
	case NativeWikiNamespaceD1ReleasedInvalid:
		if argc <= 0 {
			return false
		}
		const head = `SELECT EXISTS(SELECT 1 FROM (
 SELECT knowledge_base_id FROM feishu_legacy_resources
 UNION SELECT knowledge_base_id FROM data_sources WHERE type IN ('feishu','feishu_drive','lark','lark_drive') OR legacy_access_state<>'unmanaged'
 ) s LEFT JOIN knowledge_bases k ON k.id=s.knowledge_base_id LEFT JOIN tenants t ON t.id=k.tenant_id
 WHERE s.knowledge_base_id IN (`
		const tail = `) AND (k.id IS NULL OR k.deleted_at IS NOT NULL OR t.id IS NULL OR t.status<>'active' OR t.deleted_at IS NOT NULL))`
		return query == head+inList(argc)+tail
	case NativeWikiNamespaceD1ReleasedDenied:
		if argc <= 0 || argc%2 != 0 {
			return false
		}
		n := argc / 2
		const head = `SELECT EXISTS(SELECT 1 FROM feishu_legacy_resources WHERE knowledge_base_id IN (`
		const mid = `) AND state IN ('hold','revoked')) OR EXISTS(SELECT 1 FROM data_sources WHERE knowledge_base_id IN (`
		const tail = `) AND legacy_access_state IN ('hold','revoked'))`
		return query == head+inList(n)+mid+inList(n)+tail
	}
	return false
}

// CheckNativeEnabledReleasedReadSQL authenticates the fixed scalar guard
// bodies executed through a released read on the enabled fresh lease.
// Only the original literal bodies are admitted; any other SQL on these read
// kinds is refused before the driver (no generic Raw allowance).
func CheckNativeEnabledReleasedReadSQL(root *gorm.DB, readKind NativeWikiNamespaceNSQL, query string, args []any) bool {
	if root == nil {
		return false
	}
	switch readKind {
	case NativeWikiNamespaceNEvaluationSQL:
		schema := evaluationSchema(root)
		if !schema.typed && !schema.history {
			return false
		}
		if len(args) != 3 {
			return false
		}
		predicate := EvaluationCorpusSQL(root, "checked_kb.id", "?", "?")
		expected := "SELECT EXISTS(SELECT 1 FROM knowledge_bases checked_kb\n WHERE checked_kb.id=? AND NOT (" + predicate + "))"
		if query != expected {
			return false
		}
		_, ok0 := args[0].(string)
		s1, ok1 := args[1].(string)
		if !ok0 || !ok1 || s1 != "" {
			return false
		}
		switch v := args[2].(type) {
		case uint64:
			return v == 0
		case int:
			return v == 0
		case int64:
			return v == 0
		}
		return false
	case NativeWikiNamespaceNRevocationSQL:
		if len(args) != 1 {
			return false
		}
		if _, ok := args[0].(string); !ok {
			return false
		}
		predicate, err := AssetSourceReadPredicate(root, "asset_source")
		if err != nil {
			return false
		}
		return query == "SELECT EXISTS(SELECT 1 FROM knowledges asset_source WHERE asset_source.id=? AND NOT ("+predicate.SQL+"))"
	case NativeWikiNamespaceNLocalSQL:
		if len(args) != 1 {
			return false
		}
		if _, ok := args[0].(string); !ok {
			return false
		}
		return query == "SELECT EXISTS(SELECT 1 FROM knowledge_bases k\nJOIN tenants t ON t.id=k.tenant_id WHERE k.id=? AND k.deleted_at IS NULL\nAND t.status='active' AND t.deleted_at IS NULL)"
	case NativeWikiNamespaceNClassificationSQL:
		const managedSQL = `EXISTS(SELECT 1 FROM feishu_legacy_resources WHERE knowledge_base_id=?)
OR EXISTS(SELECT 1 FROM data_sources WHERE knowledge_base_id=? AND
(type IN ('feishu','feishu_drive','lark','lark_drive') OR legacy_access_state<>'unmanaged'))`
		if len(args) == 5 {
			for _, a := range args {
				if _, ok := a.(string); !ok {
					return false
				}
			}
			expected := "SELECT\nEXISTS(SELECT 1 FROM knowledges WHERE id=? AND channel='feishu_personal') AS personal,\nEXISTS(SELECT 1 FROM task_pending_ops WHERE scope=? AND scope_id=?) AS exact_receipt,\n(" + managedSQL + ") AS managed"
			return query == expected
		}
		if len(args) == 2 {
			for _, a := range args {
				if _, ok := a.(string); !ok {
					return false
				}
			}
			return query == "SELECT ("+managedSQL+") AS managed"
		}
		return false
	}
	return false
}
