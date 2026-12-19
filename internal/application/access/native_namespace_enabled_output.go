package access

import (
	"context"
	"reflect"
	"sync"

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

type nativeEnabledRetainedToken struct{}

// retainOriginalEnabledGrant revalidates the fresh original-root grant
// immediately (the same RetainForOutput immediate check) and appends one
// owned closure under the exact output boundary object. The owned closure
// revalidates once under the same remaining parent deadline and then
// releases the parent timer. Removal targets only the exact token.
func retainOriginalEnabledGrant(ctx context.Context, grant NativeEnabledOriginalRetain, release func()) (*nativeEnabledRetainedToken, func(), error) {
	if grant == nil {
		return nil, nil, ErrForbidden
	}
	if err := grant.Revalidate(ctx); err != nil {
		return nil, nil, err
	}
	out, _ := ctx.Value(documentReadOutputKey{}).(*documentReadOutput)
	if out == nil {
		return nil, nil, nil
	}
	if out.matches(ctx) != nil {
		return nil, nil, ErrUnauthorized
	}
	token := &nativeEnabledRetainedToken{}
	once := true
	check := func() error {
		if once {
			once = false
			if release != nil {
				defer release()
			}
		}
		return grant.Revalidate(ctx)
	}
	out.mu.Lock()
	out.owned = append(out.owned, nativeEnabledOwnedCheck{token: token, check: check})
	out.mu.Unlock()
	remove := func() {
		out.mu.Lock()
		for i := range out.owned {
			if out.owned[i].token == token {
				out.owned = append(out.owned[:i], out.owned[i+1:]...)
				break
			}
		}
		out.mu.Unlock()
	}
	return token, remove, nil
}

// NativeEnabledOriginalRetain is the minimal opaque original-root grant
// surface: immediate revalidation and the final revalidation closure.
type NativeEnabledOriginalRetain interface {
	Revalidate(context.Context) error
}
