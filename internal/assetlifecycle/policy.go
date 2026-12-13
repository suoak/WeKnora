// Package assetlifecycle defines knowledge asset policy independently of parsing
// and indexing. It makes no authorization decisions about document body access.
package assetlifecycle

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// State is an asset lifecycle state, independent of parsing and indexing.
type State string

// Supported lifecycle states. Purge states are reserved and cannot be entered in P0.
const (
	Active       State = "active"
	Trashed      State = "trashed"
	Restoring    State = "restoring"
	Archived     State = "archived"
	Revoked      State = "revoked"
	PurgePending State = "purge_pending"
	Purged       State = "purged"
)

// Cause records the business reason for a lifecycle or cleanup operation.
type Cause string

// Supported operation causes; none grants internal cleanup authority.
const (
	UserTrash           Cause = "USER_TRASH"
	SourceDeleted       Cause = "SOURCE_DELETED"
	SourceRevoked       Cause = "SOURCE_REVOKED"
	ReparseCleanup      Cause = "REPARSE_CLEANUP"
	RevisionReplaced    Cause = "REVISION_REPLACED"
	TempResourceCleanup Cause = "TEMP_RESOURCE_CLEANUP"
	ApprovedPurge       Cause = "APPROVED_PURGE"
)

// Valid checks known evidence labels, never capabilities. Accepting this value
// from a request cannot authorize internal cleanup or permanent destruction.
func (c Cause) Valid() bool {
	switch c {
	case UserTrash, SourceDeleted, SourceRevoked, ReparseCleanup,
		RevisionReplaced, TempResourceCleanup, ApprovedPurge:
		return true
	}
	return false
}

// TransitionAllowed describes state structure, not permission to perform it.
// Purge transitions are deliberately absent during P0.
func TransitionAllowed(from, to State) bool {
	switch from {
	case Active:
		return to == Trashed || to == Archived || to == Revoked
	case Trashed, Archived:
		return to == Restoring || to == Revoked
	case Restoring:
		return to == Active || to == Trashed || to == Archived || to == Revoked
	case Revoked:
		return to == Restoring
	}
	return false
}

// ContentVisible is a necessary lifecycle/index condition. The caller must also
// enforce current document ACL and source authorization, including on final read.
func ContentVisible(state State, enableStatus string) bool {
	return state == Active && enableStatus == "enabled"
}

// Policy contains configurable deletion and restore thresholds.
type Policy struct {
	SingleDeleteThreshold int `json:"single_delete_threshold"`
	DailyDeleteThreshold  int `json:"daily_delete_threshold"`
	RatioPercent          int `json:"ratio_percent"`
	RatioMinimum          int `json:"ratio_minimum"`
	EmployeeRestoreDays   int `json:"employee_restore_days"`
	AdminRestoreDays      int `json:"admin_restore_days"`
}

// DefaultPolicy returns the initial enterprise asset policy.
func DefaultPolicy() Policy {
	return Policy{20, 50, 30, 5, 30, 90}
}

// Validate rejects unsafe or nonsensical policy thresholds.
func (p Policy) Validate() error {
	if p.SingleDeleteThreshold < 1 || p.DailyDeleteThreshold < 1 ||
		p.RatioPercent < 1 || p.RatioPercent > 100 || p.RatioMinimum < 1 ||
		p.EmployeeRestoreDays < 1 || p.AdminRestoreDays < p.EmployeeRestoreDays ||
		p.AdminRestoreDays > 36500 {
		return errors.New("invalid knowledge asset policy")
	}
	return nil
}

// RiskBasis is the server-derived snapshot for one employee deletion decision.
type RiskBasis struct {
	// Counts must come from an authorized, deduplicated, locked server snapshot.
	// PreviouslyDeleted excludes this operation and counts the same verified
	// person across web/API/MCP credentials during the preceding rolling 24h.
	Selected          int
	PreviouslyDeleted int
	ActiveInKB        int
	CoreProtected     bool
	WholeContainer    bool
}

// DeleteDecision describes approval and reason requirements without granting access.
type DeleteDecision struct {
	ApprovalRequired bool
	ReasonRequired   bool
	Triggers         []string
}

// EmployeeDeleteRisk applies only to employee-initiated trash. System sync
// must use its own authenticated internal path rather than a client-supplied
// exemption flag. This function never authorizes either path.
func (p Policy) EmployeeDeleteRisk(b RiskBasis) (DeleteDecision, error) {
	if err := p.Validate(); err != nil {
		return DeleteDecision{}, err
	}
	if b.Selected < 1 || b.PreviouslyDeleted < 0 || b.ActiveInKB < b.Selected {
		return DeleteDecision{}, errors.New("invalid delete risk snapshot")
	}
	var triggers []string
	if b.CoreProtected {
		triggers = append(triggers, "core_protected")
	}
	if b.WholeContainer {
		triggers = append(triggers, "whole_container")
	}
	if b.Selected >= p.SingleDeleteThreshold {
		triggers = append(triggers, "single_count")
	}
	// Subtraction avoids overflowing a sum when a snapshot is malformed or
	// counts have accumulated for an unusually large enterprise.
	if b.Selected >= p.DailyDeleteThreshold || b.PreviouslyDeleted >= p.DailyDeleteThreshold-b.Selected {
		triggers = append(triggers, "rolling_24h")
	}
	// ceil(total * percent / 100), computed without integer multiplication
	// overflow. Counts are integral; reaching exactly 30% must trigger.
	threshold := (b.ActiveInKB/100)*p.RatioPercent +
		((b.ActiveInKB%100)*p.RatioPercent+99)/100
	if b.Selected >= p.RatioMinimum && b.Selected >= threshold {
		triggers = append(triggers, "kb_ratio")
	}
	return DeleteDecision{len(triggers) > 0, len(triggers) > 0, triggers}, nil
}

// ErrApprovalRequired blocks high-risk operations while approvals are unavailable.
var ErrApprovalRequired = errors.New("asset approval required")

// AdmitP0 rejects all high-risk employee operations until approval is wired.
// Ordinary trash accepts an optional reason; it never requires approval.
func (d DeleteDecision) AdmitP0(reason string) error {
	if d.ReasonRequired && strings.TrimSpace(reason) == "" {
		return fmt.Errorf("deletion reason required: %w", ErrApprovalRequired)
	}
	if d.ApprovalRequired {
		return ErrApprovalRequired
	}
	return nil
}

// RestoreWindow identifies the required restore authority tier.
type RestoreWindow string

// Restore authority tiers, each still subject to current asset and source permissions.
const (
	EmployeeWindow RestoreWindow = "employee"
	AdminWindow    RestoreWindow = "enterprise_admin"
	Disposition    RestoreWindow = "pending_disposition"
)

// RestoreWindowAt supplies a policy tier, never an ACL grant. Employee still
// needs current management permission; enterprise governance grants no body ACL.
func (p Policy) RestoreWindowAt(deletedAt, now time.Time) (RestoreWindow, error) {
	if err := p.Validate(); err != nil {
		return "", err
	}
	if deletedAt.IsZero() || now.IsZero() || now.Before(deletedAt) {
		return "", errors.New("invalid restore time")
	}
	age := now.Sub(deletedAt)
	if age <= time.Duration(p.EmployeeRestoreDays)*24*time.Hour {
		return EmployeeWindow, nil
	}
	if age <= time.Duration(p.AdminRestoreDays)*24*time.Hour {
		return AdminWindow, nil
	}
	return Disposition, nil
}
