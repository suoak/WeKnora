package access

import (
	"context"
	"reflect"

	"github.com/Tencent/WeKnora/internal/types"
)

// WebDocumentReadFacts holds one transaction's exact document/policy/version
// and read/search subject facts. It is not a complete aggregate or a grant.
type WebDocumentReadFacts struct {
	Snapshot *types.EnterpriseReadSnapshot
	Subjects map[types.DocumentOperation]*types.DocumentSubjectGrant
}

func (t *WebTextTarget) checkSubject(ctx context.Context, document string) error {
	if t.public != nil {
		return nil
	} // Published-default public policy already excludes every explicit block.
	ctx = WithoutPortalSnapshotReads(ctx)
	loader, ok := t.store.(interface {
		LoadWebDocumentReadFacts(context.Context, *WebTextTarget, string) (*WebDocumentReadFacts, error)
	})
	if !ok {
		return ErrForbidden
	}
	facts, err := loader.LoadWebDocumentReadFacts(ctx, t, document)
	if err != nil {
		return err
	}
	return t.checkSubjectFacts(ctx, document, facts)
}

func (t *WebTextTarget) checkSubjectFacts(ctx context.Context, document string, facts *WebDocumentReadFacts) error {
	user := types.CallerFromContext(ctx).UserID
	if facts == nil {
		return ErrForbidden
	}
	snapshot := facts.Snapshot
	if snapshot == nil || !snapshot.UserActive || snapshot.UserID != user || !snapshot.TenantActive ||
		snapshot.TenantID != t.descriptor.TenantID || snapshot.KBID != t.descriptor.ID || snapshot.KBTemporary ||
		snapshot.KBType != "document" || len(snapshot.Documents) != 1 {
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
			if err := webReviewedTextDocument(state, user, facts.Subjects); err != nil {
				return err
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

// This Web-only evaluator preserves reviewed version and subject semantics
// while allowing persisted canonical URL and parsed personal source types.
// It issues no source identity: the separate parsed source verifier is still
// required before repository body reads and again at output.
func webReviewedTextDocument(d types.EnterpriseDocumentState, user string,
	subjects map[types.DocumentOperation]*types.DocumentSubjectGrant,
) error {
	if !webSubjectPolicySupported(d.EnterprisePolicy) || d.CurrentVersion == "" ||
		d.CurrentVersion != d.ResourceVersion || d.Revision <= 0 || d.ReviewedBy == nil ||
		*d.ReviewedBy == d.ProposedBy || d.ReviewedAt == nil || d.ProposedBy == "" ||
		d.ParseStatus != types.ParseStatusCompleted || d.EnableStatus != "enabled" {
		return ErrForbidden
	}
	if d.Type != "file" && d.Type != types.KnowledgeTypeManual && d.Type != "url" && d.Type != "file_url" {
		return ErrForbidden
	}
	if d.Channel != "web" && d.Channel != "api" && d.Channel != "feishu_personal" {
		return ErrForbidden
	}
	if d.Policy == types.EnterprisePolicyRestricted || d.Policy == types.EnterprisePolicyMCPBlocked {
		for _, operation := range []types.DocumentOperation{types.DocumentRead, types.DocumentSearch} {
			grant := subjects[operation]
			if grant == nil || grant.KnowledgeID != d.ID || grant.UserID != user || grant.Operation != operation ||
				grant.State != "approved" || grant.Revision <= 0 || grant.ResourceVersion != d.CurrentVersion {
				return ErrForbidden
			}
		}
	}
	return nil
}
