package access

import (
	"context"
	"errors"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestPortalManifestBasePreservesFormalChecksWithoutOldSnapshot(t *testing.T) {
	for _, scenario := range []string{
		"cross_owner_tenant",
		"membership",
		"key_scope",
		"kb_tuple",
		"temporary",
		"publication",
		"dependency",
		"off",
	} {
		t.Run(scenario, func(t *testing.T) {
			ctx, r, store := manifestFixture(t)
			store.m.TenantID = 200 // caller is a member only of tenant99, as in enterprise access.
			members := &documentMembers{
				member: &types.TenantMember{
					UserID:   "alice",
					TenantID: 99,
					Status:   types.TenantMemberStatusActive,
					Role:     types.TenantRoleViewer,
				},
			}
			keys := &documentKeys{
				scope: &types.APIKeyTenantScope{APIKeyID: 1, TenantID: 99, KBScopeMode: types.APIKeyKBScopeAll},
			}
			kb := &types.KnowledgeBase{ID: "kb", TenantID: 200, Type: "document"}
			base, err := NewPortalManifestDocumentBase(r, members, keys, documentKBs{kb: kb})
			require.NoError(t, err)
			r.Base = base
			cause := errors.New("live manifest repository failure")
			switch scenario {
			case "membership":
				members.member.Status = types.TenantMemberStatusSuspended
			case "key_scope":
				keys.scope = nil
			case "kb_tuple":
				kb.TenantID = 201
			case "temporary":
				kb.IsTemporary = true
			case "publication":
				store.m.BlockedDocumentCount = 1
			case "dependency":
				store.err = cause
			case "off":
				r.Enabled = false
			}
			grant, err := r.Authorize(ctx, 200, "kb")
			if scenario == "cross_owner_tenant" {
				require.NoError(t, err)
				require.NotNil(t, grant)
				require.GreaterOrEqual(
					t,
					store.loads,
					3,
					"all publication proofs are manifest reads, not public full snapshots",
				)
			} else {
				require.Error(t, err)
				require.Nil(t, grant)
			}
			if scenario == "dependency" {
				require.ErrorIs(t, err, cause)
			}
		})
	}
}

func TestPortalManifestBaseHasNoPrivateFileOrZeroFallback(t *testing.T) {
	ctx, r, _ := manifestFixture(t)
	base, err := NewPortalManifestDocumentBase(r, &documentMembers{}, &documentKeys{}, documentKBs{})
	require.NoError(t, err)
	r.Base = base
	require.ErrorIs(t, base.CheckDocumentReadBase(ctx, 99, "kb", types.DocumentRead, false), ErrForbidden)
	require.ErrorIs(t, base.CheckDocumentReadBase(ctx, 99, "kb", types.DocumentFile, true), ErrForbidden)
	// Exercise the fail-closed boundary with an intentionally absent request context.
	var missingContext context.Context
	require.ErrorIs(t, base.CheckDocumentReadBase(missingContext, 99, "kb", types.DocumentRead, true), ErrForbidden)
	_, err = NewPortalManifestDocumentBase(nil, &documentMembers{}, &documentKeys{}, documentKBs{})
	require.ErrorIs(t, err, ErrForbidden)
	var absent *portalManifestEnterpriseBase
	require.ErrorIs(t, absent.CheckEnterpriseDocumentBase(context.Background(), 99, "kb"), ErrForbidden)
}
