package mcpserver

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type deadlineCallKey struct{}

const deadlineCallHeader = "X-Test-Deadline-Call"

func deadlineCallHeaders(ctx context.Context) map[string]string {
	if ctx.Value(deadlineCallKey{}) == true {
		return map[string]string{deadlineCallHeader: "1"}
	}
	return nil
}

// Only the synthetic CallTool carries the marker. Initialization and unrelated
// requests must not provide evidence for this call.
type deadlineObservation struct {
	origin                                         time.Time
	call, entered, authorized, retrieval, returned atomic.Int64
	requestDone, retrievalDone, clientDone         atomic.Int64
}

func (o *deadlineObservation) mark(slot *atomic.Int64) {
	// Zero denotes an unobserved boundary. Preserve the first observation.
	slot.CompareAndSwap(0, time.Since(o.origin).Nanoseconds()+1)
}

func (o *deadlineObservation) observeDone(ctx context.Context, slot *atomic.Int64) {
	if ctx.Err() != nil {
		o.mark(slot)
	}
}

func (o *deadlineObservation) atRequest(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.Header.Get(deadlineCallHeader) == "1" {
			o.mark(&o.entered)
			defer o.observeDone(r.Context(), &o.requestDone)
		}
		next.ServeHTTP(w, r)
	})
}

// PersonalServer.Handler invokes this delegate only after authorize succeeds.
// This observes HTTP scope authorization, not tool or final revalidation.
func (o *deadlineObservation) afterHTTPAuthorization(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.Header.Get(deadlineCallHeader) == "1" {
			o.mark(&o.authorized)
		}
		next.ServeHTTP(w, r)
	})
}

func deadlineStamp(slot *atomic.Int64) string {
	if n := slot.Load(); n > 0 {
		return fmt.Sprintf("%dns", n-1)
	}
	return "UNKNOWN"
}

func (o *deadlineObservation) summary() string {
	return fmt.Sprintf("call=%s request=%s http_scope_authorized=%s retrieval=%s return=%s "+
		"client_done_seen=%s request_done_seen=%s retrieval_done_seen=%s",
		deadlineStamp(&o.call), deadlineStamp(&o.entered), deadlineStamp(&o.authorized),
		deadlineStamp(&o.retrieval), deadlineStamp(&o.returned), deadlineStamp(&o.clientDone),
		deadlineStamp(&o.requestDone), deadlineStamp(&o.retrievalDone))
}

func TestPersonalDeadlineObservation(t *testing.T) {
	o := &deadlineObservation{origin: time.Now()}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if deadlineCallHeaders(ctx) != nil {
		t.Fatal("unmarked call")
	}
	r := &http.Request{Method: http.MethodPost, Header: make(http.Header)}
	r = r.WithContext(ctx)
	pass := o.afterHTTPAuthorization(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	o.atRequest(pass).ServeHTTP(nil, r)
	if o.entered.Load() != 0 || o.authorized.Load() != 0 {
		t.Fatal("unrelated request")
	}
	for k, v := range deadlineCallHeaders(context.WithValue(ctx, deadlineCallKey{}, true)) {
		r.Header.Set(k, v)
	}
	o.atRequest(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})).ServeHTTP(nil, r)
	if o.entered.Load() == 0 || o.authorized.Load() != 0 || o.requestDone.Load() != 0 {
		t.Fatal("early return")
	}
	pass.ServeHTTP(nil, r)
	if o.authorized.Load() < o.entered.Load() || deadlineStamp(&o.retrieval) != "UNKNOWN" {
		t.Fatal("HTTP scope boundary")
	}
	cancel()
	o.atRequest(pass).ServeHTTP(nil, r)
	if o.requestDone.Load() == 0 || o.retrievalDone.Load() != 0 {
		t.Fatal("cancellation attribution")
	}
	o.mark(&o.retrieval)
	first := o.retrieval.Load()
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			o.mark(&o.retrieval)
			o.observeDone(ctx, &o.retrievalDone)
			_ = o.summary()
		}()
	}
	wg.Wait()
	if o.retrieval.Load() != first || o.retrievalDone.Load() < first {
		t.Fatal("first observation")
	}
}
