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
	self     *nativeEnabledReleasedToken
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
	tok.self = tok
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
	return tok != nil && tok.self == tok && b != nil && tok.binding == b && tok.frameCtx == frameCtx && tok.scratch != nil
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

// releasedExpectedKBs returns the exact KB identity set of the released
// scratch union after enforcing the frozen affected/byte ceilings BEFORE any
// comparison or list allocation.
func releasedExpectedKBs(tok *NativeEnabledReleasedToken) (map[string]struct{}, bool) {
	if tok == nil || tok.scratch == nil {
		return nil, false
	}
	// Non-allocating bounds pass first: reject >4096 entries, over-long IDs
	// and over-budget bytes BEFORE any slice or map allocation.
	tok.scratch.mu.Lock()
	n := len(tok.scratch.kb)
	var bytes uint64
	ok := n <= 4096
	if ok {
		for id := range tok.scratch.kb {
			if len(id) == 0 || len(id) > 256 {
				ok = false
				break
			}
			bytes += uint64(len(id))
			if bytes > 32<<20 {
				ok = false
				break
			}
		}
	}
	if !ok {
		tok.scratch.mu.Unlock()
		return nil, false
	}
	ids := make([]string, 0, n)
	for id := range tok.scratch.kb {
		ids = append(ids, id)
	}
	tok.scratch.mu.Unlock()
	set := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		set[id] = struct{}{}
	}
	return set, true
}

func stringSliceArg(arg any) ([]string, bool) {
	switch v := arg.(type) {
	case []string:
		return v, true
	case []any:
		out := make([]string, len(v))
		for i, item := range v {
			s, ok := item.(string)
			if !ok {
				return nil, false
			}
			out[i] = s
		}
		return out, true
	}
	return nil, false
}

// releasedExactIDSet reports whether ids is a duplicate-free exact permutation
// of expected, within the frozen 4096/256 ceilings.
func releasedExactIDSet(ids []string, expected map[string]struct{}) bool {
	if len(ids) > 4096 || len(ids) != len(expected) {
		return false
	}
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if len(id) == 0 || len(id) > 256 {
			return false
		}
		if _, ok := expected[id]; !ok {
			return false
		}
		if _, dup := seen[id]; dup {
			return false
		}
		seen[id] = struct{}{}
	}
	return len(seen) == len(expected)
}

// releasedFlatExactIDSet reports whether the flat scalar args (GORM's
// expanded placeholder values) form the exact expected ID set, within the
// frozen 4096/256 ceilings and without duplicate entries.
func releasedFlatExactIDSet(args []any, expected map[string]struct{}) bool {
	if len(args) != len(expected) || len(args) > 4096 {
		return false
	}
	seen := make(map[string]struct{}, len(args))
	for _, arg := range args {
		id, ok := arg.(string)
		if !ok || len(id) == 0 || len(id) > 256 {
			return false
		}
		if _, ok := expected[id]; !ok {
			return false
		}
		if _, dup := seen[id]; dup {
			return false
		}
		seen[id] = struct{}{}
	}
	return len(seen) == len(expected)
}

// CheckNativeEnabledReleasedScalar authenticates the exact fixed scalar EXISTS
// body of the three released scalar kinds (Alive/Invalid/Denied) before the
// driver call, including the bound argument values. These bodies project a
// single numeric 0/1 row with no variable material; the pool admission
// pre-reserves the fixed 1024+64+8 raw / 1 row and 256 encoded bytes. Exact
// SQL text and the bound identities are compared against the original bodies
// and the released call's own id/kb/union set; any other SQL or mismatched
// identity is refused.
func CheckNativeEnabledReleasedScalar(tok *NativeEnabledReleasedToken, kind NativeWikiNamespaceD1Released, id, kb string, query string, args []any) bool {
	inList := func(n int) string {
		if n <= 0 || n > 4096 {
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
	if tok == nil {
		return false
	}
	switch kind {
	case NativeWikiNamespaceD1ReleasedAlive:
		if len(args) != 1 {
			return false
		}
		v, ok := args[0].(string)
		if !ok || v != kb || len(kb) == 0 || len(kb) > 256 {
			return false
		}
		return query == `SELECT EXISTS(SELECT 1 FROM knowledge_bases WHERE id=? AND deleted_at IS NULL)`
	case NativeWikiNamespaceD1ReleasedInvalid:
		// GORM expands `IN ?` with a []string into one placeholder per element,
		// so QueryContext receives the flat scalar IDs as separate args.
		expected, ok := releasedExpectedKBs(tok)
		if !ok || !releasedFlatExactIDSet(args, expected) {
			return false
		}
		const head = `SELECT EXISTS(SELECT 1 FROM (
 SELECT knowledge_base_id FROM feishu_legacy_resources
 UNION SELECT knowledge_base_id FROM data_sources WHERE type IN ('feishu','feishu_drive','lark','lark_drive') OR legacy_access_state<>'unmanaged'
 ) s LEFT JOIN knowledge_bases k ON k.id=s.knowledge_base_id LEFT JOIN tenants t ON t.id=k.tenant_id
 WHERE s.knowledge_base_id IN (`
		const tail = `) AND (k.id IS NULL OR k.deleted_at IS NOT NULL OR t.id IS NULL OR t.status<>'active' OR t.deleted_at IS NOT NULL))`
		return query == head+inList(len(args))+tail
	case NativeWikiNamespaceD1ReleasedDenied:
		// Two `IN ?` halves flatten to 2*len(expected) scalar args; each half
		// must be the exact expected ID set.
		expected, ok := releasedExpectedKBs(tok)
		if !ok {
			return false
		}
		n := len(expected)
		if n == 0 || len(args) != 2*n {
			return false
		}
		if !releasedFlatExactIDSet(args[:n], expected) || !releasedFlatExactIDSet(args[n:], expected) {
			return false
		}
		const head = `SELECT EXISTS(SELECT 1 FROM feishu_legacy_resources WHERE knowledge_base_id IN (`
		const mid = `) AND state IN ('hold','revoked')) OR EXISTS(SELECT 1 FROM data_sources WHERE knowledge_base_id IN (`
		const tail = `) AND legacy_access_state IN ('hold','revoked'))`
		return query == head+inList(n)+mid+inList(n)+tail
	}
	return false
}

// CheckNativeEnabledReleasedReadSQL authenticates the fixed scalar guard
// bodies executed through a released read on the enabled fresh lease,
// including the bound identities against the released call's own id/kb and
// the executing context's original policy values. Only the original literal
// bodies with their exact original bound values are admitted; any other SQL or
// different bound value is refused before the driver (no generic Raw
// allowance).
func CheckNativeEnabledReleasedReadSQL(ctx context.Context, root *gorm.DB, tok *NativeEnabledReleasedToken, readKind NativeWikiNamespaceNSQL, callID, callKB string, query string, args []any) bool {
	if ctx == nil || root == nil || tok == nil || callKB == "" || len(callKB) > 256 || len(callID) > 256 {
		return false
	}
	stringArg := func(arg any) (string, bool) {
		s, ok := arg.(string)
		return s, ok
	}
	tenantArg := func(arg any) (uint64, bool) {
		switch v := arg.(type) {
		case uint64:
			return v, true
		case int64:
			if v < 0 {
				return 0, false
			}
			return uint64(v), true
		case int:
			if v < 0 {
				return 0, false
			}
			return uint64(v), true
		}
		return 0, false
	}
	placeholders := func(n int) string {
		if n <= 0 {
			return ""
		}
		out := make([]byte, 0, 2*n-1)
		for k := 0; k < n; k++ {
			if k > 0 {
				out = append(out, ',')
			}
			out = append(out, '?')
		}
		return string(out)
	}
	switch readKind {
	case NativeWikiNamespaceNEvaluationSQL:
		schema := evaluationSchema(root)
		if !schema.typed && !schema.history || len(args) != 3 {
			return false
		}
		kb, ok := stringArg(args[0])
		if !ok || kb != callKB {
			return false
		}
		allowed, ok := stringArg(args[1])
		if !ok {
			return false
		}
		tenant, ok := tenantArg(args[2])
		if !ok {
			return false
		}
		// Compare against the actual original evaluation access policy bound
		// in the executing context, never an invented restriction.
		wantTenant, wantKB := EvaluationCorpusAccess(ctx)
		if allowed != wantKB || tenant != wantTenant {
			return false
		}
		predicate := EvaluationCorpusSQL(root, "checked_kb.id", "?", "?")
		expected := "SELECT EXISTS(SELECT 1 FROM knowledge_bases checked_kb\n WHERE checked_kb.id=? AND NOT (" + predicate + "))"
		return query == expected
	case NativeWikiNamespaceNRevocationSQL:
		if len(args) != 1 {
			return false
		}
		id, ok := stringArg(args[0])
		if !ok || callID == "" || id != callID {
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
		kb, ok := stringArg(args[0])
		if !ok || kb != callKB {
			return false
		}
		return query == "SELECT EXISTS(SELECT 1 FROM knowledge_bases k\nJOIN tenants t ON t.id=k.tenant_id WHERE k.id=? AND k.deleted_at IS NULL\nAND t.status='active' AND t.deleted_at IS NULL)"
	case NativeWikiNamespaceNClassificationSQL:
		const managedSQL = `EXISTS(SELECT 1 FROM feishu_legacy_resources WHERE knowledge_base_id=?)
OR EXISTS(SELECT 1 FROM data_sources WHERE knowledge_base_id=? AND
(type IN ('feishu','feishu_drive','lark','lark_drive') OR legacy_access_state<>'unmanaged'))`
		if len(args) == 5 {
			id0, ok0 := stringArg(args[0])
			scope0, ok1 := stringArg(args[1])
			id2, ok2 := stringArg(args[2])
			kb3, ok3 := stringArg(args[3])
			kb4, ok4 := stringArg(args[4])
			if !ok0 || !ok1 || !ok2 || !ok3 || !ok4 || callID == "" || id0 != callID || scope0 != PersonalExactReceiptScope || id2 != callID || kb3 != callKB || kb4 != callKB {
				return false
			}
			expected := "SELECT\nEXISTS(SELECT 1 FROM knowledges WHERE id=? AND channel='feishu_personal') AS personal,\nEXISTS(SELECT 1 FROM task_pending_ops WHERE scope=? AND scope_id=?) AS exact_receipt,\n(" + managedSQL + ") AS managed"
			return query == expected
		}
		if len(args) == 2 {
			kb0, ok0 := stringArg(args[0])
			kb1, ok1 := stringArg(args[1])
			if !ok0 || !ok1 || kb0 != callKB || kb1 != callKB {
				return false
			}
			return query == "SELECT ("+managedSQL+") AS managed"
		}
		return false
	case NativeWikiNamespaceNDeniedSQL:
		if callID != "" {
			if len(args) != 4 {
				return false
			}
			kb0, ok0 := stringArg(args[0])
			id1, ok1 := stringArg(args[1])
			id2, ok2 := stringArg(args[2])
			kb3, ok3 := stringArg(args[3])
			if !ok0 || !ok1 || !ok2 || !ok3 || kb0 != callKB || id1 != callID || id2 != callID || kb3 != callKB {
				return false
			}
			const body = `SELECT
 EXISTS(SELECT 1 FROM feishu_legacy_resources
 WHERE knowledge_base_id=? AND knowledge_id=? AND state IN ('hold','revoked'))
 OR EXISTS(SELECT 1 FROM data_sources d JOIN knowledges k ON k.metadata->>'datasource_id'=d.id
 WHERE k.id=? AND d.knowledge_base_id=? AND d.deleted_at IS NULL AND d.legacy_access_state='revoked')`
			return query == body
		}
		// Whole-KB denied: kbID, WorkspaceWebReadTenant, kbID, then the
		// sourceStates IN ? values (flattened by GORM, one placeholder each).
		wantTenant := WorkspaceWebReadTenant(ctx)
		states := []string{"hold", "revoked"}
		if wantTenant != 0 {
			states = []string{"revoked"}
		}
		if len(args) != 3+len(states) {
			return false
		}
		kb0, ok0 := stringArg(args[0])
		boundTenant, ok1 := tenantArg(args[1])
		kb2, ok2 := stringArg(args[2])
		if !ok0 || !ok1 || !ok2 || kb0 != callKB || kb2 != callKB || boundTenant != wantTenant {
			return false
		}
		for k := range states {
			v, ok := stringArg(args[3+k])
			if !ok || v != states[k] {
				return false
			}
		}
		const head = "SELECT EXISTS(SELECT 1 FROM feishu_legacy_resources lr\nWHERE knowledge_base_id=? AND state IN ('hold','revoked')\n AND (?=0 OR EXISTS(SELECT 1 FROM knowledges existing_doc\n WHERE existing_doc.id=lr.knowledge_id AND existing_doc.deleted_at IS NULL)))\n OR EXISTS(SELECT 1 FROM data_sources WHERE knowledge_base_id=? AND legacy_access_state IN ("
		const tail = "))"
		return query == head+placeholders(len(states))+tail
	}
	return false
}
