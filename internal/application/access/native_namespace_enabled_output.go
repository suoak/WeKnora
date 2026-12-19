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

// runNativeEnabledRetainedOutput performs the retained grant revalidation
// closures registered inside the active frame before the owner releases.
// Exactly one registered grant closure is admitted by the bounded profile.
func runNativeEnabledRetainedOutput(ctx context.Context, out *documentReadOutput) error {
	if out == nil {
		return nil
	}
	if err := out.matches(ctx); err != nil {
		return err
	}
	out.mu.Lock()
	checks := append([]func() error(nil), out.checks...)
	out.mu.Unlock()
	if len(checks) != 1 {
		return ErrForbidden
	}
	for _, check := range checks {
		if err := check(); err != nil {
			return err
		}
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

// outputBoundaryRollback returns a rollback that removes a single closure
// added to the original output boundary after base was observed. It is used
// only when a bounded post-registration step fails before output publication.
func outputBoundaryRollback(ctx context.Context) func() {
	out, ok := ctx.Value(documentReadOutputKey{}).(*documentReadOutput)
	if !ok || out == nil {
		return func() {}
	}
	out.mu.Lock()
	before := len(out.checks)
	out.mu.Unlock()
	return func() {
		out.mu.Lock()
		if len(out.checks) > before {
			out.checks = out.checks[:before]
		}
		out.mu.Unlock()
	}
}
