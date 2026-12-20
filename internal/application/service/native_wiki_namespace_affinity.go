package service

import (
	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	"gorm.io/gorm"
)

// VerifyNativeWikiNamespaceStoreDB requires an exact native service receiver.
// An optional method promoted into a wrapper is insufficient; consumers must
// use this dispatcher rather than trusting that method's mere presence. This
// proves root-pool identity for FOUR narrow lookups, not service-wide affinity,
// namespace authorization, document/core policy affinity or snapshot binding.
func VerifyNativeWikiNamespaceStoreDB(store any, originalRoot *gorm.DB) error {
	switch native := store.(type) {
	case *userService:
		return native.VerifyNativeWikiNamespaceStoreDB(originalRoot)
	case *tenantMemberService:
		return native.VerifyNativeWikiNamespaceStoreDB(originalRoot)
	case *tenantService:
		return native.VerifyNativeWikiNamespaceStoreDB(originalRoot)
	case *knowledgeBaseService:
		return native.VerifyNativeWikiNamespaceStoreDB(originalRoot)
	default:
		return access.ErrForbidden
	}
}

func (s *userService) VerifyNativeWikiNamespaceStoreDB(originalRoot *gorm.DB) error {
	if s == nil {
		return access.ErrForbidden
	}
	// GetUserByID delegates only to userRepo.GetUserByID. config, tokenRepo,
	// tenantService/memberService, employeeAdmission, protocolClient and settings
	// do not participate in that lookup and are NOT certified by this check.
	return repository.VerifyNativeWikiNamespaceStoreDB(s.userRepo, originalRoot)
}

func (s *tenantMemberService) VerifyNativeWikiNamespaceStoreDB(originalRoot *gorm.DB) error {
	if s == nil {
		return access.ErrForbidden
	}
	// GetMembership/ListByUser delegate only to repo.Get/ListByUser. Optional
	// audit/userRepo/tokenRepo mutation dependencies are not read collaborators.
	return repository.VerifyNativeWikiNamespaceStoreDB(s.repo, originalRoot)
}

func (s *tenantService) VerifyNativeWikiNamespaceStoreDB(originalRoot *gorm.DB) error {
	if s == nil {
		return access.ErrForbidden
	}
	// GetTenantsByIDs delegates to repo only. storageRepo and assetsGoverned do
	// not participate in this lookup and are not given any new meaning here.
	return repository.VerifyNativeWikiNamespaceStoreDB(s.repo, originalRoot)
}

func (s *knowledgeBaseService) VerifyNativeWikiNamespaceStoreDB(originalRoot *gorm.DB) error {
	if s == nil {
		return access.ErrForbidden
	}
	// GetKnowledgeBaseByIDOnly calls repo.GetKnowledgeBaseByID and EnsureDefaults.
	// No other service dependency is called by this narrow method. In particular,
	// this does NOT certify documentACL, share, model, source or lifecycle paths.
	return repository.VerifyNativeWikiNamespaceStoreDB(s.repo, originalRoot)
}
