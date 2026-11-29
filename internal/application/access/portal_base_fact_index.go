package access

import (
	"context"
	"strconv"

	"github.com/Tencent/WeKnora/internal/types"
)

// These are read-base metadata facts, never cached grants. The explicit
// experiment retains its own bounded request phase. WithoutPortalSnapshotReads
// drops this index too, so every consumer/output boundary reads current facts.
func portalBaseFact[T any](
	ctx context.Context, store any, kind, object string, load func() (T, error), keep func(T) bool,
) (T, error) {
	enabled, _ := ctx.Value(portalSetProofKey{}).(bool)
	if !enabled {
		return load()
	}
	phase, _ := ctx.Value(portalSnapshotPhaseKey{}).(*portalSnapshotPhase)
	value, err := phase.readFact(ctx, store, kind, object,
		func() (any, error) { return load() }, func(v any) bool { return keep(v.(T)) })
	if err != nil {
		var zero T
		return zero, err
	}
	return value.(T), nil
}

func portalBaseMember(
	ctx context.Context, lookup DocumentMembershipLookup, user string, tenant uint64,
) (*types.TenantMember, error) {
	if enabled, _ := ctx.Value(portalSetProofKey{}).(bool); !enabled {
		return lookup.GetMembership(ctx, user, tenant)
	}
	load := func() (*types.TenantMember, error) {
		row, err := lookup.GetMembership(ctx, user, tenant)
		if row == nil || err != nil {
			return nil, err
		}
		// Only fields consumed by CheckDocumentReadBase; do not retain user,
		// invitation or other mutable repository associations in the index.
		return &types.TenantMember{
			UserID: row.UserID, TenantID: row.TenantID, Role: row.Role,
			Status: row.Status, DeletedAt: row.DeletedAt,
		}, nil
	}
	row, err := portalBaseFact(ctx, lookup, "base-member", user+":"+strconv.FormatUint(tenant, 10), load,
		func(row *types.TenantMember) bool {
			return row != nil && row.UserID == user && row.TenantID == tenant &&
				row.Status == types.TenantMemberStatusActive && !row.DeletedAt.Valid && row.Role.IsValid()
		})
	if row == nil || err != nil {
		return nil, err
	}
	cloned := *row
	return &cloned, nil
}

func clonePortalBaseKeyScope(row *types.APIKeyTenantScope) *types.APIKeyTenantScope {
	if row == nil {
		return nil
	}
	cloned := *row
	cloned.KnowledgeBases = append(row.KnowledgeBases[:0:0], row.KnowledgeBases...)
	for i := range cloned.KnowledgeBases {
		cloned.KnowledgeBases[i].KBShareID = clonePortalSnapshotPointer(row.KnowledgeBases[i].KBShareID)
	}
	return &cloned
}

func portalBaseKeyScope(
	ctx context.Context, lookup DocumentKeyScopeLookup, key, tenant uint64,
) (*types.APIKeyTenantScope, error) {
	if enabled, _ := ctx.Value(portalSetProofKey{}).(bool); !enabled {
		return lookup.GetUserMCPTenantScope(ctx, key, tenant)
	}
	load := func() (*types.APIKeyTenantScope, error) {
		row, err := lookup.GetUserMCPTenantScope(ctx, key, tenant)
		return clonePortalBaseKeyScope(row), err
	}
	row, err := portalBaseFact(ctx, lookup, "base-key-scope", strconv.FormatUint(tenant, 10), load,
		func(row *types.APIKeyTenantScope) bool {
			if row == nil || row.APIKeyID != key || row.TenantID != tenant || len(row.KnowledgeBases) > 2048 ||
				row.KBScopeMode != types.APIKeyKBScopeAll && row.KBScopeMode != types.APIKeyKBScopeSelected {
				return false
			}
			bytes := 0
			for _, kb := range row.KnowledgeBases {
				bytes += 128 + len(kb.KnowledgeBaseID)
				if kb.KBShareID != nil {
					bytes += len(*kb.KBShareID)
				}
				if kb.APIKeyID != key || kb.TenantID != tenant || bytes > 64<<10 {
					return false
				}
			}
			return true
		})
	return clonePortalBaseKeyScope(row), err
}

func portalBaseKB(ctx context.Context, lookup DocumentKBLookup, id string) (*types.KnowledgeBase, error) {
	if enabled, _ := ctx.Value(portalSetProofKey{}).(bool); !enabled {
		return lookup.GetKnowledgeBaseByID(ctx, id)
	}
	load := func() (*types.KnowledgeBase, error) {
		row, err := lookup.GetKnowledgeBaseByID(ctx, id)
		if row == nil || err != nil {
			return nil, err
		}
		// ResolveKB and its shared-agent selector consume only this identity.
		// Storage/model/source bodies and credentials never enter this index.
		return &types.KnowledgeBase{
			ID: row.ID, TenantID: row.TenantID, IsTemporary: row.IsTemporary,
			DeletedAt: row.DeletedAt, PrivateOwnerID: row.PrivateOwnerID,
		}, nil
	}
	row, err := portalBaseFact(ctx, lookup, "base-kb", id, load,
		func(row *types.KnowledgeBase) bool {
			// Preserve the earlier design: positive private ownership is NEVER
			// cached. Its source guard and owner are re-read on each lookup.
			return row != nil && row.ID == id && row.TenantID != 0 && !row.DeletedAt.Valid &&
				!row.IsTemporary && row.PrivateOwnerID == "" && len(row.ID) <= 512
		})
	if row == nil || err != nil {
		return nil, err
	}
	cloned := *row
	return &cloned, nil
}
