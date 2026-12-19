package service

import (
	"context"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

// Exact named service-owned composition; it never copies service locks/caches.
type nativeEnabledDocumentComposition struct {
	service    *knowledgeService
	policy     *DocumentReadPolicy
	graph      access.NativeEnabledDocumentGraph
	repo       any
	memberRepo any
}

func newNativeEnabledDocumentComposition(s *knowledgeService) (*nativeEnabledDocumentComposition, error) {
	if s == nil || s.documentACL == nil || !s.documentACL.enabled || s.personalRecovery != nil {
		return nil, access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	graph, err := access.CaptureNativeEnabledDocumentGraph(s.documentACL.reader)
	if err != nil {
		return nil, err
	}
	enterprise, ok := graph.Enterprise.(*portalEnterpriseDocumentBaseRead)
	if !ok || enterprise == nil {
		return nil, access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	graph, err = access.CompleteNativeEnabledPublicGraph(graph, enterprise.public)
	if err != nil {
		return nil, err
	}
	member, ok := graph.Members.(*tenantMemberService)
	if !ok || member == nil {
		return nil, access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	return &nativeEnabledDocumentComposition{service: s, policy: s.documentACL, graph: graph, repo: s.repo, memberRepo: member.repo}, nil
}

func (c *nativeEnabledDocumentComposition) ValidateNativeEnabledOriginal(root *gorm.DB) error {
	if c == nil || c.service == nil || c.service.documentACL != c.policy || c.service.repo != c.repo {
		return access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	fresh, err := newNativeEnabledDocumentComposition(c.service)
	if err != nil {
		return err
	}
	if fresh.graph != c.graph || fresh.memberRepo != c.memberRepo {
		return access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	if err := access.CheckNativeEnabledOriginalRoot(root); err != nil {
		return err
	}
	for _, value := range []any{c.service.repo, c.graph.Store, c.graph.Account, c.graph.Keys, c.graph.KBs, c.graph.Chunks} {
		if err := repository.CheckNativeEnabledRepositoryRoot(value, root); err != nil {
			return err
		}
	}
	member := c.graph.Members.(*tenantMemberService)
	return repository.CheckNativeWikiNamespaceA0MemberRoot(member.repo, root)
}

func (c *nativeEnabledDocumentComposition) BuildNativeEnabledReads(frame *gorm.DB) (types.NativeEnabledReads, error) {
	if c == nil || c.service == nil {
		return types.NativeEnabledReads{}, access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	identity, err := repository.NewNativeEnabledDocumentIdentityRead(c.service.repo, frame)
	if err != nil {
		return types.NativeEnabledReads{}, err
	}
	store, err := repository.NewNativeEnabledPolicyStore(c.graph.Store, frame)
	if err != nil {
		return types.NativeEnabledReads{}, err
	}
	rows, err := repository.NewNativeEnabledDocumentRows(c.repo, frame)
	if err != nil {
		return types.NativeEnabledReads{}, err
	}
	members, err := repository.NewNativeEnabledMemberRead(c.memberRepo, frame)
	if err != nil {
		return types.NativeEnabledReads{}, err
	}
	keys, err := repository.NewNativeEnabledKeyRead(c.graph.Keys, frame)
	if err != nil {
		return types.NativeEnabledReads{}, err
	}
	kbs, err := repository.NewNativeEnabledKBRead(c.graph.KBs, frame)
	if err != nil {
		return types.NativeEnabledReads{}, err
	}
	account, err := repository.NewNativeEnabledAccountRead(c.graph.Account, frame)
	if err != nil {
		return types.NativeEnabledReads{}, err
	}
	public, err := access.NewNativeEnabledPublicReader(frame, c.graph.Public, store.(access.EnterprisePolicyReadStore), account)
	if err != nil {
		return types.NativeEnabledReads{}, err
	}
	enterprise := &portalEnterpriseDocumentBaseRead{public: public}
	reader, err := access.NewNativeEnabledDocumentReader(frame, c.graph.Reader, store, members, keys, kbs, account, enterprise)
	if err != nil {
		return types.NativeEnabledReads{}, err
	}
	read := &nativeEnabledKnowledge{composition: c, core: knowledgeNamespaceReadCore{rows: rows, metadata: c.service, policy: &DocumentReadPolicy{enabled: true, reader: reader}}}
	identities := c.NativeEnabledOriginalReads().Identity
	identities.Active = [12]any{store, identity, rows, members, kbs, keys, account, public, reader, enterprise, read, nil}
	return types.NativeEnabledReads{KnowledgeByID: read, DocumentRows: rows, DocumentIdentity: identity, Identity: identities, OriginalReader: reader}, nil
}

func (c *nativeEnabledDocumentComposition) NativeEnabledOriginalReads() types.NativeEnabledReads {
	return types.NativeEnabledReads{KnowledgeByID: c.service, Identity: types.NativeEnabledIdentitySet{Original: [12]any{c.graph.Store, nil, c.repo, c.memberRepo, c.graph.KBs, c.graph.Keys, c.graph.Account, c.graph.Public, c.graph.Reader, c.graph.Enterprise, c.service, c.policy}}}
}

// AuthorizeNativeEnabledOriginalDocument performs the fresh original-root
// authorization with the original enabled policy and DocumentReader. The
// returned opaque grant carries only the plain observation for comparison and
// a fixed revalidation that re-authorizes through the same original reader and
// compares the complete resulting observation.
func (c *nativeEnabledDocumentComposition) AuthorizeNativeEnabledOriginalDocument(ctx context.Context, kb, doc string) (types.NativeEnabledOriginalGrant, error) {
	if c == nil || c.service == nil || c.policy == nil || c.policy != c.service.documentACL || !c.policy.enabled || c.policy.reader == nil || kb == "" || doc == "" {
		return nil, access.ErrForbidden
	}
	grant, err := c.policy.reader.Authorize(ctx, kb, doc, types.DocumentRead)
	if err != nil {
		return nil, err
	}
	if grant == nil {
		return nil, access.ErrForbidden
	}
	obs := grant.PlainObservation()
	return &nativeEnabledOriginalGrant{policy: c.policy, kb: kb, doc: doc, obs: obs}, nil
}

type nativeEnabledOriginalGrant struct {
	policy     *DocumentReadPolicy
	kb, doc    string
	obs        types.NativeEnabledDocumentObservation
}

func (g *nativeEnabledOriginalGrant) PlainObservation() types.NativeEnabledDocumentObservation {
	if g == nil {
		return types.NativeEnabledDocumentObservation{}
	}
	return g.obs
}

// Revalidate re-authorizes through the same original enabled reader and
// compares the complete plain observation with the captured original grant.
func (g *nativeEnabledOriginalGrant) Revalidate(ctx context.Context) error {
	if g == nil || g.policy == nil || g.policy.reader == nil || g.doc == "" || g.kb == "" {
		return access.ErrForbidden
	}
	fresh, err := g.policy.reader.Authorize(ctx, g.kb, g.doc, types.DocumentRead)
	if err != nil {
		return err
	}
	if fresh == nil || !access.NativeEnabledObservationMatches(g.obs, fresh.PlainObservation()) {
		return access.ErrForbidden
	}
	return nil
}
