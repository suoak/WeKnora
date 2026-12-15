package types

import (
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// KnowledgeScopeMode selects which workspaces a Web QA request asks to search.
type KnowledgeScopeMode string

const (
	// KnowledgeScopeModeAllAccessibleWorkspaces requests every active workspace
	// in which the authenticated Web user holds a live active membership.
	KnowledgeScopeModeAllAccessibleWorkspaces KnowledgeScopeMode = "all_accessible_workspaces"
	// KnowledgeScopeModeCurrentWorkspace requests only the caller's active
	// workspace from Caller.TenantID.
	KnowledgeScopeModeCurrentWorkspace KnowledgeScopeMode = "current_workspace"
	// KnowledgeScopeModeSelected requests the explicit non-empty TenantIDs list.
	KnowledgeScopeModeSelected KnowledgeScopeMode = "selected"
)

const (
	// MaxKnowledgeScopeTenants caps client-supplied workspace selections.
	MaxKnowledgeScopeTenants = 128
	// MaxKnowledgeScopeKnowledgeBases caps client-supplied KB filter selections.
	MaxKnowledgeScopeKnowledgeBases = 256
	maxKnowledgeScopeIDLength       = 128
)

var (
	// ErrNilKnowledgeScope indicates an omitted (legacy) request scope.
	ErrNilKnowledgeScope = errors.New("knowledge scope is nil")
	// ErrInvalidKnowledgeScope rejects malformed, empty-selected, zero-ID, or
	// oversized KnowledgeScope requests.
	ErrInvalidKnowledgeScope = errors.New("invalid knowledge scope")
)

// IsValid reports whether m is one of the supported KnowledgeScope modes.
func (m KnowledgeScopeMode) IsValid() bool {
	switch m {
	case KnowledgeScopeModeAllAccessibleWorkspaces,
		KnowledgeScopeModeCurrentWorkspace,
		KnowledgeScopeModeSelected:
		return true
	default:
		return false
	}
}

// KnowledgeScope is an untrusted client request declaring workspace selection
// and an optional KB filter for Web QA.
//
// A nil *KnowledgeScope explicitly represents legacy single-workspace behavior
// and MUST NOT silently expand to all_accessible_workspaces. A non-nil
// *KnowledgeScope with an empty or unknown Mode is invalid and fails closed.
type KnowledgeScope struct {
	Mode             KnowledgeScopeMode `json:"mode"`
	TenantIDs        []uint64           `json:"tenant_ids,omitempty"`
	KnowledgeBaseIDs []string           `json:"knowledge_base_ids,omitempty"`
}

// IsLegacy reports whether s is nil (an explicit legacy single-workspace request).
func (s *KnowledgeScope) IsLegacy() bool {
	return s == nil
}

// Clone returns an independent deep copy of s, or nil when s is nil.
func (s *KnowledgeScope) Clone() *KnowledgeScope {
	if s == nil {
		return nil
	}
	clone := &KnowledgeScope{
		Mode: s.Mode,
	}
	if s.TenantIDs != nil {
		clone.TenantIDs = append([]uint64(nil), s.TenantIDs...)
	}
	if s.KnowledgeBaseIDs != nil {
		clone.KnowledgeBaseIDs = append([]string(nil), s.KnowledgeBaseIDs...)
	}
	return clone
}

// Normalize validates s and returns a freshly allocated, deduplicated copy.
// Nil, invalid modes, zero/empty identifiers, unexpected tenant_ids outside
// selected mode, empty selected tenant_ids, and oversized slices fail closed.
func (s *KnowledgeScope) Normalize() (*KnowledgeScope, error) {
	if s == nil {
		return nil, ErrNilKnowledgeScope
	}
	if !s.Mode.IsValid() {
		return nil, fmt.Errorf("%w: unsupported mode", ErrInvalidKnowledgeScope)
	}
	if len(s.TenantIDs) > MaxKnowledgeScopeTenants {
		return nil, fmt.Errorf("%w: tenant_ids exceeds max %d", ErrInvalidKnowledgeScope, MaxKnowledgeScopeTenants)
	}
	if len(s.KnowledgeBaseIDs) > MaxKnowledgeScopeKnowledgeBases {
		return nil, fmt.Errorf(
			"%w: knowledge_base_ids exceeds max %d",
			ErrInvalidKnowledgeScope,
			MaxKnowledgeScopeKnowledgeBases,
		)
	}

	switch s.Mode {
	case KnowledgeScopeModeSelected:
		if len(s.TenantIDs) == 0 {
			return nil, fmt.Errorf("%w: selected mode requires non-empty tenant_ids", ErrInvalidKnowledgeScope)
		}
	case KnowledgeScopeModeCurrentWorkspace, KnowledgeScopeModeAllAccessibleWorkspaces:
		if len(s.TenantIDs) > 0 {
			return nil, fmt.Errorf("%w: tenant_ids is only valid in selected mode", ErrInvalidKnowledgeScope)
		}
	}

	var tenants []uint64
	if len(s.TenantIDs) > 0 {
		seenTenants := make(map[uint64]struct{}, len(s.TenantIDs))
		tenants = make([]uint64, 0, len(s.TenantIDs))
		for _, id := range s.TenantIDs {
			if id == 0 {
				return nil, fmt.Errorf("%w: tenant_ids must not contain 0", ErrInvalidKnowledgeScope)
			}
			if _, exists := seenTenants[id]; exists {
				continue
			}
			seenTenants[id] = struct{}{}
			tenants = append(tenants, id)
		}
	}

	var kbs []string
	if len(s.KnowledgeBaseIDs) > 0 {
		seenKBs := make(map[string]struct{}, len(s.KnowledgeBaseIDs))
		kbs = make([]string, 0, len(s.KnowledgeBaseIDs))
		for _, id := range s.KnowledgeBaseIDs {
			if !isValidKnowledgeScopeID(id) {
				return nil, fmt.Errorf("%w: invalid knowledge_base_id", ErrInvalidKnowledgeScope)
			}
			if _, exists := seenKBs[id]; exists {
				continue
			}
			seenKBs[id] = struct{}{}
			kbs = append(kbs, id)
		}
	}

	return &KnowledgeScope{
		Mode:             s.Mode,
		TenantIDs:        tenants,
		KnowledgeBaseIDs: kbs,
	}, nil
}

// Validate checks whether s is a valid non-nil KnowledgeScope.
func (s *KnowledgeScope) Validate() error {
	_, err := s.Normalize()
	return err
}

// HasKnowledgeBaseFilter reports whether an optional KB filter was supplied.
func (s *KnowledgeScope) HasKnowledgeBaseFilter() bool {
	return s != nil && len(s.KnowledgeBaseIDs) > 0
}

// CopyTenantIDs returns an owned copy of TenantIDs, or nil if empty/nil.
func (s *KnowledgeScope) CopyTenantIDs() []uint64 {
	if s == nil || len(s.TenantIDs) == 0 {
		return nil
	}
	return append([]uint64(nil), s.TenantIDs...)
}

// CopyKnowledgeBaseIDs returns an owned copy of KnowledgeBaseIDs, or nil if empty/nil.
func (s *KnowledgeScope) CopyKnowledgeBaseIDs() []string {
	if s == nil || len(s.KnowledgeBaseIDs) == 0 {
		return nil
	}
	return append([]string(nil), s.KnowledgeBaseIDs...)
}

func isValidKnowledgeScopeID(id string) bool {
	if id == "" || len(id) > maxKnowledgeScopeIDLength {
		return false
	}
	if !utf8.ValidString(id) || strings.TrimSpace(id) != id {
		return false
	}
	return !strings.ContainsFunc(id, unicode.IsControl)
}
