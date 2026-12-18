package service

import (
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
	// The bounded identity counterpart is installed, but the complete policy
	// read graph is not. Construction still refuses before acquisition.
	return types.NativeEnabledReads{DocumentIdentity: identity}, access.ErrNativeEnabledDocumentIncomplete
}

func (c *nativeEnabledDocumentComposition) NativeEnabledOriginalReads() types.NativeEnabledReads {
	return types.NativeEnabledReads{KnowledgeByID: c.service}
}
