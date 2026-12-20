package access

import (
	"context"
	"time"

	"gorm.io/gorm"
)

// Test-only entry; production has no reachable constructor, activation or DB getter.
type NativeWikiK1ForTest struct {
	owner *nativeWikiNamespaceA0Owner
	read  WebKnowledgeLookup
}

func NewNativeWikiK1ForTest(root *gorm.DB, ctx context.Context, service any) (*NativeWikiK1ForTest, error) {
	o, read, err := newNativeWikiNamespaceKB(root, ctx, service)
	if o == nil {
		return nil, err
	}
	return &NativeWikiK1ForTest{o, read}, err
}
func (h *NativeWikiK1ForTest) Activate() error { return h.owner.activate() }
func (h *NativeWikiK1ForTest) Close(commit bool, cause error) error {
	return h.owner.close(commit, cause)
}
func (h *NativeWikiK1ForTest) Read() WebKnowledgeLookup { return h.read }
func (h *NativeWikiK1ForTest) Context() context.Context { return h.owner.state.ctx }
func (h *NativeWikiK1ForTest) Frame() *gorm.DB          { return h.owner.frame }

func NewNativeWikiK1LimitsForTest(root *gorm.DB, ctx context.Context, service any, operation, grace time.Duration) (*NativeWikiK1ForTest, error) {
	o, read, err := newNativeWikiNamespaceKBLimits(root, ctx, service, operation, grace)
	if o == nil {
		return nil, err
	}
	return &NativeWikiK1ForTest{o, read}, err
}
func (h *NativeWikiK1ForTest) CleanupDone() <-chan struct{} { return h.owner.state.done }
