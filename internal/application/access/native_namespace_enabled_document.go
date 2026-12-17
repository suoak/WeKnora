package access

import (
	"context"

	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

// Fixed operation entry, called only through the exact native repository's
// root forwarding seam. No callback, query or caller-supplied factory runs.
func ReadNativeEnabledKnowledgeByID(ctx context.Context, root *gorm.DB, composition types.NativeEnabledDocumentComposition, id string) (*types.Knowledge, error) {
	if ctx == nil || id == "" || !nativeEnabledNamedPointer(composition, "github.com/Tencent/WeKnora/internal/application/service", "nativeEnabledDocumentComposition") {
		return nil, ErrNativeWikiNamespaceUnsupportedProfile
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := CheckNativeEnabledOriginalRoot(root); err != nil {
		return nil, err
	}
	if err := composition.ValidateNativeEnabledOriginal(root); err != nil {
		return nil, err
	}
	// Incomplete owned transport explicitly refuses; ordinary fallback is
	// forbidden even though original graph preflight has succeeded.
	return nil, ErrNativeEnabledDocumentIncomplete
}
