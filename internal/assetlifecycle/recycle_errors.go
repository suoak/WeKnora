package assetlifecycle

import (
	"errors"
	"fmt"
)

// PersonalKBReason is a machine-readable reason why the dedicated personal
// knowledge-base container operation was rejected. It is safe for API
// responses and never grants an exemption from existing protection rules.
type PersonalKBReason string

// Personal knowledge base qualification failure reasons. These are stable
// machine identifiers for API responses and never grant a protection exemption.
const (
	// KBReasonNotPersonalHome rejects a KB outside the caller's home tenant.
	KBReasonNotPersonalHome           PersonalKBReason = "not_personal_home"
	KBReasonNotSolePersonalOwner      PersonalKBReason = "not_sole_personal_owner"
	KBReasonAmbiguousHomeOwnership    PersonalKBReason = "ambiguous_home_ownership"
	KBReasonNotKBCreator              PersonalKBReason = "not_kb_creator"
	KBReasonOtherPrivateOwner         PersonalKBReason = "other_private_owner"
	KBReasonUnsupportedKBType         PersonalKBReason = "unsupported_kb_type"
	KBReasonOrganizationWorkspace     PersonalKBReason = "organization_workspace"
	KBReasonSharedKBOrAgent           PersonalKBReason = "shared_kb_or_agent"
	KBReasonPublishedOrPolicyBound    PersonalKBReason = "published_or_policy_bound"
	KBReasonManagedOrProtectedSource  PersonalKBReason = "managed_or_protected_source"
	KBReasonCoreProtectedOrOtherOwner PersonalKBReason = "core_protected_or_other_owner"
	KBReasonDocumentLimitExceeded     PersonalKBReason = "document_limit_exceeded"
	KBReasonDeletingInProgress        PersonalKBReason = "deleting_in_progress"
	KBReasonLifecycleConflict         PersonalKBReason = "lifecycle_conflict"
	// KBReasonDocumentNotRecoverable rejects documents whose parse status or
	// pending subtasks cannot satisfy the immutable recovery snapshot contract.
	KBReasonDocumentNotRecoverable PersonalKBReason = "document_not_recoverable"
	// KBReasonEmbeddingModelUnavailable rejects a container when any document's
	// non-empty embedding model row is non-active or soft-deleted, because the
	// immutable recovery snapshot could not later restore that model state.
	KBReasonEmbeddingModelUnavailable PersonalKBReason = "embedding_model_unavailable"
)

// ErrPersonalKBQualification carries the exact server-derived rejection reason.
type ErrPersonalKBQualification struct {
	Reason PersonalKBReason
}

func (e *ErrPersonalKBQualification) Error() string {
	return fmt.Sprintf("personal knowledge base qualification rejected: %s", e.Reason)
}

// Is compares the stable machine reason for errors.Is.
func (e *ErrPersonalKBQualification) Is(target error) bool {
	other, ok := target.(*ErrPersonalKBQualification)
	return ok && other != nil && e != nil && e.Reason == other.Reason
}

// RejectPersonalKB returns a typed qualification denial for reason.
func RejectPersonalKB(reason PersonalKBReason) error {
	return &ErrPersonalKBQualification{Reason: reason}
}

// PersonalKBQualificationReason extracts the exact reason from err.
func PersonalKBQualificationReason(err error) (PersonalKBReason, bool) {
	var denied *ErrPersonalKBQualification
	if errors.As(err, &denied) {
		return denied.Reason, true
	}
	return "", false
}

// ErrPersonalKBRestoreWindow rejects restore outside the current policy window.
var ErrPersonalKBRestoreWindow = errors.New("personal knowledge base restore window does not permit this actor")

// ErrPersonalKBRestoringIncomplete marks a container restore that entered the
// durable invisible restoring state but could not publish in this attempt.
var ErrPersonalKBRestoringIncomplete = errors.New("personal knowledge base restore requires a later retry")
