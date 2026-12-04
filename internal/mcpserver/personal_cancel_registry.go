package mcpserver

import (
	"context"
	"errors"
	"math"
	"strconv"
	"sync"
)

var errPersonalCancelBinding = errors.New("personal MCP transport unavailable")

type personalCancelActor struct {
	kind, user string
	keyID      uint64
	isolated   bool
}
type personalCancelKey struct {
	actor personalCancelActor
	id    personalCancelID
}
type personalCancelHandle struct {
	generation uint64
	ticket     string
	key        *personalCancelKey
	transport  *personalCancelTransport
	stop       context.CancelFunc
}

type personalCancelRegistry struct {
	mu       sync.Mutex
	capacity func() int
	next     uint64
	closed   bool
	active   map[uint64]*personalCancelHandle
	buckets  map[personalCancelKey]map[uint64]*personalCancelHandle
	drained  chan struct{}
}

func newPersonalCancelRegistry(capacity func() int) *personalCancelRegistry {
	drained := make(chan struct{})
	close(drained)
	return &personalCancelRegistry{
		capacity: capacity, active: map[uint64]*personalCancelHandle{},
		buckets: map[personalCancelKey]map[uint64]*personalCancelHandle{}, drained: drained,
	}
}

func (r *personalCancelRegistry) register(key *personalCancelKey, transport *personalCancelTransport,
	stop context.CancelFunc,
) (*personalCancelHandle, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || r.next == math.MaxUint64 || len(r.active) >= r.capacity() {
		return nil, errPersonalCancelBinding
	}
	if key != nil {
		owned := *key
		key = &owned
	}
	r.next++
	handle := &personalCancelHandle{r.next, "personal-rpc-" + strconv.FormatUint(r.next, 10), key, transport, stop}
	if len(r.active) == 0 {
		r.drained = make(chan struct{})
	}
	r.active[handle.generation] = handle
	if key != nil {
		if r.buckets[*key] == nil {
			r.buckets[*key] = map[uint64]*personalCancelHandle{}
		}
		r.buckets[*key][handle.generation] = handle
	}
	return handle, nil
}

func (r *personalCancelRegistry) release(handle *personalCancelHandle) {
	if handle == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.active[handle.generation] != handle {
		return
	}
	delete(r.active, handle.generation)
	if handle.key != nil {
		bucket := r.buckets[*handle.key]
		delete(bucket, handle.generation)
		if len(bucket) == 0 {
			delete(r.buckets, *handle.key)
		}
	}
	if len(r.active) == 0 {
		close(r.drained)
	}
}

func (r *personalCancelRegistry) ownsActive(handle *personalCancelHandle) bool {
	if handle == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return !r.closed && r.active[handle.generation] == handle
}

// Never select a winner for ambiguous same-actor, same-typed-ID clients.
// The returned generation cannot retarget a later request that reuses the ID.
func (r *personalCancelRegistry) lookup(key personalCancelKey) (*personalCancelHandle, string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	bucket := r.buckets[key]
	if r.closed || len(bucket) == 0 {
		return nil, "unknown"
	}
	if len(bucket) != 1 {
		return nil, "ambiguous"
	}
	for _, handle := range bucket {
		return handle, "unique"
	}
	return nil, "unknown"
}

func (r *personalCancelRegistry) close(ctx context.Context) error {
	r.mu.Lock()
	r.closed = true
	stops := make([]context.CancelFunc, 0, len(r.active))
	for _, handle := range r.active {
		stops = append(stops, handle.stop)
	}
	drained := r.drained
	r.mu.Unlock()
	for _, stop := range stops {
		stop()
	}
	select {
	case <-drained:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
