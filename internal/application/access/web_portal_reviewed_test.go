package access

import (
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestWebReviewedCanonicalTextTypesRetainVersionAndBothSubjectOperations(t *testing.T) {
	reviewer := "reviewer"
	now := time.Now()
	for _, source := range []struct{ kind, channel string }{
		{"url", "web"}, {"file_url", "api"}, {"file", "feishu_personal"},
	} {
		for _, policy := range []string{types.EnterprisePolicyInherit, types.EnterprisePolicyRestricted} {
			t.Run(source.kind+"_"+source.channel+"_"+policy, func(t *testing.T) {
				d := types.EnterpriseDocumentState{
					ID: "doc", Type: source.kind, Channel: source.channel,
					ParseStatus: types.ParseStatusCompleted, EnableStatus: "enabled", CurrentVersion: "current",
					EnterprisePolicy: types.EnterprisePolicy{
						State: types.EnterprisePolicyApproved, Policy: policy,
						ContentClass: "ordinary", SourceACLState: "local", Revision: 1, ResourceVersion: "current",
						ProposedBy: "author", ReviewedBy: &reviewer, ReviewedAt: &now,
					},
				}
				grants := map[types.DocumentOperation]*types.DocumentSubjectGrant{}
				for _, op := range []types.DocumentOperation{types.DocumentRead, types.DocumentSearch} {
					grants[op] = &types.DocumentSubjectGrant{
						KnowledgeID: "doc", UserID: "reader", Operation: op,
						State: "approved", Revision: 1, ResourceVersion: "current",
					}
				}
				require.NoError(t, webReviewedTextDocument(d, "reader", grants))
				if policy == types.EnterprisePolicyRestricted {
					delete(grants, types.DocumentSearch)
					require.Error(t, webReviewedTextDocument(d, "reader", grants))
				}
				d.ResourceVersion = "old"
				require.Error(t, webReviewedTextDocument(d, "reader", grants))
				d.ResourceVersion = d.CurrentVersion
				d.State = types.EnterprisePolicyPending
				require.Error(t, webReviewedTextDocument(d, "reader", grants))
			})
		}
	}
}
