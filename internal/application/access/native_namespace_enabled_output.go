package access

import (
	"context"
	"reflect"
	"sync"
	"sync/atomic"

	"github.com/Tencent/WeKnora/internal/types"
)

// PlainObservation copies only the values of one server-issued document read
// grant. It is evidence for consistency comparison between the active frame
// and a fresh original-root grant; it is never authority, a reusable grant or
// a receipt capability.
func (g *DocumentReadGrant) PlainObservation() types.NativeEnabledDocumentObservation {
	if g == nil {
		return types.NativeEnabledDocumentObservation{}
	}
	var credential *types.TenantAPIKeyScope
	if g.credentialContext != nil {
		copy := *g.credentialContext
		copy.KnowledgeBaseIDs = append(types.StringArray(nil), copy.KnowledgeBaseIDs...)
		copy.Capabilities = append(types.StringArray(nil), copy.Capabilities...)
		credential = &copy
	}
	return types.NativeEnabledDocumentObservation{
		Public: g.public, User: g.user, Key: g.key, Tenant: g.tenant, KB: g.kb, Document: g.document,
		Operation: g.operation, Caller: g.caller, CredentialContext: credential,
		Snapshot: g.snapshot, Subject: g.subject,
	}
}

// NativeEnabledObservationMatches compares the complete plain observation
// fields of two distinct grants. Snapshot epoch is a computation discriminator
// and is excluded by the existing samePortalSnapshot helper; every policy,
// credential, subject, document and caller value is compared.
func NativeEnabledObservationMatches(a, b types.NativeEnabledDocumentObservation) bool {
	return a.Public == b.Public && a.User == b.User && a.Key == b.Key && a.Tenant == b.Tenant &&
		a.KB == b.KB && a.Document == b.Document && a.Operation == b.Operation &&
		a.Caller == b.Caller && reflect.DeepEqual(a.CredentialContext, b.CredentialContext) &&
		samePortalSnapshot(a.Snapshot, b.Snapshot) && reflect.DeepEqual(a.Subject, b.Subject)
}

func cloneNormalizedCredential(scope *types.TenantAPIKeyScope) *types.TenantAPIKeyScope {
	if scope == nil {
		return nil
	}
	copy := *scope
	copy.KnowledgeBaseIDs = append(types.StringArray(nil), copy.KnowledgeBaseIDs...)
	copy.Capabilities = append(types.StringArray(nil), copy.Capabilities...)
	return &copy
}

// forkNativeEnabledOutput keeps any existing original output boundary free of
// frame-bound revalidation closures. When the incoming context has an output
// boundary it must already match this caller and have no prior closures; the
// frame receives an independent object with the same principal/caller/
// credential. Without a boundary (direct service callers) the context is
// unchanged and the immediate RetainForOutput revalidation still runs.
func forkNativeEnabledOutput(ctx context.Context) (context.Context, *documentReadOutput, error) {
	out, ok := ctx.Value(documentReadOutputKey{}).(*documentReadOutput)
	if !ok {
		return ctx, nil, nil
	}
	if out == nil || out.matches(ctx) != nil {
		return nil, nil, ErrUnauthorized
	}
	out.mu.Lock()
	checks := len(out.checks)
	out.mu.Unlock()
	if checks != 0 {
		return nil, nil, ErrForbidden
	}
	frame := &documentReadOutput{principal: out.principal, caller: out.caller, credential: cloneNormalizedCredential(out.credential)}
	return context.WithValue(ctx, documentReadOutputKey{}, frame), frame, nil
}

// checkNativeEnabledRetainedOutput verifies the exact retained grant
// registration inside the active frame after RetainForOutput's immediate
// revalidation. The registered closure revalidates later at final output; it
// is never invoked again inside the frame and is never copied outward.
func checkNativeEnabledRetainedOutput(ctx context.Context, out *documentReadOutput) error {
	if out == nil {
		return nil
	}
	if err := out.matches(ctx); err != nil {
		return err
	}
	out.mu.Lock()
	checks := len(out.checks)
	out.mu.Unlock()
	if checks != 1 {
		return ErrForbidden
	}
	return nil
}

// The frame's exact active receipt: the plain observation of the single grant
// issued by the frame's own enabled core. A private context sink is consulted
// only by the fixed service core through CaptureNativeEnabledGrant; it never
// holds a grant, DB handle, callback or authority.
type nativeEnabledGrantSink struct {
	mu    sync.Mutex
	obs   types.NativeEnabledDocumentObservation
	grant *DocumentReadGrant
	set   bool
	err   error
}

type nativeEnabledGrantSinkKey struct{}

func withNativeEnabledGrantSink(ctx context.Context) (context.Context, *nativeEnabledGrantSink) {
	sink := &nativeEnabledGrantSink{}
	return context.WithValue(ctx, nativeEnabledGrantSinkKey{}, sink), sink
}

// CaptureNativeEnabledGrant records the plain observation of one issue from
// the enabled frame core, or from the fresh original-root reauthorization.
// Ordinary contexts have no sink and keep their exact original behavior; a
// second issue or a non-read operation is refused.
func CaptureNativeEnabledGrant(ctx context.Context, grant *DocumentReadGrant) error {
	if ctx == nil {
		return nil
	}
	sink, ok := ctx.Value(nativeEnabledGrantSinkKey{}).(*nativeEnabledGrantSink)
	if !ok || sink == nil {
		return nil
	}
	if grant == nil || grant.operation != types.DocumentRead {
		return ErrForbidden
	}
	obs := grant.PlainObservation()
	sink.mu.Lock()
	defer sink.mu.Unlock()
	if sink.set {
		sink.err = ErrForbidden
		return ErrForbidden
	}
	sink.obs, sink.grant, sink.set = obs, grant, true
	return nil
}

func (s *nativeEnabledGrantSink) observation() (types.NativeEnabledDocumentObservation, error) {
	if s == nil {
		return types.NativeEnabledDocumentObservation{}, ErrForbidden
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return types.NativeEnabledDocumentObservation{}, s.err
	}
	if !s.set {
		return types.NativeEnabledDocumentObservation{}, ErrForbidden
	}
	return s.obs, nil
}

// retireKey replaces RetainForOutput on the captured frame grant with a
// refusal so a frame-bound closure can never be published to the original
// boundary. Access owns and keeps the grant until the read returns.
func (s *nativeEnabledGrantSink) retireKey() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.grant != nil {
		s.grant.reader = nil
		s.grant = nil
	}
	s.mu.Unlock()
}


// originalEnabledOutput returns the original context's output boundary
// object, or nil when this is a direct service caller without one.
func originalEnabledOutput(ctx context.Context) *documentReadOutput {
	out, _ := ctx.Value(documentReadOutputKey{}).(*documentReadOutput)
	return out
}

// restoreNativeEnabledOutput restores the original boundary object onto a
// context derived from it (for example the legacy fork context) without
// changing any other identity. orig may be nil for direct service callers.
func restoreNativeEnabledOutput(ctx context.Context, orig *documentReadOutput) context.Context {
	if orig == nil {
		return ctx
	}
	return context.WithValue(ctx, documentReadOutputKey{}, orig)
}

// nativeEnabledOwnedCheck is a retained revalidation closure with an exact
// unique token. Removal targets only the token, never a saved slice length,
// so preexisting or concurrent unrelated checks are preserved.
type nativeEnabledOwnedCheck struct {
	token *nativeEnabledRetainedToken
	check func() error
}

// snapshotOwnedLocked captures the exact owned-list generation and entries.
// Any concurrent append/removal increments ownedGen so a commit prepared
// against a stale snapshot must refuse instead of overwriting.
func (out *documentReadOutput) snapshotOwnedLocked() (uint64, []nativeEnabledOwnedCheck) {
	return out.ownedGen, append([]nativeEnabledOwnedCheck(nil), out.owned...)
}

// Non-zero size so distinct token allocations have distinct addresses and
// exact-token comparison cannot alias.
type nativeEnabledRetainedToken struct{ _ byte }

// nativeEnabledPreparedRetained is an unpublished retained check. It is
// validated by prepareNativeEnabledRetainedOutput, then published ONLY inside
// commitNativeEnabledRetainedOutput, which keeps the output boundary mutex
// held across publication, legacy observation apply and finish, so the
// finalizer can never snapshot the check before both observations are
// committed. State flags are atomic and guard against reuse/panic paths.
type nativeEnabledPreparedRetained struct {
	grant     NativeEnabledOriginalRetain
	ctx       context.Context
	release   func()
	committing atomic.Bool
	published atomic.Bool
	consumed  atomic.Bool
}

// PrepareNativeEnabledRetainedOutput validates the fresh original-root grant
// immediately (the same RetainForOutput immediate revalidation) without
// touching the original output boundary. Publication and legacy commit happen
// together in commitNativeEnabledRetainedOutput.
func prepareNativeEnabledRetainedOutput(ctx context.Context, grant NativeEnabledOriginalRetain, release func()) (*nativeEnabledPreparedRetained, error) {
	if grant == nil {
		return nil, ErrForbidden
	}
	if err := grant.Revalidate(ctx); err != nil {
		return nil, err
	}
	if out, ok := ctx.Value(documentReadOutputKey{}).(*documentReadOutput); ok && out != nil {
		if out.matches(ctx) != nil {
			return nil, ErrUnauthorized
		}
	}
	return &nativeEnabledPreparedRetained{grant: grant, ctx: ctx, release: release}, nil
}

// newPreparedRetainedOutput wraps a retained grant whose immediate
// revalidation was already performed by the caller on a bounded lease. It
// validates only the boundary identity and returns an unpublished prepared
// check for the atomic commit section.
func newPreparedRetainedOutput(ctx context.Context, grant NativeEnabledOriginalRetain, release func()) (*nativeEnabledPreparedRetained, error) {
	if grant == nil {
		return nil, ErrForbidden
	}
	if out, ok := ctx.Value(documentReadOutputKey{}).(*documentReadOutput); ok && out != nil {
		if out.matches(ctx) != nil {
			return nil, ErrUnauthorized
		}
	}
	return &nativeEnabledPreparedRetained{grant: grant, ctx: ctx, release: release}, nil
}

// commitNativeEnabledRetainedOutput publishes the prepared retained check and
// commits the prepared legacy observation merge as one critical section under
// the output boundary mutex (when present). Lock order: out.mu ->
// legacy/release. No reauth, SQL, callback or wait runs while locked; the
// check closure only runs later in the finalizer after the lock is dropped.
// On panic/error before completion only this exact operation's token is
// removed (while still holding the lock), legacy is aborted if not applied,
// and the mutex is released exactly once.
func commitNativeEnabledRetainedOutput(ctx context.Context, prepared *nativeEnabledPreparedRetained, legacy *types.NativeDefaultLegacyPreparedMerge) (err error) {
	if prepared == nil || legacy == nil || prepared.grant == nil || ctx == nil {
		return ErrForbidden
	}
	// Validate the exact prepared legacy binding before anything is touched:
	// access may commit only a locked, unapplied prepared merge.
	if !legacy.PreparedLocked() {
		return ErrForbidden
	}
	// Exact one-use commit reservation: a concurrent or repeated commit
	// (including a second finalizer) is refused before acquiring any lock.
	if !prepared.committing.CompareAndSwap(false, true) {
		return ErrForbidden
	}
	// A second commit over the same prepared legacy value is refused by the
	// legacy's own mutex-guarded state before any original lock is touched.
	legacyClaim := legacy.ClaimPrepared()
	if !legacyClaim {
		return ErrForbidden
	}
	// Test-only synchronization point after the exclusive claim and before
	// the commit barrier; nil in production.
	if nativeEnabledCommitBarrier != nil {
		nativeEnabledCommitBarrier("claimed")
	}
	out, _ := ctx.Value(documentReadOutputKey{}).(*documentReadOutput)
	var token *nativeEnabledRetainedToken
	if out != nil {
		token = &nativeEnabledRetainedToken{}
	}
	grant, gctx, release := prepared.grant, prepared.ctx, prepared.release
	check := func() error {
		if prepared.consumed.CompareAndSwap(false, true) && release != nil {
			defer release()
		}
		return grant.Revalidate(gctx)
	}
	// All validation and owned-check capacity allocation happen BEFORE either
	// mutex is held, so the locked assignment window performs no allocation
	// and no failing operation: legacy.ApplyPrepared and
	// legacy.FinishPrepared are fixed non-failing commit assignments.
	if err = ctx.Err(); err != nil {
		return err
	}
	var preparedOwned []nativeEnabledOwnedCheck
	var snapshotGen uint64
	var snapshotEntries []nativeEnabledOwnedCheck
	if out != nil {
		if out.matches(ctx) != nil {
			return ErrUnauthorized
		}
		out.mu.Lock()
		gen, entries := out.snapshotOwnedLocked()
		out.mu.Unlock()
		snapshotGen, snapshotEntries = gen, entries
		preparedOwned = make([]nativeEnabledOwnedCheck, len(entries), len(entries)+1)
		copy(preparedOwned, entries)
		preparedOwned = append(preparedOwned, nativeEnabledOwnedCheck{token: token, check: check})
	}
	// Commit section. Lock order: local legacy reservation mutex (held by
	// PrepareNativeNamespaceLegacyMerge) -> output boundary mutex. No other
	// path acquires output.mu then legacy.mu.
	if out != nil {
		out.mu.Lock()
		defer out.mu.Unlock()
		if out.matches(ctx) != nil {
			return ErrUnauthorized
		}
		if err = ctx.Err(); err != nil {
			return err
		}
		// Re-validate the owned-list version and entries under the lock: a
		// concurrent unrelated retention/removal refuses the commit instead of
		// silently overwriting it. The owner may retry preparation outside the
		// critical section with the same parent/caps.
		if out.ownedGen != snapshotGen || len(out.owned) != len(snapshotEntries) {
			return ErrNativeWikiNamespaceBusy
		}
		for i := range snapshotEntries {
			if out.owned[i].token != snapshotEntries[i].token {
				return ErrNativeWikiNamespaceBusy
			}
		}
		out.owned = preparedOwned
		out.ownedGen++
	}
	// From here the fixed non-failing assignments run. If an unexpected panic
	// occurs after ApplyPrepared, the deferred handler restores the original
	// observation maps and releases the legacy lock.
	if nativeEnabledCommitBarrier != nil {
		nativeEnabledCommitBarrier("pre-publish")
	}
	applied := false
	finished := false
	defer func() {
		value := recover()
		if value != nil {
			if !finished {
				// Before FinishPrepared the merge is not committed; restore the
				// original maps and native version stamp and release the lock.
				legacy.AbortCommittedPrepared()
				// The result never committed, so the check is not published.
				if out != nil && token != nil {
					for i := range out.owned {
						if out.owned[i].token == token {
							out.owned = append(out.owned[:i], out.owned[i+1:]...)
							out.ownedGen++
							break
						}
					}
				}
			}
			// Once FinishPrepared committed the merge, never remove the check
			// or the observations: the committed state stays coherent.
			_ = applied
			panic(value)
		}
	}()
	legacy.ApplyPrepared()
	applied = true
	legacy.FinishPrepared()
	finished = true
	prepared.consumed.Store(true)
	prepared.published.Store(true)
	if out == nil && release != nil {
		release()
	}
	return nil
}

// Test-only barrier observed by concurrent commit/finalizer controls; nil in
// production.
var nativeEnabledCommitBarrier func(stage string)

// NativeEnabledOriginalRetain is the minimal opaque original-root grant
// surface: immediate revalidation and the final revalidation closure.
type NativeEnabledOriginalRetain interface {
	Revalidate(context.Context) error
}
