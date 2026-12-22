package access

import (
	"context"
	"reflect"
	"slices"

	"github.com/Tencent/WeKnora/internal/types"
)

// Credential admission is already proved by the sealed member/share target.
// Restricted documents still consume the original reviewed subject/version
// evaluator. This base grants no membership, public access, file or write right.
type webTextRestrictedBase struct {
	target   *WebTextTarget
	document string
}

type webExactSubjectStore struct {
	DocumentPolicyStore
	snapshot *types.EnterpriseReadSnapshot
}

func (s webExactSubjectStore) LoadDocumentReadSnapshot(_ context.Context, user string, key uint64,
	kb string,
) (*types.EnterpriseReadSnapshot, error) {
	if s.snapshot == nil || key != 0 || user != s.snapshot.UserID || kb != s.snapshot.KBID {
		return nil, ErrForbidden
	}
	return s.snapshot, nil
}

func (b *webTextRestrictedBase) CheckDocumentReadBase(ctx context.Context, tenant uint64, kb string,
	operation types.DocumentOperation, public bool,
) error {
	if b == nil || b.target == nil || public || operation != types.DocumentRead && operation != types.DocumentSearch ||
		b.target.public != nil || b.target.descriptor.TenantID != tenant || b.target.descriptor.ID != kb {
		return ErrForbidden
	}
	selection, err := b.target.Documents(ctx)
	if err != nil {
		return err
	}
	if selection.Mode == WebDocumentsNone ||
		selection.Mode == WebDocumentsSelected && !slices.Contains(selection.IDs, b.document) {
		return ErrForbidden
	}
	return nil
}

func (t *WebTextTarget) checkSubject(ctx context.Context, document string) error {
	if t.public != nil {
		return nil
	} // Published-default public policy already excludes every explicit block.
	ctx = WithoutPortalSnapshotReads(ctx)
	user := types.CallerFromContext(ctx).UserID
	loader, ok := t.store.(interface {
		LoadWebDocumentReadSnapshot(context.Context, *WebTextTarget, string) (*types.EnterpriseReadSnapshot, error)
	})
	if !ok {
		return ErrForbidden
	}
	snapshot, err := loader.LoadWebDocumentReadSnapshot(ctx, t, document)
	if err != nil {
		return err
	}
	if snapshot == nil || !snapshot.UserActive || snapshot.UserID != user || !snapshot.TenantActive ||
		snapshot.TenantID != t.descriptor.TenantID || snapshot.KBID != t.descriptor.ID || snapshot.KBTemporary ||
		snapshot.KBType != "document" {
		return ErrForbidden
	}
	for _, state := range snapshot.Documents {
		if state.ID != document {
			continue
		}
		if state.CurrentVersion == "" || state.TenantID != t.descriptor.TenantID ||
			state.KnowledgeBaseID != t.descriptor.ID ||
			state.EnableStatus == "disabled" || state.ParseStatus == types.ParseStatusDeleting ||
			!webSubjectPolicySupported(state.EnterprisePolicy) {
			return ErrForbidden
		}
		if !reflect.DeepEqual(state.EnterprisePolicy, types.EnterprisePolicy{}) {
			store := webExactSubjectStore{DocumentPolicyStore: t.store, snapshot: snapshot}
			reader := NewDocumentReader(true, store, &webTextRestrictedBase{target: t, document: document}, nil)
			for _, operation := range []types.DocumentOperation{types.DocumentRead, types.DocumentSearch} {
				if _, err := reader.Authorize(ctx, t.descriptor.ID, document, operation); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return ErrForbidden
}

// An absent policy preserves ordinary member/share read authority. Any actual
// policy record must satisfy the existing reviewed DocumentReader semantics;
// an unknown policy/state/ACL is not equivalent to an absent restriction.
func webSubjectPolicySupported(policy types.EnterprisePolicy) bool {
	if reflect.DeepEqual(policy, types.EnterprisePolicy{}) {
		return true
	}
	if policy.State != types.EnterprisePolicyApproved || policy.SourceACLState != "local" ||
		policy.ContentClass != "ordinary" && policy.ContentClass != "mixed" {
		return false
	}
	switch policy.Policy {
	case types.EnterprisePolicyInherit:
		return policy.ContentClass == "ordinary"
	case types.EnterprisePolicyRestricted, types.EnterprisePolicyMCPBlocked:
		return true
	default:
		return false
	}
}
