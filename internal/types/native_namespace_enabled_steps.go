package types

import (
	"context"

	"gorm.io/gorm"
)

// Fixed private composition plumbing. Access nominally authenticates the exact
// service-owned implementation before invoking any of these methods.
type NativeEnabledDocumentComposition interface {
	ValidateNativeEnabledOriginal(*gorm.DB) error
	BuildNativeEnabledReads(*gorm.DB) (NativeEnabledReads, error)
	NativeEnabledOriginalReads() NativeEnabledReads
}

type NativeEnabledKnowledgeRead interface {
	GetKnowledgeByIDOnly(context.Context, string) (*Knowledge, error)
}

type NativeEnabledIdentitySet struct {
	Original [12]any
	Active   [12]any
}

// Only the enabled metadata terminal is installed in this implementation.
// Plain identities are consistency inventory, never source authority.
type NativeEnabledReads struct {
	KnowledgeByID NativeEnabledKnowledgeRead
	Identity      NativeEnabledIdentitySet
}
