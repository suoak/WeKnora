package access

import (
	"context"
	"time"

	"gorm.io/gorm"
)

// TEST BUILD ONLY. No production constructor, frame getter or completion API.
type NativeWikiA0ForTest struct{ owner *nativeWikiNamespaceA0Owner }

func NewNativeWikiA0ForTest(root *gorm.DB, users, members, tenants any) (*NativeWikiA0ForTest, error) {
	o, err := newNativeWikiNamespaceA0(root, users, members, tenants)
	if o == nil {
		return nil, err
	}
	return &NativeWikiA0ForTest{o}, err
}
func (h *NativeWikiA0ForTest) Activate() error { return h.owner.activate() }
func (h *NativeWikiA0ForTest) Close(commit bool, cause error) error {
	return h.owner.close(commit, cause)
}
func (h *NativeWikiA0ForTest) Context() context.Context     { return h.owner.state.ctx }
func (h *NativeWikiA0ForTest) Frame() *gorm.DB              { return h.owner.frame }
func (h *NativeWikiA0ForTest) Users() WebUserLookup         { return h.owner.users }
func (h *NativeWikiA0ForTest) Members() WebMembershipLookup { return h.owner.members }
func (h *NativeWikiA0ForTest) Tenants() WebTenantLookup     { return h.owner.tenants }
func (h *NativeWikiA0ForTest) ShortCleanup()                { h.owner.grace = 25 * time.Millisecond }
