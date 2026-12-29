package access

import "context"

// WebMemberTextRead identifies an existing sealed member text grant. It grants
// no new rights; callers must still prove the exact document and current index.
func WebMemberTextRead(ctx context.Context) bool {
	t, ok := ctx.Value(webTextTargetKey{}).(*WebTextTarget)
	return ok && t != nil && t.member != nil && t.shared == nil && t.public == nil
}
