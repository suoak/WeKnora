package types

import "context"

// CheckWikiOrdinaryReadContext is deny-only: it neither authenticates a Web
// caller nor grants any read or snapshot. Ordinary repositories must separately
// validate their actual caller, authority, pool and complete source proof.
// Issued/private proof capabilities cannot be promoted into a new operation.
func CheckWikiOrdinaryReadContext(ctx context.Context) error {
	if ctx == nil {
		return ErrNativeWikiKBNilContext
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := nativeNRefuseCapabilities(ctx); err != nil {
		return err
	}
	if ctx.Value(nativeNContextKey{}) != nil {
		return ErrNativeWikiNamespaceN
	}
	return nil
}
