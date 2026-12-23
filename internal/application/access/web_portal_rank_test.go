package access

import (
	"encoding/json"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestWebRankUnionIsSealedNamespaceBoundAndKeepsIndependentProofs(t *testing.T) {
	resolver, _, store, _, _ := newWebPortalFixture()
	ctx := makeKeylessWebContext("alice", 10, types.TenantRoleViewer)
	grant, err := resolver.ResolveKnowledgeBase(ctx, "kb-pub")
	require.NoError(t, err)
	target := grant.TextTarget()
	union, err := NewWebTextTargetUnion(target, target)
	require.NoError(t, err)
	bindings, err := union.Bindings(ctx, store)
	require.NoError(t, err)
	require.Len(t, bindings, 2)
	_, err = union.Bindings(ctx, &fakeWebPortalStore{})
	require.Error(t, err)
	_, err = union.Bindings(types.WithTenantAPIKeyScope(ctx, types.TenantAPIKeyScope{KeyID: 1}), store)
	require.Error(t, err)
	_, err = NewWebTextTargetUnion(&WebTextTarget{})
	require.Error(t, err)
	_, err = NewWebTextTargetUnion(target, &WebTextTarget{descriptor: target.descriptor, store: store})
	require.Error(t, err, "copied descriptor and IDs cannot manufacture a provenance")
	// Only metadata hints cross the projection contract.
	candidate := WebDocumentRankCandidate{
		TenantID: target.Descriptor().TenantID,
		KBID:     target.Descriptor().ID, DocumentID: "candidate", Score: 0.1,
	}
	require.NoError(t, union.CheckWebDocumentRankCandidate(candidate))
	data, err := json.Marshal(candidate)
	require.NoError(t, err)
	var fields map[string]any
	require.NoError(t, json.Unmarshal(data, &fields))
	require.Len(t, fields, 4)
	candidate.TenantID++
	require.Error(t, union.CheckWebDocumentRankCandidate(candidate))
	store.snapshots["kb-pub"].PortalPublished = false
	_, err = union.Bindings(ctx, store)
	require.Error(t, err, "no cross-request cached union authority survives revocation")
}
