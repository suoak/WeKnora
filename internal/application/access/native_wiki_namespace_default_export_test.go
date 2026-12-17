package access

import (
	"context"
	"errors"
	"time"

	"github.com/Tencent/WeKnora/internal/types"

	"gorm.io/gorm"
)

// Test binary only. Production exposes no constructor, active-context getter,
// frame getter, namespace receipt, source issuer or presentation consumer.
type NativeWikiN1ForTest struct {
	op *nativeDefaultNamespaceOperation
}

func NewNativeWikiN1ForTest(db *gorm.DB, ctx context.Context, kb string, ids []string) (*NativeWikiN1ForTest, error) {
	op, err := prepareNativeDefaultWebNamespace(ctx, db, nativeDefaultNamespaceRequest{kb, ids})
	if op == nil {
		return nil, err
	}
	return &NativeWikiN1ForTest{op}, err
}
func (h *NativeWikiN1ForTest) Check() error             { return h.op.checkNamespace() }
func (h *NativeWikiN1ForTest) Complete() error          { return h.op.completeNamespace() }
func (h *NativeWikiN1ForTest) Abort(cause error) error  { return h.op.abort(cause) }
func (h *NativeWikiN1ForTest) Context() context.Context { return h.op.activeContext }
func (h *NativeWikiN1ForTest) Frame() *gorm.DB {
	if h.op.owner == nil {
		return nil
	}
	return h.op.owner.frame
}
func (h *NativeWikiN1ForTest) Documents() WebDocumentLookup { return h.op.documents }
func (h *NativeWikiN1ForTest) KBs() WebKnowledgeLookup      { return h.op.kbs }
func (h *NativeWikiN1ForTest) Released() bool {
	if h == nil || h.op.owner == nil {
		return false
	}
	select {
	case <-h.op.owner.state.done:
		return true
	default:
		return false
	}
}
func (h *NativeWikiN1ForTest) CleanupDone() <-chan struct{} { return h.op.owner.state.done }
func (h *NativeWikiN1ForTest) OriginalObservedCount() int {
	h.op.scope.observedMu.Lock()
	defer h.op.scope.observedMu.Unlock()
	return len(h.op.scope.observed)
}

func (h *NativeWikiN1ForTest) OriginalVersion() uint64 {
	h.op.scope.observedMu.Lock()
	defer h.op.scope.observedMu.Unlock()
	return h.op.scope.observationVersion
}

func (h *NativeWikiN1ForTest) LockActiveObservationForTest() func() {
	h.op.active.observedMu.Lock()
	return h.op.active.observedMu.Unlock
}

func (h *NativeWikiN1ForTest) WaitRecordForTest(timeout time.Duration) error {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		state := h.op.owner.state
		state.mu.Lock()
		pending := h.op.webPending != nil
		changed := state.changed
		state.mu.Unlock()
		if pending {
			return nil
		}
		select {
		case <-changed:
		case <-timer.C:
			return errors.New("record barrier not reached")
		}
	}
}

func (h *NativeWikiN1ForTest) CloseOwnedForTest(commit bool, cause error) error {
	return h.op.owner.close(commit, cause)
}

func (h *NativeWikiN1ForTest) GraftProtocolForTest(mode string) {
	p := h.op.owner.frame.Statement.ConnPool.(*nativeA0Pool)
	switch mode {
	case "zero_protocol":
		p.provenance.protocol = 0
	case "duplicate_profile":
		p.provenance.kb = &nativeKBProfile{}
	case "wrong_generation":
		p.provenance.identity.generation = 0
	}
}

func (h *NativeWikiN1ForTest) CheckProtocolForTest(db *gorm.DB) (types.NativeWikiNamespaceProtocol, error) {
	return h.op.owner.frame.Statement.ConnPool.(*nativeA0Pool).NativeWikiNamespaceProtocol(db)
}

func (h *NativeWikiN1ForTest) CallChargesForTest() [3]int {
	state := h.op.owner.state
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.current == nil || state.current.n == nil {
		return [3]int{}
	}
	return [3]int{state.current.queries, state.current.n.helpers, state.current.n.events}
}
