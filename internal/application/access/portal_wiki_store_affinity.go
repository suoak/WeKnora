package access

import (
	"context"
	"reflect"

	"gorm.io/gorm"
)

type portalWikiPolicyStoreProbeKey struct{}

// CheckWikiPolicyStoreReceiver is a restrictive receiver identity check, never
// authority. The private probe prevents an unsupported wrapper's promoted
// repository method from certifying the wrapper. It installs no identity.
func CheckWikiPolicyStoreReceiver(ctx context.Context, receiver any) error {
	if ctx == nil {
		return ErrForbidden
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	actual := ctx.Value(portalWikiPolicyStoreProbeKey{})
	if actual == nil {
		return nil
	}
	if receiver == nil || reflect.TypeOf(actual) != reflect.TypeOf(receiver) ||
		!reflect.TypeOf(actual).Comparable() || actual != receiver {
		return ErrForbidden
	}
	return nil
}

func verifyPortalWikiPolicyPools(target *PortalKBTarget, root *gorm.DB) error {
	if target == nil || target.resolver == nil || target.resolver.Public == nil || target.resolver.Documents == nil ||
		root == nil || root.Statement == nil || root.Statement.Context == nil {
		return ErrForbidden
	}
	handles := []any{target.resolver.Store, target.resolver.Directory, target.resolver.Public.store, target.resolver.Documents.store}
	for _, grants := range [][]*DocumentReadGrant{target.reads, target.searches} {
		if len(grants) > 4096 {
			return ErrForbidden
		}
		for _, grant := range grants {
			if grant == nil || grant.reader == nil {
				return ErrForbidden
			}
			handles = append(handles, grant.reader.store)
		}
	}
	for _, handle := range handles {
		store, ok := handle.(interface{ VerifyWikiPolicyStoreDB(*gorm.DB) error })
		if !ok || handle == nil {
			return ErrForbidden
		}
		ctx := context.WithValue(root.Statement.Context, portalWikiPolicyStoreProbeKey{}, handle)
		if err := store.VerifyWikiPolicyStoreDB(root.WithContext(ctx)); err != nil {
			return err
		}
	}
	return nil
}
