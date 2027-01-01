package feishusynccontrol

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/Tencent/WeKnora/internal/feishusafety"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	incidentApprovalWindowMS   = int64(15 * time.Minute / time.Millisecond)
	incidentClockSkewMS        = int64(5 * time.Second / time.Millisecond)
	incidentCanaryWindowMS     = int64(5 * time.Minute / time.Millisecond)
	incidentCanaryMarker       = "operator_incident_canary_active"
	incidentVerifiedHoldMarker = "operator_canary_verified_hold"
	scopedServiceMarker        = "operator_scoped_service_active"
)

// Queue-only foundation. This slice exposes NO acknowledge/promote endpoint,
// signature verifier or transition that can install either active marker.
// Existing Guard/register/renew still reject markers until the complete gated
// lifecycle lands. A queue acceptance is never an outbound grant.
func sameSystemSourceSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func canonicalSystemSource(id string) bool {
	parsed, err := uuid.Parse(id)
	return err == nil && parsed.String() == id
}

func validateSystemSourcePolicy(state systemServiceState) error {
	ids := state.AllowedSourceIDs
	if len(ids) > 16 {
		return ErrNotReady
	}
	for i, id := range ids {
		if !canonicalSystemSource(id) || (i > 0 && ids[i-1] >= id) {
			return ErrNotReady
		}
	}
	if state.ManualCanaryLocked {
		if !state.HoldAfterCanary || (state.Phase != "canary" && state.Phase != "blocked") ||
			len(ids) != 1 || ids[0] != state.CanarySourceID ||
			(state.CanaryRunID != "" && !canonicalSystemSource(state.CanaryRunID)) {
			return ErrNotReady
		}
	} else if state.HoldAfterCanary {
		return ErrNotReady
	}
	if len(ids) != 0 && state.Phase != "canary" && state.Phase != "scoped_normal" && state.Phase != "blocked" {
		return ErrNotReady
	}
	if state.Phase == "scoped_normal" && (len(ids) == 0 || state.ManualCanaryLocked) {
		return ErrNotReady
	}
	return nil
}

func restrictedSystemSource(state systemServiceState) bool {
	return state.ManualCanaryLocked || state.HoldAfterCanary || len(state.AllowedSourceIDs) != 0 ||
		state.Phase == "scoped_normal"
}

// Every restricted phase requires its compatibility marker. A missing marker
// never silently converts explicit-source policy into ordinary installation-wide admission.
func systemSourceQueuePolicy(state systemServiceState, trip, source string, scheduled bool) error {
	if validateSystemSourcePolicy(state) != nil || !canonicalSystemSource(source) {
		return ErrNormalQueueStopped
	}
	if state.ManualCanaryLocked {
		if state.Phase != "canary" || trip != incidentCanaryMarker || scheduled ||
			state.CanarySourceID != source {
			return ErrNormalQueueStopped
		}
		return nil
	}
	if len(state.AllowedSourceIDs) != 0 {
		if (state.Phase != "scoped_normal" && state.Phase != "canary") || trip != scopedServiceMarker {
			return ErrNormalQueueStopped
		}
		for _, allowed := range state.AllowedSourceIDs {
			if source == allowed {
				return nil
			}
		}
		return ErrNormalQueueStopped
	}
	if trip == incidentCanaryMarker || trip == scopedServiceMarker || state.Phase == "blocked" {
		return ErrNormalQueueStopped
	}
	return nil
}

// A separate immutable row preserves frozen != expected receipt comparison.
// No dynamic run field is written into current or immutable epoch receipts.
type manualCanaryRun struct {
	Version      int    `json:"version"`
	Namespace    string `json:"namespace"`
	Epoch        string `json:"epoch"`
	SourceID     string `json:"source_id"`
	RunID        string `json:"run_id"`
	TenantID     uint64 `json:"tenant_id"`
	ConfigSHA256 string `json:"config_sha256"`
}

func manualCanaryRunKey(epoch string) string {
	return systemServiceSetting + ".canary_run." + epoch
}

// CanaryRunReservedError identifies an already reserved manual Canary run.
type CanaryRunReservedError struct{ SyncLogID string }

func (e *CanaryRunReservedError) Error() string {
	return "manual_canary_run_already_reserved: " + e.SyncLogID
}

func (e *CanaryRunReservedError) Unwrap() error {
	return ErrNormalQueueStopped
}

// Reads are not a claim or retry authorization. Missing rows are allowed only
// at pre-admission; execution must require a concrete reservation.
func readManualCanaryRun(ctx context.Context, db *gorm.DB, state systemServiceState) (*manualCanaryRun, error) {
	var row types.SystemSetting
	err := db.WithContext(ctx).First(&row, "key=?", manualCanaryRunKey(state.Epoch)).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var run manualCanaryRun
	if json.Unmarshal(row.Value, &run) != nil || run.Version != 1 || run.Namespace != state.Namespace ||
		run.Epoch != state.Epoch || run.SourceID != state.CanarySourceID || run.TenantID == 0 ||
		!canonicalSystemSource(run.RunID) || !recoverySHA.MatchString(run.ConfigSHA256) {
		return nil, ErrNotReady
	}
	return &run, nil
}

// The reserved run is SQL authority, not a caller-provided payload binding.
func requireManualCanaryRun(ctx context.Context, db *gorm.DB, state systemServiceState,
	source, run, config string, tenant uint64,
) error {
	reserved, err := readManualCanaryRun(ctx, db, state)
	if err != nil {
		return err
	}
	if reserved == nil || reserved.SourceID != source || reserved.RunID != run ||
		reserved.TenantID != tenant || reserved.ConfigSHA256 != config ||
		(state.CanaryRunID != "" && state.CanaryRunID != run) {
		return ErrRecoveryRejected
	}
	return nil
}

// Must run only after lockSyncDataSource in CreateIfNoRunning. Lock the active
// epoch next, never system_settings before data_sources. Both calls (preflight
// and post-INSERT) use this same transaction; rollback removes BOTH new rows.
type automaticQueuePreflight struct {
	tx     *gorm.DB
	manual bool
}

func (s *automaticService) ReserveManualCanaryRun(tx *gorm.DB, ds *types.DataSource,
	log *types.SyncLog, config string, scheduled, reserve bool, memo *automaticQueuePreflight,
) (bool, error) {
	if tx == nil || tx.Name() != "postgres" || ds == nil || log == nil ||
		ds.ID != log.DataSourceID || ds.TenantID != log.TenantID {
		return false, ErrRecoveryRejected
	}
	if reserve && memo != nil && memo.tx == tx && !memo.manual {
		return false, nil
	}
	originalTx := tx
	probe, cancel := context.WithTimeout(tx.Statement.Context, 2*time.Second)
	defer cancel()
	tx = tx.WithContext(probe)
	ctx := context.WithValue(probe, systemServiceTransactionKey{},
		tx.Clauses(clause.Locking{Strength: "UPDATE"}))
	actual, err := feishusafety.SourceConfigFingerprint(ds.ID, ds.KnowledgeBaseID, ds.Type,
		ds.LegacyAccessState, ds.TenantID, ds.Config)
	if err != nil || actual != config {
		return false, errors.Join(ErrRecoveryRejected, err)
	}
	if scheduled {
		_, err = automaticBackgroundSourceAuthority(ctx, s.db, tx, ds.ID, config)
	} else {
		_, err = automaticSourceAuthority(ctx, s.db, tx, ds.ID, config, s.keys)
	}
	if err != nil {
		return false, err
	}
	// Recheck stop/scope after taking the datasource lock, so a stale HTTP or
	// Cron preflight cannot insert a new log across an epoch/scope transition.
	if _, err := s.queueControlState(ctx, ds.ID, scheduled); err != nil {
		return false, err
	}
	raw, err := systemRead(ctx, s.c.Client, s.c.prefix+"system_service")
	if err != nil {
		return false, err
	}
	if raw == "" {
		if memo != nil {
			memo.tx, memo.manual = originalTx, false
		}
		return false, nil // Ordinary bootstrap intent remains durable.
	}
	state, err := systemState(raw)
	if err != nil {
		return false, err
	}
	if !state.ManualCanaryLocked {
		if memo != nil {
			memo.tx, memo.manual = originalTx, false
		}
		return false, nil
	}
	state, _, err = s.current(ctx) // Includes strict immutable/active SQL receipt check under UPDATE.
	if err != nil {
		return false, err
	}
	if ds.Status != types.DataSourceStatusActive && ds.Status != types.DataSourceStatusError {
		return false, ErrNormalQueueStopped // Never resume a paused source through canary.
	}
	if scheduled || log.Trigger != "manual" || ds.ID != state.CanarySourceID {
		return false, ErrNormalQueueStopped
	}
	prior, err := readManualCanaryRun(ctx, tx, state)
	if err != nil {
		return false, err
	}
	if prior != nil {
		return false, &CanaryRunReservedError{SyncLogID: prior.RunID}
	}
	if !reserve {
		if memo != nil {
			memo.tx, memo.manual = originalTx, true
		}
		return false, nil
	}
	if !canonicalSystemSource(log.ID) {
		return false, ErrNotReady
	}
	run := manualCanaryRun{
		Version: 1, Namespace: state.Namespace, Epoch: state.Epoch,
		SourceID: ds.ID, RunID: log.ID, TenantID: ds.TenantID, ConfigSHA256: config,
	}
	value, err := json.Marshal(run)
	if err != nil {
		return false, err
	}
	row := types.SystemSetting{
		Key: manualCanaryRunKey(state.Epoch), Value: types.JSON(value),
		ValueType: "string", Category: "integration",
	}
	inserted := tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "key"}}, DoNothing: true}).Create(&row)
	if inserted.Error != nil {
		return false, inserted.Error
	}
	if inserted.RowsAffected != 1 {
		return false, ErrNormalQueueStopped
	}
	return true, nil // Never delete/update this key, even on enqueue failure or terminal run.
}

// BindAutomaticSyncLogAdmission A trusted transactional continuation, not a serialized approval bit. Existing
// queueSource/queueScheduledSource retain caller/source permission checks;
// this closure repeats them with the actual locked datasource before creation.
func BindAutomaticSyncLogAdmission(ctx context.Context, source, config string, scheduled bool) context.Context {
	m := Recovery()
	if m == nil || m.system == nil {
		return ctx
	}
	s := m.system
	memo := &automaticQueuePreflight{}
	return types.WithSyncLogAdmissionGuard(ctx, source,
		func(tx *gorm.DB, ds *types.DataSource, log *types.SyncLog, reserve bool) (bool, error) {
			return s.ReserveManualCanaryRun(tx, ds, log, config, scheduled, reserve, memo)
		})
}

// CanaryEnqueueUncertainError Optional diagnostic wrapper keeps uncertain queue delivery explicit. It
// never performs inline claim/ProcessSync or changes the reserved SyncLog.
type CanaryEnqueueUncertainError struct {
	SyncLogID string
	Cause     error
}

func (e *CanaryEnqueueUncertainError) Error() string {
	return "manual_canary_enqueue_unconfirmed"
}

func (e *CanaryEnqueueUncertainError) Unwrap() error {
	return e.Cause
}

// UncertainCanaryEnqueue retains the run identity and original queue error.
func UncertainCanaryEnqueue(run string, cause error) error {
	return &CanaryEnqueueUncertainError{SyncLogID: run, Cause: cause}
}

// ApprovedFailedDocumentRetry Content-free, exact object identity. The source itself and configuration are
// bound by IncidentAckPlan; no raw token or document contents enter a receipt.
type ApprovedFailedDocumentRetry struct {
	SourceResourceIDSHA256 string `json:"source_resource_id_sha256"`
	ExternalIDSHA256       string `json:"external_id_sha256"`
	ExpectedFailureCode    string `json:"expected_failure_code"`
	ExpectedSourceVersion  string `json:"expected_source_version"`
	ExpectedAttempts       int    `json:"expected_attempts"`
}

func (r ApprovedFailedDocumentRetry) valid() bool {
	return recoverySHA.MatchString(r.SourceResourceIDSHA256) && recoverySHA.MatchString(r.ExternalIDSHA256) &&
		r.ExpectedFailureCode == "feishu_document_permission_denied" && r.ExpectedSourceVersion == "1782353621" &&
		r.ExpectedAttempts == 1
}

func (r ApprovedFailedDocumentRetry) matches(resource, external, code, version string, attempts int) bool {
	return r.valid() && r.SourceResourceIDSHA256 == digestBytes(resource) &&
		r.ExternalIDSHA256 == digestBytes(external) &&
		r.ExpectedFailureCode == code && r.ExpectedSourceVersion == version && r.ExpectedAttempts == attempts
}

// AutomaticIncidentApproval Independent signature domain: never interchangeable with legacy recovery or
// scoped promote. Canonical bytes use existing recoveryCanonical with Signature
// empty: sorted JSON keys and the same escaping as the managed Python signer.
type AutomaticIncidentApproval struct {
	Version        int    `json:"version"`
	Domain         string `json:"domain"`
	KeyID          string `json:"key_id"`
	PlanSHA256     string `json:"plan_sha256"`
	ActorID        string `json:"actor_id"`
	Reference      string `json:"reference"`
	EvidenceSHA256 string `json:"evidence_sha256"`
	ExpiresMS      int64  `json:"expires_ms"`
	Signature      string `json:"signature"`
}

// IncidentAckPlan Lifecycle transitions and handlers are delivered in the next slice. This
// typed contract is already complete for the fields consumed by queue/retry;
// no API in this slice can create an active manual receipt or clear a trip.
type IncidentAckPlan struct {
	PriorPolicyEpoch              string                       `json:"prior_policy_epoch,omitempty"`
	PriorPolicyReceiptSHA256      string                       `json:"prior_policy_receipt_sha256"`
	SupersededPreparedEpoch       string                       `json:"superseded_prepared_epoch,omitempty"`
	PreparedCommitReferenceSHA256 string                       `json:"prepared_commit_reference_sha256,omitempty"`
	Version                       int                          `json:"version"`
	PlanID                        string                       `json:"plan_id"`
	Epoch                         string                       `json:"epoch"`
	ActorID                       string                       `json:"actor_id"`
	ApprovalKeyID                 string                       `json:"approval_key_id"`
	Namespace                     string                       `json:"namespace"`
	SourceID                      string                       `json:"source_id"`
	ConfigSHA256                  string                       `json:"config_sha256"`
	SourceFactsSHA256             string                       `json:"source_facts_sha256"`
	SourceAuthoritySHA256         string                       `json:"source_authority_sha256"`
	RuntimeSHA                    string                       `json:"runtime_sha"`
	WorkerID                      string                       `json:"worker_id"`
	WorkerValue                   string                       `json:"worker_value"`
	MembershipRevision            string                       `json:"membership_revision"`
	ConsumerServerID              string                       `json:"consumer_server_id"`
	GuardFingerprint              string                       `json:"guard_fingerprint"`
	OriginalTrip                  string                       `json:"original_trip"`
	OriginalTripAuditID           string                       `json:"original_trip_audit_id"`
	GuardAuditID                  string                       `json:"guard_audit_id"`
	ControlAuditID                string                       `json:"control_audit_id"`
	EvidenceSHA256                string                       `json:"evidence_sha256"`
	PriorStateSHA256              string                       `json:"prior_state_sha256"`
	PriorReceiptSHA256            string                       `json:"prior_receipt_sha256"`
	LegacyStateSHA256             string                       `json:"legacy_state_sha256"`
	AcceptUnknownRootCause        bool                         `json:"accept_unknown_root_cause"`
	HoldAfterCanary               bool                         `json:"hold_after_canary"`
	AllowedSourceIDs              []string                     `json:"allowed_source_ids"`
	ApprovedDocumentRetry         *ApprovedFailedDocumentRetry `json:"approved_document_retry,omitempty"`
	SyncDeletions                 bool                         `json:"sync_deletions"`
	SelectedResourceCount         int                          `json:"selected_resource_count"`
	CreatedMS                     int64                        `json:"created_ms"`
	ExpiresMS                     int64                        `json:"expires_ms"`
}

type incidentManualAuthorization struct {
	Plan     IncidentAckPlan           `json:"plan"`
	Approval AutomaticIncidentApproval `json:"approval"`
}

func verifyAutomaticIncidentSignature(key ed25519.PublicKey, keyID, domain, actor, digest string,
	created, expires int64, approval AutomaticIncidentApproval,
) error {
	if len(key) != ed25519.PublicKeySize || keyID == "" || approval.Version != 1 || approval.Domain != domain ||
		approval.KeyID != keyID || approval.ActorID == "" || approval.ActorID != actor ||
		approval.PlanSHA256 != digest || !recoverySHA.MatchString(approval.EvidenceSHA256) ||
		!recoveryReference.MatchString(approval.Reference) || strings.Contains(approval.Reference, "://") ||
		created <= 0 || expires <= created || expires-created > incidentApprovalWindowMS ||
		approval.ExpiresMS <= created || approval.ExpiresMS > expires {
		return ErrRecoveryRejected
	}
	signature, err := hex.DecodeString(approval.Signature)
	if err != nil || len(signature) != ed25519.SignatureSize {
		return ErrRecoveryRejected
	}
	approval.Signature = ""
	raw, err := recoveryCanonical(approval)
	if err != nil || !ed25519.Verify(key, raw, signature) {
		return ErrRecoveryRejected
	}
	return nil
}

// Checks historical signature integrity independently of the short execution
// lifetime. Creation/expiry bounds must also be enforced at acknowledge; the
// current locked canary timeout below is an additional runtime bound.
func (m *RecoveryManager) verifiedIncidentAuthorization(receipt *systemServiceReceipt,
	state systemServiceState,
) (*incidentManualAuthorization, error) {
	if m == nil || m.system == nil || receipt == nil || receipt.ManualApprovalJSON == "" ||
		len(receipt.ManualApprovalJSON) > 32*1024 || !state.ManualCanaryLocked || !state.HoldAfterCanary {
		return nil, ErrRecoveryRejected
	}
	var auth incidentManualAuthorization
	if json.Unmarshal([]byte(receipt.ManualApprovalJSON), &auth) != nil {
		return nil, ErrRecoveryRejected
	}
	p := auth.Plan
	digest, err := RecoveryDigest(p)
	if err != nil || verifyAutomaticIncidentSignature(m.key, m.keyID, "feishu_automatic_incident_ack_v1",
		p.ActorID, digest, p.CreatedMS, p.ExpiresMS, auth.Approval) != nil ||
		p.Version != 1 || p.ApprovalKeyID != m.keyID || !canonicalSystemSource(p.PlanID) ||
		p.Epoch != state.Epoch || p.Epoch != receipt.Epoch || p.Namespace != state.Namespace ||
		p.RuntimeSHA != state.RuntimeSHA || p.WorkerID != state.WorkerID || p.WorkerValue != state.WorkerValue ||
		p.MembershipRevision != state.MembershipRevision || p.ConsumerServerID != state.ConsumerServerID ||
		p.GuardFingerprint != state.GuardFingerprint || p.SourceID != state.CanarySourceID ||
		!p.AcceptUnknownRootCause || !p.HoldAfterCanary ||
		len(p.AllowedSourceIDs) != 1 || p.AllowedSourceIDs[0] != p.SourceID ||
		!sameSystemSourceSet(p.AllowedSourceIDs, state.AllowedSourceIDs) ||
		!sameSystemSourceSet(receipt.AllowedSourceIDs, p.AllowedSourceIDs) ||
		!recoverySHA.MatchString(p.ConfigSHA256) ||
		!reflect.DeepEqual(p.ApprovedDocumentRetry, receipt.ApprovedDocumentRetry) ||
		(p.ApprovedDocumentRetry != nil && !p.ApprovedDocumentRetry.valid()) ||
		receipt.OriginalTrip != p.OriginalTrip || receipt.OriginalTripAuditID != p.OriginalTripAuditID {
		return nil, ErrRecoveryRejected
	}
	return &auth, nil
}

// ApprovedRetryTarget Only the server-owned stream handler calls this read-only authorization. It
// cannot reset a cursor, rebind knowledge, claim a run or create an API permit.
func (m *RecoveryManager) ApprovedRetryTarget(ctx context.Context, source, resource, external, code, version string,
	attempts int,
) (bool, error) {
	if m == nil || m.system == nil {
		return false, nil
	}
	execution, claimed := types.SyncExecutionFromContext(ctx)
	if !claimed || execution.Generation != 1 || execution.DataSourceID != source ||
		execution.SyncLogID == "" || automaticHTTPAuthority(ctx) {
		return false, nil
	}
	s := m.system
	state, _, err := s.current(ctx)
	if err != nil {
		return false, err
	}
	if !state.ManualCanaryLocked || state.Phase != "canary" || state.CanarySourceID != source {
		return false, nil
	}
	receipt, err := readSystemReceipt(ctx, s.db)
	if err != nil {
		return false, err
	}
	if receipt == nil || receipt.Phase != "active" || receipt.ApprovedDocumentRetry == nil {
		return false, nil
	}
	auth, err := m.verifiedIncidentAuthorization(receipt, state)
	if err != nil {
		return false, err
	}
	if auth.Plan.ApprovedDocumentRetry == nil || *auth.Plan.ApprovedDocumentRetry != *receipt.ApprovedDocumentRetry {
		return false, ErrRecoveryRejected
	}
	target := receipt.ApprovedDocumentRetry
	if !target.matches(resource, external, code, version, attempts) {
		return false, nil
	}
	if state.CanaryStartedMS <= 0 || time.Now().UnixMilli()-state.CanaryStartedMS >= incidentCanaryWindowMS {
		return false, ErrRecoveryRejected
	}
	identity, _ := feishusafety.RecoveryOutboundExecution(ctx)
	if identity.Plan != state.Epoch || identity.Run != execution.SyncLogID || identity.Generation != 1 ||
		identity.Config != auth.Plan.ConfigSHA256 {
		return false, ErrRecoveryRejected
	}
	if err := requireManualCanaryRun(ctx, s.db, state, source, execution.SyncLogID,
		auth.Plan.ConfigSHA256, execution.TenantID); err != nil {
		return false, err
	}
	// Includes a live DB execution/source/authority check; a stale generation
	// or changed identity/config fails before the handler can consume its once.
	if _, err := s.checkSource(ctx, nil, source, auth.Plan.ConfigSHA256); err != nil {
		return false, err
	}
	trip, err := systemRead(ctx, s.c.Client, s.c.prefix+"trip")
	if err != nil {
		return false, err
	}
	if trip != incidentCanaryMarker {
		return false, ErrRecoveryRejected
	}
	return true, nil
}

// Only this incident's target source is eligible. No scope-all or arbitrary
// source-list promote is exposed by this recovery implementation.
const automaticIncidentTargetSource = "44303960-c004-432d-9ec9-3d45d3a5d063"

func incidentStreamAtOrAfter(id, boundary string) bool {
	a, as, okA := strings.Cut(id, "-")
	b, bs, okB := strings.Cut(boundary, "-")
	am, ae := strconv.ParseUint(a, 10, 64)
	bm, be := strconv.ParseUint(b, 10, 64)
	aq, aqe := strconv.ParseUint(as, 10, 64)
	bq, bqe := strconv.ParseUint(bs, 10, 64)
	return okA && okB && ae == nil && be == nil && aqe == nil && bqe == nil && (am > bm || am == bm && aq >= bq)
}

// ScopedPromotePlan binds a scoped promotion to its reviewed incident and runtime.
type ScopedPromotePlan struct {
	IncidentAckPlan
	CanaryStateJSONSHA256 string `json:"canary_state_json_sha256"`
	CanaryWitnessSHA256   string `json:"canary_witness_sha256"`
}

type scopedManualAuthorization struct {
	Plan     ScopedPromotePlan         `json:"plan"`
	Approval AutomaticIncidentApproval `json:"approval"`
}

type incidentSnapshot struct {
	plan                                   IncidentAckPlan
	state                                  systemServiceState
	rawState, evidence                     string
	originals                              [4]string
	proof                                  systemHealthProof
	receipt                                *systemServiceReceipt
	policyReceipt                          *systemServiceReceipt
	preparedDisposition, preparedReference string
}

// ConfigureAutomaticIncidentKey Startup-only, optional public verification key. This cannot replace Guard,
// change provider identity, install state, issue a permit or resume a queue.
func (m *RecoveryManager) ConfigureAutomaticIncidentKey(public ed25519.PublicKey) error {
	if m == nil || m.system == nil || len(public) != ed25519.PublicKeySize {
		return ErrRecoveryRejected
	}
	c := m.controller
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(m.key) != 0 {
		return ErrRecoveryRejected
	}
	m.key = append(ed25519.PublicKey(nil), public...)
	m.keyID = RecoveryVerificationKeyID(public)
	return nil
}

func (m *RecoveryManager) incidentOperator(
	ctx context.Context, source, actor string,
) (SourceManagementAuthority, error) {
	if m == nil || m.system == nil || len(m.key) != ed25519.PublicKeySize || source != automaticIncidentTargetSource ||
		m.controller.Guard.LocalClosed() {
		return SourceManagementAuthority{}, ErrRecoveryRejected
	}
	return m.incidentWebOperator(ctx, source, actor)
}

func (m *RecoveryManager) incidentWebOperator(
	ctx context.Context, source, actor string,
) (SourceManagementAuthority, error) {
	if m == nil || m.system == nil || source != automaticIncidentTargetSource {
		return SourceManagementAuthority{}, ErrRecoveryRejected
	}
	admin, _ := ctx.Value(types.SystemAdminContextKey).(bool)
	principal, ok := ctx.Value(types.PrincipalContextKey).(types.Principal)
	_, keyed := types.TenantAPIKeyScopeFromContext(ctx)
	if !admin || keyed || !ok || !principal.Valid() || principal.Type != types.PrincipalWebUser ||
		principal.ID != actor || types.CallerFromContext(ctx).UserID != actor {
		return SourceManagementAuthority{}, ErrRecoveryRejected
	}
	return SourceManagementFromDatabase(ctx, m.system.db, source, actor)
}

// Only a source-owned exact historic failed object is offered. No raw object
// identity is returned. A changed version uses ordinary incremental Fetch and
// receives no exceptional retry capability.
func incidentFailedObject(ds types.DataSource) (*ApprovedFailedDocumentRetry, error) {
	cursor, err := ds.ParseSyncCursor()
	if err != nil {
		return nil, err
	}
	if cursor == nil || cursor.ConnectorCursor == nil {
		return nil, nil
	}
	value, exists := cursor.ConnectorCursor["feishu_failed_documents_v1"]
	if !exists {
		return nil, nil
	}
	raw, err := json.Marshal(value)
	if err != nil || len(raw) > 256*1024 {
		return nil, ErrNotReady
	}
	var failed map[string]struct {
		SourceResourceID string `json:"source_resource_id"`
		ExternalID       string `json:"external_id"`
		Code             string `json:"code"`
		SourceVersion    string `json:"source_version"`
		Attempts         int    `json:"attempts"`
	}
	if json.Unmarshal(raw, &failed) != nil || len(failed) > 1000 {
		return nil, ErrNotReady
	}
	if len(failed) == 0 {
		return nil, nil
	}
	if len(failed) != 1 {
		return nil, ErrNotReady
	}
	for key, entry := range failed {
		identity := types.SyncDocumentDeferral{SourceResourceID: entry.SourceResourceID, ExternalID: entry.ExternalID}
		if entry.SourceResourceID == "" || entry.ExternalID == "" || identity.Key() != key {
			return nil, ErrNotReady
		}
		target := &ApprovedFailedDocumentRetry{
			SourceResourceIDSHA256: digestBytes(entry.SourceResourceID),
			ExternalIDSHA256:       digestBytes(entry.ExternalID), ExpectedFailureCode: entry.Code,
			ExpectedSourceVersion: entry.SourceVersion, ExpectedAttempts: entry.Attempts,
		}
		if !target.valid() {
			return nil, ErrNotReady
		}
		return target, nil
	}
	return nil, nil
}

func (s *automaticService) incidentQuiescent(ctx context.Context) error {
	var inflight, approved, ordinary int64
	var err error
	if inflight, err = s.c.Client.HLen(ctx, s.c.prefix+"inflight").Result(); err != nil {
		return err
	}
	if approved, err = s.c.Client.LLen(ctx, "asynq:{approved_sync}:active").Result(); err != nil {
		return err
	}
	if ordinary, err = s.c.Client.LLen(ctx, "asynq:{sync}:active").Result(); err != nil {
		return err
	}
	if inflight != 0 || approved != 0 || ordinary != 0 {
		return ErrNotReady
	}
	if permit, err := s.c.Client.Exists(ctx, s.c.Guard.PermitKey()).Result(); err != nil || permit != 0 {
		return errors.Join(ErrNotReady, err)
	}
	return nil
}

// Current read-only proof is sufficient even though the original remote
// trigger remains unknown. The signed plan explicitly accepts that uncertainty;
// this method NEVER adds the reason to automatic recovery classification.
func (m *RecoveryManager) captureIncident(
	ctx context.Context, source, actor string, promote bool,
) (incidentSnapshot, error) {
	var snap incidentSnapshot
	authority, err := m.incidentOperator(ctx, source, actor)
	if err != nil {
		return snap, err
	}
	s, c := m.system, m.controller
	facts, err := RecoveryFactsFromDatabase(ctx, s.db, source)
	if err != nil || (!facts.Eligible && !facts.RetryEligible) ||
		facts.LiveExecutions != 0 || facts.LivePublications != 0 {
		return snap, errors.Join(ErrNotReady, err)
	}
	var ds types.DataSource
	if err := s.db.WithContext(ctx).First(&ds, "id=?", source).Error; err != nil {
		return snap, err
	}
	if ds.Status != types.DataSourceStatusActive && ds.Status != types.DataSourceStatusError {
		return snap, ErrNotReady
	}
	if err := s.incidentQuiescent(ctx); err != nil {
		return snap, err
	}
	trip, err := systemRead(ctx, c.Client, c.prefix+"trip")
	if err != nil {
		return snap, err
	}
	snap.rawState, err = systemRead(ctx, c.Client, c.prefix+"system_service")
	if err != nil {
		return snap, err
	}
	snap.receipt, err = readSystemReceipt(ctx, s.db)
	if err != nil {
		return snap, err
	}
	snap.policyReceipt = snap.receipt
	if snap.receipt != nil && snap.receipt.Phase == "prepared" {
		snap.preparedDisposition, snap.preparedReference, err = s.inspectIncidentPrepared(
			ctx, snap.receipt, snap.rawState, trip)
		if err != nil {
			return snap, err
		}
		if snap.preparedDisposition == "needs_lookup" {
			return snap, &incidentPreparedError{
				code: "incident_prepared_lookup_required", epoch: snap.receipt.Epoch,
			}
		}
		snap.policyReceipt, err = m.preparedPriorPolicy(ctx, snap.receipt)
		if err != nil {
			return snap, err
		}
	}
	if !promote && (trip == "" || trip == "operator_emergency_stop" ||
		trip == incidentCanaryMarker || trip == scopedServiceMarker ||
		trip == incidentVerifiedHoldMarker) {
		return snap, ErrRecoveryRejected
	}
	if promote && trip != "operator_canary_verified_hold" {
		return snap, ErrRecoveryRejected
	}
	if snap.rawState != "" {
		snap.state, err = systemState(snap.rawState)
		if err != nil || validateSystemReceiptBinding(snap.policyReceipt, snap.state) != nil {
			return snap, ErrNotReady
		}
	} else if snap.policyReceipt != nil {
		return snap, ErrNotReady
	}
	snap.proof, err = s.health(ctx)
	if err != nil || s.stable.identity != snap.proof.stabilityIdentity() || s.stable.samples < 10 ||
		time.Since(s.stable.started) < 3*time.Second || time.Since(s.stable.last) > time.Second {
		return snap, errors.Join(ErrNotReady, err)
	}
	incidentID := ""
	if promote {
		if snap.policyReceipt == nil || !snap.state.ManualCanaryLocked || snap.state.CanarySourceID != source ||
			snap.state.CanaryProofSHA256 == "" {
			return snap, ErrNotReady
		}
		if _, err := m.verifiedIncidentAuthorization(snap.policyReceipt, snap.state); err != nil {
			return snap, err
		}
		if _, err := readCanaryWitness(ctx, s.db, snap.state); err != nil {
			return snap, err
		}
		outcome, err := systemCanaryOutcome(ctx, s.db, snap.state)
		if err != nil || outcome != "success" {
			return snap, errors.Join(ErrNotReady, err)
		}
		if err := requireManualCanaryRun(ctx, s.db, snap.state, source, snap.state.CanaryRunID,
			facts.ConfigSHA256, ds.TenantID); err != nil {
			return snap, err
		}
		incidentID = snap.policyReceipt.OriginalTripAuditID
	} else {
		incidentID, err = s.currentIncidentID(ctx, trip)
		if err != nil {
			return snap, err
		}
	}
	// A manually signed current-state recheck does not pretend to prove the
	// original cause or require complete December operational history. Retain
	// the exact original latch event plus bounded current tails. Automatic
	// migration keeps its unchanged complete-coverage requirements.
	guard, err := c.Client.XRevRangeN(ctx, c.prefix+"audit", "+", "-", 64).Result()
	if err != nil {
		return snap, err
	}
	control, err := c.Client.XRevRangeN(ctx, c.prefix+"control_audit", "+", "-", 64).Result()
	if err != nil {
		return snap, err
	}
	if len(guard) == 0 || len(control) == 0 {
		return snap, ErrNotReady
	}
	guardID, controlID := guard[0].ID, control[0].ID
	original, err := c.Client.XRangeN(ctx, c.prefix+"audit", incidentID, incidentID, 1).Result()
	if err != nil || len(original) != 1 || original[0].Values["event"] != "trip" {
		return snap, ErrNotReady
	}
	if !promote && original[0].Values["reason"] != trip {
		return snap, ErrNotReady
	}
	if promote {
		// Only new events since the accepted snapshot constrain promote. Old
		// acknowledged first cause stays preserved in the immutable epoch.
		guard, err = s.readIncidentStream(ctx, "audit", "("+snap.policyReceipt.GuardAuditID)
		if err != nil {
			return snap, err
		}
		control, err = s.readIncidentStream(ctx, "control_audit", "("+snap.policyReceipt.ControlAuditID)
		if err != nil {
			return snap, err
		}
	}
	for _, row := range append(append([]redis.XMessage(nil), guard...), control...) {
		if !promote && !incidentStreamAtOrAfter(row.ID, incidentID) {
			continue
		}
		reason, _ := row.Values["reason"].(string)
		if row.Values["event"] == "emergency_stop" || reason == "operator_emergency_stop" {
			return snap, ErrNotReady
		}
		if row.Values["event"] == "trip" && (promote || row.ID != incidentID) {
			return snap, ErrNotReady
		}
		if row.Values["event"] == "feishu_safety_stop" && reason != trip && reason != "automatic_permit_tripped" &&
			!automaticServiceRecoverableTrip(reason) {
			return snap, ErrNotReady
		}
	}
	evidence, err := json.Marshal(map[string]any{
		"guard": guard, "control": control, "original_trip_event": original[0],
		"prior_guard_id": incidentID, "prior_control_id": controlID,
		"original_trip_audit_id": incidentID, "manual_current_state_recheck": true,
		"historical_operational_coverage_complete": false,
	})
	if err != nil || len(evidence) > 256*1024 {
		return snap, ErrNotReady
	}
	snap.evidence = string(evidence)
	for i, key := range []string{"normal_service", "recovery", "observation_required", "recovery_required"} {
		snap.originals[i], err = systemRead(ctx, c.Client, c.prefix+key)
		if err != nil {
			return snap, err
		}
	}
	receiptDigest := digestBytes("")
	if snap.receipt != nil {
		receiptDigest, err = RecoveryDigest(snap.receipt)
		if err != nil {
			return snap, err
		}
	}
	policyEpoch, policyDigest := "", digestBytes("")
	if snap.policyReceipt != nil {
		policyEpoch = snap.policyReceipt.Epoch
		policyDigest, err = RecoveryDigest(snap.policyReceipt)
		if err != nil {
			return snap, err
		}
	}
	legacyDigest, err := RecoveryDigest(snap.originals)
	if err != nil {
		return snap, err
	}
	retry, err := incidentFailedObject(ds)
	if err != nil {
		return snap, err
	}
	if promote {
		retry = nil
	}
	now := time.Now().UnixMilli()
	snap.plan = IncidentAckPlan{
		Version: 1, PlanID: uuid.NewString(), Epoch: uuid.NewString(), ActorID: actor,
		ApprovalKeyID: m.keyID, Namespace: c.prefix, SourceID: source, ConfigSHA256: facts.ConfigSHA256,
		SourceFactsSHA256: facts.FactsSHA256, SourceAuthoritySHA256: authority.AuthorityHash,
		RuntimeSHA: c.Config.SourceSHA, WorkerID: snap.proof.WorkerID, WorkerValue: snap.proof.WorkerValue,
		MembershipRevision: snap.proof.MembershipRevision, ConsumerServerID: snap.proof.ConsumerServerIDs[0],
		GuardFingerprint: c.Guard.Fingerprint(), OriginalTrip: trip, OriginalTripAuditID: incidentID,
		GuardAuditID: guardID, ControlAuditID: controlID, EvidenceSHA256: digestBytes(snap.evidence),
		PriorStateSHA256: digestBytes(snap.rawState), PriorReceiptSHA256: receiptDigest,
		LegacyStateSHA256: legacyDigest, AcceptUnknownRootCause: true, HoldAfterCanary: !promote,
		AllowedSourceIDs: []string{source}, ApprovedDocumentRetry: retry,
		SyncDeletions: ds.SyncDeletions, SelectedResourceCount: facts.SelectedResourceCount,
		PriorPolicyEpoch: policyEpoch, PriorPolicyReceiptSHA256: policyDigest,
		CreatedMS: now, ExpiresMS: now + incidentApprovalWindowMS,
	}
	if snap.receipt != nil && snap.receipt.Phase == "prepared" {
		snap.plan.SupersededPreparedEpoch = snap.receipt.Epoch
		snap.plan.PreparedCommitReferenceSHA256 = digestBytes(snap.preparedReference)
	}
	return snap, nil
}

// PlanIncidentAck builds a reviewed single-source incident acknowledgment plan.
func (m *RecoveryManager) PlanIncidentAck(ctx context.Context, source, actor string) (IncidentAckPlan, error) {
	if m == nil || m.system == nil {
		return IncidentAckPlan{}, ErrRecoveryRejected
	}
	m.controller.mu.Lock()
	defer m.controller.mu.Unlock()
	snap, err := m.captureIncident(ctx, source, actor, false)
	return snap.plan, err
}

func validateIncidentPlanWindow(plan IncidentAckPlan, approval AutomaticIncidentApproval) error {
	now := time.Now().UnixMilli()
	if !canonicalSystemSource(plan.PlanID) || !canonicalSystemSource(plan.Epoch) ||
		plan.CreatedMS > now+incidentClockSkewMS ||
		plan.ExpiresMS <= now || approval.ExpiresMS <= now ||
		plan.ExpiresMS-plan.CreatedMS > incidentApprovalWindowMS {
		return ErrRecoveryRejected
	}
	return nil
}

// AcknowledgeIncident applies a signed single-source incident acknowledgment.
func (m *RecoveryManager) AcknowledgeIncident(ctx context.Context, plan IncidentAckPlan,
	approval AutomaticIncidentApproval, actor string,
) error {
	if m == nil || m.system == nil {
		return ErrRecoveryRejected
	}
	m.controller.mu.Lock()
	defer m.controller.mu.Unlock()
	if validateIncidentPlanWindow(plan, approval) != nil {
		return ErrRecoveryRejected
	}
	digest, err := RecoveryDigest(plan)
	if err != nil || verifyAutomaticIncidentSignature(m.key, m.keyID, "feishu_automatic_incident_ack_v1",
		actor, digest, plan.CreatedMS, plan.ExpiresMS, approval) != nil {
		return ErrRecoveryRejected
	}
	snap, err := m.captureIncident(ctx, plan.SourceID, actor, false)
	if err != nil {
		return err
	}
	snap.plan.PlanID, snap.plan.Epoch = plan.PlanID, plan.Epoch
	snap.plan.CreatedMS, snap.plan.ExpiresMS = plan.CreatedMS, plan.ExpiresMS
	if !reflect.DeepEqual(snap.plan, plan) {
		return ErrRecoveryRejected
	}
	if err := m.system.retirePreparedForPlan(ctx, snap, plan, digest); err != nil {
		return err
	}
	auth, err := json.Marshal(incidentManualAuthorization{Plan: plan, Approval: approval})
	if err != nil {
		return err
	}
	next := systemServiceState{
		Version: 1, Namespace: plan.Namespace, Epoch: plan.Epoch, RuntimeSHA: plan.RuntimeSHA,
		WorkerID: plan.WorkerID, WorkerValue: plan.WorkerValue, MembershipRevision: plan.MembershipRevision,
		ConsumerServerID:     plan.ConsumerServerID,
		ConsumerMetadataSHA1: snap.proof.Metadata["asynq:servers:{"+plan.WorkerID+":"+plan.ConsumerServerID+"}"],
		GuardFingerprint:     plan.GuardFingerprint, WireRetryOwnerVersion: 1, Phase: "canary",
		ManualCanaryLocked: true, HoldAfterCanary: true, AllowedSourceIDs: []string{plan.SourceID},
		CanarySourceID: plan.SourceID, CanaryStartedMS: time.Now().UnixMilli(),
	}
	raw, err := json.Marshal(next)
	if err != nil {
		return err
	}
	receipt := &systemServiceReceipt{
		Version: 1, Namespace: plan.Namespace, Epoch: plan.Epoch,
		RuntimeSHA: plan.RuntimeSHA, WorkerValue: plan.WorkerValue, Phase: "prepared", StateJSON: string(raw),
		PriorStateJSON: snap.rawState, OriginalTrip: plan.OriginalTrip, OriginalTripAuditID: plan.OriginalTripAuditID,
		OriginalNormal: snap.originals[0], OriginalRecovery: snap.originals[1], OriginalObserve: snap.originals[2],
		OriginalRequired: snap.originals[3], GuardAuditID: plan.GuardAuditID, ControlAuditID: plan.ControlAuditID,
		PriorPolicyEpoch: plan.PriorPolicyEpoch, EvidenceJSON: snap.evidence,
		CreatedMS: time.Now().UnixMilli(), IncidentOperation: "incident_ack",
		AllowedSourceIDs: []string{plan.SourceID}, ManualApprovalJSON: string(auth),
		ApprovedDocumentRetry: plan.ApprovedDocumentRetry,
	}
	if _, err := m.verifiedIncidentAuthorization(receipt, next); err != nil {
		return err
	}
	return m.system.commitIncidentReceipt(ctx, snap.proof, receipt, snap.receipt)
}

// PlanScopedPromote builds a signed promotion plan for the verified source.
func (m *RecoveryManager) PlanScopedPromote(ctx context.Context, source, actor string) (ScopedPromotePlan, error) {
	if m == nil || m.system == nil {
		return ScopedPromotePlan{}, ErrRecoveryRejected
	}
	m.controller.mu.Lock()
	defer m.controller.mu.Unlock()
	snap, err := m.captureIncident(ctx, source, actor, true)
	if err != nil {
		return ScopedPromotePlan{}, err
	}
	return ScopedPromotePlan{
		IncidentAckPlan: snap.plan, CanaryStateJSONSHA256: digestBytes(snap.rawState),
		CanaryWitnessSHA256: snap.state.CanaryProofSHA256,
	}, nil
}

// PromoteScopedService activates only the signed source scope.
func (m *RecoveryManager) PromoteScopedService(ctx context.Context, plan ScopedPromotePlan,
	approval AutomaticIncidentApproval, actor string,
) error {
	if m == nil || m.system == nil {
		return ErrRecoveryRejected
	}
	m.controller.mu.Lock()
	defer m.controller.mu.Unlock()
	if validateIncidentPlanWindow(plan.IncidentAckPlan, approval) != nil {
		return ErrRecoveryRejected
	}
	digest, err := RecoveryDigest(plan)
	if err != nil || verifyAutomaticIncidentSignature(m.key, m.keyID, "feishu_automatic_scoped_promote_v1",
		actor, digest, plan.CreatedMS, plan.ExpiresMS, approval) != nil {
		return ErrRecoveryRejected
	}
	snap, err := m.captureIncident(ctx, plan.SourceID, actor, true)
	if err != nil {
		return err
	}
	snap.plan.PlanID, snap.plan.Epoch = plan.PlanID, plan.Epoch
	snap.plan.CreatedMS, snap.plan.ExpiresMS = plan.CreatedMS, plan.ExpiresMS
	current := ScopedPromotePlan{
		IncidentAckPlan: snap.plan, CanaryStateJSONSHA256: digestBytes(snap.rawState),
		CanaryWitnessSHA256: snap.state.CanaryProofSHA256,
	}
	if !reflect.DeepEqual(current, plan) || plan.ApprovedDocumentRetry != nil || plan.HoldAfterCanary {
		return ErrRecoveryRejected
	}
	if err := m.system.retirePreparedForPlan(ctx, snap, plan.IncidentAckPlan, digest); err != nil {
		return err
	}
	auth, err := json.Marshal(scopedManualAuthorization{Plan: plan, Approval: approval})
	if err != nil {
		return err
	}
	next := systemServiceState{
		Version: 1, Namespace: plan.Namespace, Epoch: plan.Epoch, RuntimeSHA: plan.RuntimeSHA,
		WorkerID: plan.WorkerID, WorkerValue: plan.WorkerValue,
		MembershipRevision: plan.MembershipRevision, ConsumerServerID: plan.ConsumerServerID,
		ConsumerMetadataSHA1: snap.proof.Metadata["asynq:servers:{"+plan.WorkerID+":"+plan.ConsumerServerID+"}"],
		GuardFingerprint:     plan.GuardFingerprint, WireRetryOwnerVersion: 1,
		Phase: "scoped_normal", AllowedSourceIDs: []string{plan.SourceID},
	}
	raw, err := json.Marshal(next)
	if err != nil {
		return err
	}
	receipt := &systemServiceReceipt{
		Version: 1, Namespace: plan.Namespace, Epoch: plan.Epoch,
		RuntimeSHA: plan.RuntimeSHA, WorkerValue: plan.WorkerValue, Phase: "prepared", StateJSON: string(raw),
		PriorStateJSON: snap.rawState, OriginalTrip: plan.OriginalTrip, OriginalTripAuditID: plan.OriginalTripAuditID,
		OriginalNormal: snap.originals[0], OriginalRecovery: snap.originals[1], OriginalObserve: snap.originals[2],
		OriginalRequired: snap.originals[3], GuardAuditID: plan.GuardAuditID, ControlAuditID: plan.ControlAuditID,
		PriorPolicyEpoch: plan.PriorPolicyEpoch, EvidenceJSON: snap.evidence,
		CreatedMS: time.Now().UnixMilli(), IncidentOperation: "scoped_promote",
		AllowedSourceIDs: []string{plan.SourceID}, ScopedApprovalJSON: string(auth),
		ScopedWitnessStateJSON: snap.rawState,
	}
	return m.system.commitIncidentReceipt(ctx, snap.proof, receipt, snap.receipt)
}

// The same SQL prepared -> existing Redis migration CAS/journal/reference ->
// verifyPreparedCommit -> SQL active protocol. No inline runner or permit write.
func (s *automaticService) commitIncidentReceipt(ctx context.Context, proof systemHealthProof,
	receipt, previous *systemServiceReceipt,
) error {
	if receipt == nil || (receipt.IncidentOperation != "incident_ack" &&
		receipt.IncidentOperation != "scoped_promote" &&
		receipt.IncidentOperation != "scoped_restart") ||
		len(receipt.AllowedSourceIDs) != 1 {
		return ErrRecoveryRejected
	}
	if err := prepareSystemReceipt(ctx, s.db, receipt, previous); err != nil {
		return err
	}
	return s.commitPreparedIncidentReceipt(ctx, proof, receipt)
}

func (s *automaticService) commitPreparedIncidentReceipt(ctx context.Context, proof systemHealthProof,
	receipt *systemServiceReceipt,
) error {
	args, err := systemProofArgs(proof)
	if err != nil {
		return err
	}
	digest, err := RecoveryDigest(receipt)
	if err != nil {
		return err
	}
	args = append(args, receipt.OriginalTrip, receipt.PriorStateJSON, receipt.OriginalNormal,
		receipt.OriginalRecovery, receipt.OriginalObserve, receipt.StateJSON, digest, receipt.EvidenceJSON,
		receipt.GuardAuditID, receipt.ControlAuditID, receipt.RetiredNormal, receipt.OriginalRequired,
		receipt.OriginalTripAuditID, receipt.IncidentOperation, receipt.AllowedSourceIDs[0])
	keys := append(s.healthKeys(), s.c.prefix+"trip", s.c.prefix+"system_service", s.c.prefix+"normal_service",
		s.c.prefix+"recovery", s.c.prefix+"observation_required", s.c.prefix+"inflight",
		"asynq:{approved_sync}:active", "asynq:{sync}:active", s.c.prefix+"system_journal",
		s.c.prefix+"audit", s.c.prefix+"control_audit", s.c.prefix+"recovery_required", s.c.Guard.PermitKey(),
		s.c.prefix+"system_commit:"+receipt.Epoch)
	if err := migrateSystemService.Eval(ctx, s.c.Client, keys, args...).Err(); err != nil {
		return err
	}
	if err := s.verifyPreparedCommit(ctx, proof, *receipt); err != nil {
		return err
	}
	return acknowledgeSystemReceipt(ctx, s.db, *receipt)
}

// AbortIncidentCanary A fresh Web administrator with live target management authority can stop
// immediately; abort never needs a private signing key or a replacement Guard.
func (m *RecoveryManager) AbortIncidentCanary(ctx context.Context, source, actor string) error {
	if m == nil || m.system == nil {
		return ErrRecoveryRejected
	}
	m.controller.mu.Lock()
	defer m.controller.mu.Unlock()
	if _, err := m.incidentWebOperator(ctx, source, actor); err != nil {
		return err
	}
	namespace := strings.TrimSuffix(strings.TrimPrefix(m.controller.prefix, "feishu:safety:{"), "}:")
	return feishusafety.EmergencyBlock(ctx, m.controller.Client, namespace)
}

type incidentPreparedError struct {
	code, epoch string
}

func (e *incidentPreparedError) Error() string {
	return e.code
}

func (e *incidentPreparedError) Unwrap() error {
	return ErrNotReady
}

func expectedSystemReceiptTrip(receipt systemServiceReceipt) string {
	switch receipt.IncidentOperation {
	case "incident_ack":
		return incidentCanaryMarker
	case "scoped_promote", "scoped_restart":
		return scopedServiceMarker
	default:
		return ""
	}
}

// Returns the immutable logical active policy that the pending plan observed.
// The separately signed digest proves this header was the executable pointer
// before preparation; converting its frozen Phase is not current permission.
func (m *RecoveryManager) preparedPriorPolicy(ctx context.Context,
	pending *systemServiceReceipt,
) (*systemServiceReceipt, error) {
	if pending == nil || pending.Phase != "prepared" {
		return nil, ErrNotReady
	}
	candidate, err := systemState(pending.StateJSON)
	if err != nil {
		return nil, err
	}
	var plan IncidentAckPlan
	var approvalExpires int64
	switch pending.IncidentOperation {
	case "incident_ack":
		auth, err := m.verifiedIncidentAuthorization(pending, candidate)
		if err != nil {
			return nil, err
		}
		plan = auth.Plan
		approvalExpires = auth.Approval.ExpiresMS
	case "scoped_promote":
		var auth scopedManualAuthorization
		if json.Unmarshal([]byte(pending.ScopedApprovalJSON), &auth) != nil {
			return nil, ErrRecoveryRejected
		}
		digest, err := RecoveryDigest(auth.Plan)
		if err != nil || verifyAutomaticIncidentSignature(m.key, m.keyID,
			"feishu_automatic_scoped_promote_v1", auth.Plan.ActorID, digest,
			auth.Plan.CreatedMS, auth.Plan.ExpiresMS, auth.Approval) != nil {
			return nil, ErrRecoveryRejected
		}
		plan = auth.Plan.IncidentAckPlan
		approvalExpires = auth.Approval.ExpiresMS
	default:
		return nil, ErrNotReady
	}
	logical := *pending
	logical.Phase = "active" // Validation only; never written or executable.
	legacyDigest, err := RecoveryDigest([4]string{
		pending.OriginalNormal, pending.OriginalRecovery, pending.OriginalObserve, pending.OriginalRequired,
	})
	if err != nil || validateSystemReceiptBinding(&logical, candidate) != nil ||
		plan.Epoch != pending.Epoch || plan.Namespace != pending.Namespace ||
		plan.SourceID != automaticIncidentTargetSource ||
		plan.RuntimeSHA != candidate.RuntimeSHA || plan.WorkerID != candidate.WorkerID ||
		plan.WorkerValue != candidate.WorkerValue || plan.MembershipRevision != candidate.MembershipRevision ||
		plan.ConsumerServerID != candidate.ConsumerServerID || plan.GuardFingerprint != candidate.GuardFingerprint ||
		plan.OriginalTrip != pending.OriginalTrip || plan.OriginalTripAuditID != pending.OriginalTripAuditID ||
		plan.GuardAuditID != pending.GuardAuditID || plan.ControlAuditID != pending.ControlAuditID ||
		plan.EvidenceSHA256 != digestBytes(pending.EvidenceJSON) || plan.LegacyStateSHA256 != legacyDigest ||
		!sameSystemSourceSet(plan.AllowedSourceIDs, pending.AllowedSourceIDs) ||
		plan.PriorStateSHA256 != digestBytes(pending.PriorStateJSON) ||
		plan.PriorPolicyEpoch != pending.PriorPolicyEpoch ||
		pending.CreatedMS+incidentClockSkewMS < plan.CreatedMS || pending.CreatedMS > approvalExpires {
		return nil, ErrRecoveryRejected
	}
	if pending.PriorStateJSON == "" {
		if plan.PriorPolicyEpoch != "" || plan.PriorPolicyReceiptSHA256 != digestBytes("") {
			return nil, ErrRecoveryRejected
		}
		return nil, nil
	}
	priorState, err := systemState(pending.PriorStateJSON)
	if err != nil || priorState.Epoch != plan.PriorPolicyEpoch {
		return nil, ErrRecoveryRejected
	}
	var row types.SystemSetting
	if err := m.system.db.WithContext(ctx).First(&row, "key=?",
		systemServiceSetting+".epoch."+plan.PriorPolicyEpoch).Error; err != nil {
		return nil, err
	}
	var prior systemServiceReceipt
	if json.Unmarshal(row.Value, &prior) != nil || prior.Phase != "prepared" ||
		prior.Epoch != plan.PriorPolicyEpoch {
		return nil, ErrRecoveryRejected
	}
	prior.Phase = "active"
	digest, err := RecoveryDigest(prior)
	if err != nil || digest != plan.PriorPolicyReceiptSHA256 ||
		validateSystemReceiptBinding(&prior, priorState) != nil {
		return nil, ErrRecoveryRejected
	}
	return &prior, nil
}

func (s *automaticService) validateRetiredReference(ctx context.Context,
	receipt *systemServiceReceipt, reference string,
) error {
	digest, err := RecoveryDigest(receipt)
	if err != nil {
		return err
	}
	prefix := "retired:" + digest + ":"
	if !strings.HasPrefix(reference, prefix) {
		return ErrNotReady
	}
	id := strings.TrimPrefix(reference, prefix)
	rows, err := s.c.Client.XRangeN(ctx, s.c.prefix+"system_journal", id, id, 1).Result()
	if err != nil || len(rows) != 1 {
		return errors.Join(ErrNotReady, err)
	}
	fields := rows[0].Values
	if fields["event"] != "automatic_service_prepared_retired" ||
		fields["epoch"] != receipt.Epoch || fields["sql_receipt_sha256"] != digest ||
		fields["prior_state_sha256"] != digestBytes(receipt.PriorStateJSON) ||
		fields["original_trip"] != receipt.OriginalTrip {
		return ErrNotReady
	}
	return nil
}

// This is read-only classification, never a replay of an approval. The atomic
// read must see the exact prior root, original stop, absent permit and no work.
// An existing reference is immutable and must be either a proven full commit
// or a proven retirement record; all other states stay ambiguous/closed.
func (s *automaticService) inspectIncidentPrepared(ctx context.Context,
	receipt *systemServiceReceipt, raw, trip string,
) (string, string, error) {
	probe, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	values, err := redis.NewScript(`
return {redis.call('GET',KEYS[1]) or '',redis.call('GET',KEYS[2]) or '',
redis.call('GET',KEYS[3]) or '',redis.call('EXISTS',KEYS[3]),redis.call('EXISTS',KEYS[4]),
redis.call('HLEN',KEYS[5]),redis.call('LLEN',KEYS[6]),redis.call('LLEN',KEYS[7])}
`).Eval(probe, s.c.Client, []string{
		s.c.prefix + "system_service", s.c.prefix + "trip",
		s.c.prefix + "system_commit:" + receipt.Epoch, s.c.Guard.PermitKey(), s.c.prefix + "inflight",
		"asynq:{approved_sync}:active", "asynq:{sync}:active",
	}).Slice()
	if err != nil {
		return "", "", err
	}
	if len(values) != 8 || fmt.Sprint(values[0]) != raw || fmt.Sprint(values[1]) != trip {
		return "", "", &incidentPreparedError{code: "incident_prepared_snapshot_changed", epoch: receipt.Epoch}
	}
	reference := fmt.Sprint(values[2])
	exists := fmt.Sprint(values[3]) == "1"
	if raw == receipt.StateJSON && trip == expectedSystemReceiptTrip(*receipt) && exists &&
		!strings.HasPrefix(reference, "retired:") {
		return "needs_lookup", reference, nil // Only verifyPreparedCommit can prove the complete commit.
	}
	if raw != receipt.PriorStateJSON || trip != receipt.OriginalTrip {
		return "", "", &incidentPreparedError{code: "incident_prepared_ambiguous", epoch: receipt.Epoch}
	}
	for _, value := range values[4:] {
		if fmt.Sprint(value) != "0" {
			return "", "", ErrNotReady
		}
	}
	if !exists {
		return "uncommitted", "", nil
	}
	if s.validateRetiredReference(probe, receipt, reference) != nil {
		return "", "", &incidentPreparedError{code: "incident_prepared_reference_unknown", epoch: receipt.Epoch}
	}
	return "retired", reference, nil
}

// A fresh signed plan may supersede ONLY a proven nonexecutable prepared
// pointer. Fence delayed old CAS first using its existing commit key: the
// original migration Lua rejects ANY existing key before mutation. SET NX
// creates a retirement reference only when there was no commit reference and
// NEVER rewrites an existing actual commit or immutable SQL epoch.
func (s *automaticService) retirePreparedForPlan(ctx context.Context, snap incidentSnapshot,
	plan IncidentAckPlan, signedPlanDigest string,
) error {
	old := snap.receipt
	if old == nil || old.Phase != "prepared" {
		return nil
	}
	if plan.SupersededPreparedEpoch != old.Epoch ||
		plan.PreparedCommitReferenceSHA256 != digestBytes(snap.preparedReference) {
		return ErrRecoveryRejected
	}
	if snap.preparedDisposition == "retired" {
		disposition, reference, err := s.inspectIncidentPrepared(ctx, old, snap.rawState, plan.OriginalTrip)
		if err != nil || disposition != "retired" || reference != snap.preparedReference {
			return errors.Join(ErrNotReady, err)
		}
		return nil
	}
	if snap.preparedDisposition != "uncommitted" {
		return ErrNotReady
	}
	args, err := systemProofArgs(snap.proof)
	if err != nil {
		return err
	}
	oldDigest, err := RecoveryDigest(old)
	if err != nil {
		return err
	}
	args = append(args, old.PriorStateJSON, old.OriginalTrip, old.Epoch, oldDigest,
		digestBytes(old.PriorStateJSON), plan.Epoch, signedPlanDigest)
	keys := append(s.healthKeys(), s.c.prefix+"system_service", s.c.prefix+"trip",
		s.c.prefix+"system_commit:"+old.Epoch, s.c.Guard.PermitKey(), s.c.prefix+"inflight",
		"asynq:{approved_sync}:active", "asynq:{sync}:active", s.c.prefix+"system_journal")
	probe, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return redis.NewScript(systemHealthLua+`
if (redis.call('GET',KEYS[6]) or '')~=ARGV[5] or (redis.call('GET',KEYS[7]) or '')~=ARGV[6] or
redis.call('EXISTS',KEYS[8])~=0 or redis.call('EXISTS',KEYS[9])~=0 or
redis.call('HLEN',KEYS[10])~=0 or redis.call('LLEN',KEYS[11])~=0 or redis.call('LLEN',KEYS[12])~=0 then
return redis.error_reply('SYSTEM_PREPARED_RETIREMENT_CHANGED') end
local id=redis.call('XADD',KEYS[13],'*','event','automatic_service_prepared_retired',
'epoch',ARGV[7],'sql_receipt_sha256',ARGV[8],'prior_state_sha256',ARGV[9],
'original_trip',ARGV[6],'proposed_epoch',ARGV[10],'signed_plan_sha256',ARGV[11])
redis.call('SET',KEYS[8],'retired:'..ARGV[8]..':'..id,'NX');return 1
`).Eval(probe, s.c.Client, keys, args...).Err()
}

// Controller-only historical acknowledgment. A negative proof never replays
// the old signature/CAS: it requires a fresh signed plan and retirement fence.
// verifyPreparedCommit checks exact state, expected trip, reference, untrimmed
// journal, retired legacy grant, required epoch and absence of any permit.
func (s *automaticService) lookupIncidentPrepared(ctx context.Context, proof systemHealthProof,
	receipt *systemServiceReceipt, raw, trip string,
) error {
	if receipt == nil || receipt.Phase != "prepared" || s.c.steadyManager == nil {
		return ErrNotReady
	}
	disposition, _, err := s.inspectIncidentPrepared(ctx, receipt, raw, trip)
	if err != nil {
		return err
	}
	if disposition != "needs_lookup" {
		return &incidentPreparedError{code: "incident_prepared_new_plan_required", epoch: receipt.Epoch}
	}
	if _, err := s.c.steadyManager.preparedPriorPolicy(ctx, receipt); err != nil {
		return err
	}
	if err := s.verifyPreparedCommit(ctx, proof, *receipt); err != nil {
		return err
	}
	return acknowledgeSystemReceipt(ctx, s.db, *receipt)
}

// IncidentFailureDetails returns fixed protocol codes only. Dependency errors
// never disclose SQL, URLs, headers, credentials or document contents to HTTP.
func IncidentFailureDetails(cause error) (code, epoch string) {
	var prepared *incidentPreparedError
	if errors.As(cause, &prepared) {
		return prepared.code, prepared.epoch
	}
	switch {
	case errors.Is(cause, ErrRecoveryRejected):
		return "incident_authorization_rejected", ""
	case errors.Is(cause, ErrNormalQueueStopped):
		return "incident_stop_preserved", ""
	case errors.Is(cause, ErrNotReady):
		return "incident_not_ready", ""
	default:
		return "incident_dependency_unavailable", ""
	}
}

// A scoped policy is durable after its fresh, independent promote signature.
// Restarts refer back to that exact immutable authorization epoch; neither a
// child receipt nor a new worker can enlarge its source set or change budgets.
func (s *automaticService) verifiedScopedAuthorization(ctx context.Context, db *gorm.DB,
	state systemServiceState, receipt *systemServiceReceipt,
) (*scopedManualAuthorization, error) {
	m := s.c.steadyManager
	if m == nil || receipt == nil || receipt.ScopedApprovalJSON == "" || len(receipt.ScopedApprovalJSON) > 32*1024 ||
		receipt.ApprovedDocumentRetry != nil || state.ManualCanaryLocked || state.HoldAfterCanary ||
		len(state.AllowedSourceIDs) != 1 {
		return nil, ErrRecoveryRejected
	}
	var auth scopedManualAuthorization
	if json.Unmarshal([]byte(receipt.ScopedApprovalJSON), &auth) != nil {
		return nil, ErrRecoveryRejected
	}
	p := auth.Plan
	digest, err := RecoveryDigest(p)
	if err != nil || verifyAutomaticIncidentSignature(m.key, m.keyID, "feishu_automatic_scoped_promote_v1",
		p.ActorID, digest, p.CreatedMS, p.ExpiresMS, auth.Approval) != nil ||
		p.Version != 1 || !canonicalSystemSource(p.Epoch) || p.Namespace != state.Namespace ||
		p.SourceID != state.AllowedSourceIDs[0] || p.GuardFingerprint != state.GuardFingerprint ||
		p.HoldAfterCanary || p.ApprovedDocumentRetry != nil ||
		!sameSystemSourceSet(p.AllowedSourceIDs, state.AllowedSourceIDs) ||
		!sameSystemSourceSet(receipt.AllowedSourceIDs, state.AllowedSourceIDs) ||
		p.CanaryStateJSONSHA256 != digestBytes(receipt.ScopedWitnessStateJSON) {
		return nil, ErrRecoveryRejected
	}
	var originRow types.SystemSetting
	if err := db.WithContext(ctx).First(&originRow, "key=?", systemServiceSetting+".epoch."+p.Epoch).Error; err != nil {
		return nil, err
	}
	var origin systemServiceReceipt
	if json.Unmarshal(originRow.Value, &origin) != nil || origin.Version != 1 || origin.Phase != "prepared" ||
		origin.Epoch != p.Epoch || origin.IncidentOperation != "scoped_promote" ||
		origin.ScopedApprovalJSON != receipt.ScopedApprovalJSON ||
		origin.ScopedWitnessStateJSON != receipt.ScopedWitnessStateJSON ||
		origin.CreatedMS+incidentClockSkewMS < p.CreatedMS ||
		origin.CreatedMS > auth.Approval.ExpiresMS {
		return nil, ErrRecoveryRejected
	}
	held, err := systemState(receipt.ScopedWitnessStateJSON)
	if err != nil || held.CanarySourceID != p.SourceID || held.CanaryProofSHA256 != p.CanaryWitnessSHA256 ||
		held.GuardFingerprint != state.GuardFingerprint || !held.ManualCanaryLocked ||
		held.Phase != "blocked" {
		return nil, ErrRecoveryRejected
	}
	if _, err := readCanaryWitness(ctx, db, held); err != nil {
		return nil, err
	}
	return &auth, nil
}

func (s *automaticService) verifyIncidentState(ctx context.Context, db *gorm.DB,
	state systemServiceState, receipt *systemServiceReceipt,
) error {
	if receipt == nil {
		return ErrNotReady
	}
	if !restrictedSystemSource(state) {
		if receipt.IncidentOperation != "" || receipt.ManualApprovalJSON != "" || receipt.ScopedApprovalJSON != "" ||
			receipt.ApprovedDocumentRetry != nil {
			return ErrRecoveryRejected
		}
		return nil
	}
	if s.c.Guard.LocalClosed() {
		return ErrRecoveryRejected
	}
	if state.ManualCanaryLocked {
		m := s.c.steadyManager
		if m == nil || receipt.IncidentOperation != "incident_ack" {
			return ErrRecoveryRejected
		}
		auth, err := m.verifiedIncidentAuthorization(receipt, state)
		if err != nil {
			return err
		}
		bound, err := systemState(receipt.StateJSON)
		if err != nil || bound.CanaryStartedMS <= 0 || bound.CanaryStartedMS != state.CanaryStartedMS ||
			receipt.CreatedMS+incidentClockSkewMS < auth.Plan.CreatedMS ||
			receipt.CreatedMS > auth.Approval.ExpiresMS {
			return ErrRecoveryRejected
		}
		if state.CanaryRunID != "" {
			reservation, err := readManualCanaryRun(ctx, db, state)
			if err != nil || reservation == nil || reservation.RunID != state.CanaryRunID ||
				reservation.ConfigSHA256 != auth.Plan.ConfigSHA256 {
				return errors.Join(ErrRecoveryRejected, err)
			}
		}
		if state.Phase == "blocked" && state.CanaryProofSHA256 != "" {
			if _, err := readCanaryWitness(ctx, db, state); err != nil {
				return err
			}
		}
		return nil
	}
	if receipt.IncidentOperation != "scoped_promote" && receipt.IncidentOperation != "scoped_restart" {
		return ErrRecoveryRejected
	}
	if _, err := s.verifiedScopedAuthorization(ctx, db, state, receipt); err != nil {
		return err
	}
	if receipt.IncidentOperation == "scoped_restart" && state.Phase == "scoped_normal" {
		if _, err := readCanaryWitness(ctx, db, state); err != nil {
			return err
		}
	}
	return nil
}

func (s *automaticService) checkIncidentSourceConfig(ctx context.Context, tx *gorm.DB,
	state systemServiceState, source, config string,
) error {
	if !restrictedSystemSource(state) {
		return nil
	}
	work := s.db
	if tx != nil {
		work = tx
	}
	receipt, err := checkedSystemReceipt(ctx, work, state)
	if err != nil {
		return err
	}
	if state.ManualCanaryLocked {
		auth, err := s.c.steadyManager.verifiedIncidentAuthorization(receipt, state)
		if err != nil {
			return err
		}
		if auth.Plan.SourceID != source || auth.Plan.ConfigSHA256 != config {
			return feishusafety.ErrSourceAdmissionChanged
		}
		return nil
	}
	auth, err := s.verifiedScopedAuthorization(ctx, work, state, receipt)
	if err != nil {
		return err
	}
	if auth.Plan.SourceID != source || auth.Plan.ConfigSHA256 != config {
		return feishusafety.ErrSourceAdmissionChanged
	}
	return nil
}

// Bind the controller's observation to the one SQL-reserved run, even when a
// queue reply was lost or no worker ever registered it. This grants no source
// registration or outbound permission. Ack's original timeout never resets.
func (s *automaticService) observeManualCanaryRun(ctx context.Context, state systemServiceState, raw string) error {
	if !state.ManualCanaryLocked || state.Phase != "canary" {
		return nil
	}
	if time.Now().UnixMilli()-state.CanaryStartedMS >= 300000 {
		return s.closeControlledCanary(ctx, state, raw, "operator_manual_canary_closed")
	}
	if state.CanaryRunID != "" {
		return nil
	}
	reserved, err := readManualCanaryRun(ctx, s.db, state)
	if err != nil || reserved == nil {
		return err
	}
	var log types.SyncLog
	if err := s.db.WithContext(ctx).First(&log, "id=? AND data_source_id=? AND tenant_id=?",
		reserved.RunID, reserved.SourceID, reserved.TenantID).Error; err != nil {
		return err
	}
	if log.Trigger != "manual" {
		return ErrRecoveryRejected
	}
	state.CanaryRunID = reserved.RunID
	encoded, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return redis.NewScript(`
if redis.call('GET',KEYS[1])~=ARGV[1] or redis.call('GET',KEYS[2])~='operator_incident_canary_active' then
return redis.error_reply('SYSTEM_CANARY_CHANGED') end
redis.call('XADD',KEYS[3],'*','event','manual_canary_sql_run_bound','epoch',ARGV[3],'run_id',ARGV[4])
redis.call('SET',KEYS[1],ARGV[2]);return 1`).Eval(ctx, s.c.Client,
		[]string{s.c.prefix + "system_service", s.c.prefix + "trip", s.c.prefix + "system_journal"},
		raw, string(encoded), state.Epoch, reserved.RunID).Err()
}

func (s *automaticService) closeControlledCanary(
	ctx context.Context, state systemServiceState, raw, reason string,
) error {
	expected := scopedServiceMarker
	if state.ManualCanaryLocked {
		expected = incidentCanaryMarker
	}
	next := state
	next.Phase = "blocked"
	encoded, err := json.Marshal(next)
	if err != nil {
		return err
	}
	// Denial writes precede audit, so a Redis stream failure cannot retain
	// permission. The error remains visible and no closure success is claimed.
	err = redis.NewScript(`
if redis.call('GET',KEYS[1])~=ARGV[1] or redis.call('GET',KEYS[2])~=ARGV[3] then
return redis.error_reply('SYSTEM_CANARY_CHANGED') end
redis.call('DEL',KEYS[3]);redis.call('SET',KEYS[2],ARGV[4]);redis.call('SET',KEYS[1],ARGV[2])
redis.call('XADD',KEYS[4],'*','event','controlled_canary_closed','epoch',ARGV[5],'reason',ARGV[4])
redis.call('XADD',KEYS[5],'MAXLEN','~',1000,'*','event','trip','reason',ARGV[4],'replaced_managed_marker',ARGV[3])
return 1`).Eval(ctx, s.c.Client, []string{
		s.c.prefix + "system_service", s.c.prefix + "trip", s.c.Guard.PermitKey(),
		s.c.prefix + "system_journal", s.c.prefix + "audit",
	}, raw, string(encoded), expected, reason, state.Epoch).Err()
	if err != nil {
		return err
	}
	// Existing fence invalidates any still-live claim/publication; no queued
	// delivery or cursor is removed or replayed.
	return errors.Join(ErrNormalQueueStopped, s.c.Stop(ctx))
}

// Human operations are lookup-only. A negative proof needs a new signed plan
// and the r1 retirement fence; it never replays an old human authorization.
// Automatic requalification of an already scoped service may either complete
// its unchanged prepared CAS (same incarnation/revision) or retire an
// uncommitted predecessor prepared epoch with SET NX before minting a fresh
// scoped_restart epoch for the current healthy worker under the same immutable
// prior active scoped policy.
func (s *automaticService) reconcileIncidentPrepared(
	ctx context.Context, proof systemHealthProof, receipt *systemServiceReceipt, raw, trip string,
) error {
	if receipt == nil || receipt.Phase != "prepared" {
		return ErrNotReady
	}
	if receipt.IncidentOperation == "incident_ack" || receipt.IncidentOperation == "scoped_promote" {
		return s.lookupIncidentPrepared(ctx, proof, receipt, raw, trip)
	}
	if receipt.IncidentOperation != "scoped_restart" {
		return ErrRecoveryRejected
	}
	bound, err := systemState(receipt.StateJSON)
	if err != nil {
		return err
	}
	if err := s.verifyIncidentState(ctx, s.db, bound, receipt); err != nil {
		return err
	}
	disposition, _, err := s.inspectIncidentPrepared(ctx, receipt, raw, trip)
	if err != nil {
		return err
	}
	if disposition == "needs_lookup" {
		if err := s.verifyPreparedCommit(ctx, proof, *receipt); err != nil {
			return err
		}
		return acknowledgeSystemReceipt(ctx, s.db, *receipt)
	}
	if (disposition != "uncommitted" && disposition != "retired") ||
		trip != scopedServiceMarker || receipt.OriginalTrip != scopedServiceMarker ||
		raw != receipt.PriorStateJSON {
		return ErrNotReady
	}
	sameIdentity := bound.RuntimeSHA == s.c.Config.SourceSHA &&
		bound.WorkerValue == proof.WorkerValue &&
		bound.MembershipRevision == proof.MembershipRevision &&
		bound.ConsumerServerID == proof.ConsumerServerIDs[0]
	if sameIdentity && disposition == "uncommitted" {
		if err := s.incidentQuiescent(ctx); err != nil {
			return err
		}
		// Live facts are re-read rather than using a payload or a historical owner.
		auth, err := s.verifiedScopedAuthorization(ctx, s.db, bound, receipt)
		if err != nil {
			return err
		}
		facts, err := RecoveryFactsFromDatabase(ctx, s.db, auth.Plan.SourceID)
		if err != nil {
			return err
		}
		if (!facts.Eligible && !facts.RetryEligible) || facts.ConfigSHA256 != auth.Plan.ConfigSHA256 {
			return ErrRecoveryRejected
		}
		// SQL preparation is already immutable. Do not INSERT it again or change
		// its snapshot; CAS still rejects changed audit/queue/legacy state.
		return s.commitPreparedIncidentReceipt(ctx, proof, receipt)
	}
	priorState, priorPolicy, err := s.loadPriorScopedPolicy(ctx, receipt)
	if err != nil {
		return err
	}
	s.c.Guard.SuspendDependency(true)
	if err := s.c.Client.Del(ctx, s.c.Guard.PermitKey()).Err(); err != nil {
		return err
	}
	if err := s.c.Stop(ctx); err != nil {
		return err
	}
	if err := s.incidentQuiescent(ctx); err != nil {
		return err
	}
	nextEpoch := uuid.NewString()
	if disposition == "uncommitted" {
		if err := s.retirePreparedScopedRestart(ctx, proof, receipt, nextEpoch); err != nil {
			return err
		}
	}
	return s.migrateScopedServiceWithPrevious(
		ctx, proof, raw, trip, priorState, priorPolicy, receipt, nextEpoch,
	)
}

func (s *automaticService) loadPriorScopedPolicy(
	ctx context.Context, pending *systemServiceReceipt,
) (systemServiceState, *systemServiceReceipt, error) {
	if pending == nil || pending.Phase != "prepared" || pending.IncidentOperation != "scoped_restart" ||
		!canonicalSystemSource(pending.PriorPolicyEpoch) || pending.PriorStateJSON == "" {
		return systemServiceState{}, nil, ErrNotReady
	}
	priorState, err := systemState(pending.PriorStateJSON)
	if err != nil || priorState.Epoch != pending.PriorPolicyEpoch ||
		priorState.Namespace != pending.Namespace || priorState.ManualCanaryLocked ||
		len(priorState.AllowedSourceIDs) != 1 ||
		!sameSystemSourceSet(priorState.AllowedSourceIDs, pending.AllowedSourceIDs) ||
		priorState.GuardFingerprint != s.c.Guard.Fingerprint() {
		return systemServiceState{}, nil, ErrRecoveryRejected
	}
	var row types.SystemSetting
	if err := s.db.WithContext(ctx).First(
		&row, "key=?", systemServiceSetting+".epoch."+pending.PriorPolicyEpoch,
	).Error; err != nil {
		return systemServiceState{}, nil, err
	}
	var prior systemServiceReceipt
	if json.Unmarshal(row.Value, &prior) != nil || prior.Version != 1 || prior.Phase != "prepared" ||
		prior.Epoch != pending.PriorPolicyEpoch ||
		(prior.IncidentOperation != "scoped_promote" && prior.IncidentOperation != "scoped_restart") ||
		prior.ScopedApprovalJSON != pending.ScopedApprovalJSON ||
		prior.ScopedWitnessStateJSON != pending.ScopedWitnessStateJSON ||
		!sameSystemSourceSet(prior.AllowedSourceIDs, pending.AllowedSourceIDs) {
		return systemServiceState{}, nil, ErrRecoveryRejected
	}
	logical := prior
	logical.Phase = "active" // Read-only policy verification; never written back to SQL.
	if validateSystemReceiptBinding(&logical, priorState) != nil {
		return systemServiceState{}, nil, ErrRecoveryRejected
	}
	if err := s.verifyIncidentState(ctx, s.db, priorState, &logical); err != nil {
		return systemServiceState{}, nil, err
	}
	return priorState, &logical, nil
}

func (s *automaticService) retirePreparedScopedRestart(
	ctx context.Context, proof systemHealthProof, old *systemServiceReceipt, nextEpoch string,
) error {
	if old == nil || old.Phase != "prepared" || old.IncidentOperation != "scoped_restart" ||
		old.OriginalTrip != scopedServiceMarker || !canonicalSystemSource(nextEpoch) {
		return ErrRecoveryRejected
	}
	args, err := systemProofArgs(proof)
	if err != nil {
		return err
	}
	oldDigest, err := RecoveryDigest(old)
	if err != nil {
		return err
	}
	args = append(args, old.PriorStateJSON, old.OriginalTrip, old.Epoch, oldDigest,
		digestBytes(old.PriorStateJSON), nextEpoch, "")
	keys := append(s.healthKeys(), s.c.prefix+"system_service", s.c.prefix+"trip",
		s.c.prefix+"system_commit:"+old.Epoch, s.c.Guard.PermitKey(), s.c.prefix+"inflight",
		"asynq:{approved_sync}:active", "asynq:{sync}:active", s.c.prefix+"system_journal")
	probe, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return redis.NewScript(systemHealthLua+`
if (redis.call('GET',KEYS[6]) or '')~=ARGV[5] or (redis.call('GET',KEYS[7]) or '')~=ARGV[6] or
redis.call('EXISTS',KEYS[8])~=0 or redis.call('EXISTS',KEYS[9])~=0 or
redis.call('HLEN',KEYS[10])~=0 or redis.call('LLEN',KEYS[11])~=0 or redis.call('LLEN',KEYS[12])~=0 then
return redis.error_reply('SYSTEM_PREPARED_RETIREMENT_CHANGED') end
local id=redis.call('XADD',KEYS[13],'*','event','automatic_service_prepared_retired',
'epoch',ARGV[7],'sql_receipt_sha256',ARGV[8],'prior_state_sha256',ARGV[9],
'original_trip',ARGV[6],'proposed_epoch',ARGV[10],'signed_plan_sha256',ARGV[11])
redis.call('SET',KEYS[8],'retired:'..ARGV[8]..':'..id,'NX');return 1
`).Eval(probe, s.c.Client, keys, args...).Err()
}

func (s *automaticService) migrateScopedService(
	ctx context.Context, proof systemHealthProof,
	raw, trip string, state systemServiceState, previous *systemServiceReceipt,
) error {
	return s.migrateScopedServiceWithPrevious(
		ctx, proof, raw, trip, state, previous, previous, uuid.NewString(),
	)
}

func (s *automaticService) migrateScopedServiceWithPrevious(
	ctx context.Context, proof systemHealthProof, raw, trip string,
	state systemServiceState, policyReceipt, sqlPrevious *systemServiceReceipt, nextEpoch string,
) error {
	if trip != scopedServiceMarker || state.ManualCanaryLocked ||
		state.GuardFingerprint != s.c.Guard.Fingerprint() || len(state.AllowedSourceIDs) != 1 ||
		policyReceipt == nil || policyReceipt.Phase != "active" ||
		sqlPrevious == nil || !canonicalSystemSource(nextEpoch) {
		return ErrRecoveryRejected
	}
	auth, err := s.verifiedScopedAuthorization(ctx, s.db, state, policyReceipt)
	if err != nil {
		return err
	}
	facts, err := RecoveryFactsFromDatabase(ctx, s.db, auth.Plan.SourceID)
	if err != nil || (!facts.Eligible && !facts.RetryEligible) || facts.ConfigSHA256 != auth.Plan.ConfigSHA256 {
		return errors.Join(ErrNotReady, err)
	}
	s.c.Guard.SuspendDependency(true)
	if err := s.c.Client.Del(ctx, s.c.Guard.PermitKey()).Err(); err != nil {
		return err
	}
	if err := s.c.Stop(ctx); err != nil {
		return err
	}
	evidence, guardID, controlID, _, err := s.incidentEvidence(ctx, "", policyReceipt)
	if err != nil {
		return err // New true failures or emergency events stay closed.
	}
	originals := [4]string{}
	for i, key := range []string{"normal_service", "recovery", "observation_required", "recovery_required"} {
		originals[i], err = systemRead(ctx, s.c.Client, s.c.prefix+key)
		if err != nil {
			return err
		}
	}
	next := systemServiceState{
		Version: 1, Namespace: s.c.prefix, Epoch: nextEpoch, RuntimeSHA: s.c.Config.SourceSHA,
		WorkerID: proof.WorkerID, WorkerValue: proof.WorkerValue,
		MembershipRevision:   proof.MembershipRevision,
		ConsumerServerID:     proof.ConsumerServerIDs[0],
		ConsumerMetadataSHA1: proof.Metadata["asynq:servers:{"+proof.WorkerID+":"+proof.ConsumerServerIDs[0]+"}"],
		GuardFingerprint:     s.c.Guard.Fingerprint(), WireRetryOwnerVersion: 1, Phase: "canary",
		AllowedSourceIDs: append([]string(nil), state.AllowedSourceIDs...),
	}
	encoded, err := json.Marshal(next)
	if err != nil {
		return err
	}
	receipt := &systemServiceReceipt{
		Version: 1, Namespace: next.Namespace, Epoch: next.Epoch, RuntimeSHA: next.RuntimeSHA,
		WorkerValue: next.WorkerValue, Phase: "prepared", StateJSON: string(encoded), PriorStateJSON: raw,
		OriginalTrip: trip, OriginalTripAuditID: policyReceipt.OriginalTripAuditID,
		OriginalNormal: originals[0], OriginalRecovery: originals[1],
		OriginalObserve: originals[2], OriginalRequired: originals[3],
		GuardAuditID: guardID, ControlAuditID: controlID, EvidenceJSON: evidence,
		CreatedMS: time.Now().UnixMilli(), IncidentOperation: "scoped_restart",
		PriorPolicyEpoch:       policyReceipt.Epoch,
		AllowedSourceIDs:       append([]string(nil), state.AllowedSourceIDs...),
		ScopedApprovalJSON:     policyReceipt.ScopedApprovalJSON,
		ScopedWitnessStateJSON: policyReceipt.ScopedWitnessStateJSON,
	}
	return s.commitIncidentReceipt(ctx, proof, receipt, sqlPrevious)
}

// This private error is constructed only after current() verified the restricted
// root AND active immutable SQL receipt. Dependency failures never create it.
type restrictedSourceHold struct {
	epoch, source, run string
}

func (e *restrictedSourceHold) Error() string {
	return "automatic_restricted_source_held"
}

func (e *restrictedSourceHold) Unwrap() error {
	return ErrNormalQueueStopped
}

// RestrictedSourceWait Existing Asynq admission middleware preserves task ID and business retry
// budget. This policy hold does not call the SQL wait recorder/finalizer and
// cannot be obtained from a generic Redis/SQL/unknown protocol error.
func RestrictedSourceWait(cause error) *AutomaticSourceWait {
	held, ok := cause.(*restrictedSourceHold)
	if !ok || held == nil || !canonicalSystemSource(held.epoch) ||
		!canonicalSystemSource(held.source) || !canonicalSystemSource(held.run) {
		return nil
	}
	return &AutomaticSourceWait{Cause: cause, Delay: RestrictedScopeWaitDelay(held.source)}
}

// RestrictedScopeWaitDelay returns the bounded policy hold delay for a source.
func RestrictedScopeWaitDelay(source string) time.Duration {
	hash := fnv.New32a()
	_, _ = hash.Write([]byte(source))
	return 5*time.Minute + time.Duration(hash.Sum32()%5000)*time.Millisecond
}

func (s *automaticService) holdRestrictedDelivery(
	ctx context.Context, state systemServiceState, raw, source, run string,
) error {
	expected := scopedServiceMarker
	if state.ManualCanaryLocked {
		if state.Phase == "blocked" && state.CanaryProofSHA256 != "" && state.HoldAfterCanary {
			expected = incidentVerifiedHoldMarker
		} else {
			expected = incidentCanaryMarker
		}
	}
	if s.c.Guard.LocalClosed() {
		return ErrRecoveryRejected
	}
	// Final read-only atomic proof: a raced hard trip or changed epoch is a
	// genuine refusal, not a reusable policy-wait capability.
	err := redis.NewScript(`
if redis.call('GET',KEYS[1])~=ARGV[1] or redis.call('GET',KEYS[2])~=ARGV[2] then
return redis.error_reply('SYSTEM_RESTRICTED_HOLD_CHANGED') end
return 1`).Eval(ctx, s.c.Client, []string{s.c.prefix + "system_service", s.c.prefix + "trip"}, raw, expected).Err()
	if err != nil {
		var reply redis.Error
		if errors.As(err, &reply) &&
			strings.TrimPrefix(reply.Error(), "ERR ") == "SYSTEM_RESTRICTED_HOLD_CHANGED" {
			return &restrictedHoldReadConflict{cause: err}
		}
		return err
	}
	return &restrictedSourceHold{epoch: state.Epoch, source: source, run: run}
}

type restrictedHoldReadConflict struct{ cause error }

func (e *restrictedHoldReadConflict) Error() string { return e.cause.Error() }

func (e *restrictedHoldReadConflict) Unwrap() error { return e.cause }

// IsRestrictedHoldReadConflict reports a read-boundary CAS conflict from the
// final restricted-hold check only. It is not a policy hold or terminal refusal.
func IsRestrictedHoldReadConflict(err error) bool {
	var conflict *restrictedHoldReadConflict
	return errors.As(err, &conflict)
}

type invalidAutomaticTaskShape struct{ code string }

func (e *invalidAutomaticTaskShape) Error() string {
	return "automatic_task_shape_rejected: " + e.code
}

func (e *invalidAutomaticTaskShape) Unwrap() error {
	return ErrRecoveryRejected
}

// RejectedAutomaticTaskShape classifies a rejected controlled-task shape.
func RejectedAutomaticTaskShape(cause error) bool {
	var rejected *invalidAutomaticTaskShape
	return errors.As(cause, &rejected)
}

// AutomaticTaskShapeReason returns a fixed protocol code only, never raw
// payload bytes, credentials or document content.
func AutomaticTaskShapeReason(cause error) string {
	var rejected *invalidAutomaticTaskShape
	if errors.As(cause, &rejected) && rejected != nil && rejected.code != "" {
		return rejected.code
	}
	return "unknown_task_shape"
}

// ValidateAutomaticTaskShape Payload fields can refuse a delivery; they cannot broaden the signed scope,
// select another run, manufacture a generation, request full re-fetch or choose
// legacy reconciliation. Run/trigger are loaded from SQL before Claim.
func ValidateAutomaticTaskShape(ctx context.Context, payload types.DataSourceSyncPayload) error {
	m := Recovery()
	if m == nil || m.system == nil {
		return nil
	}
	state, _, err := m.system.current(ctx)
	if err != nil {
		return err
	}
	if !restrictedSystemSource(state) {
		return nil
	}
	pending, ok := systemPendingExecutionFromContext(ctx)
	if !ok || pending.SourceID != payload.DataSourceID || pending.RunID != payload.SyncLogID ||
		pending.TenantID != payload.TenantID || automaticHTTPAuthority(ctx) {
		return &invalidAutomaticTaskShape{code: "missing_worker_binding"}
	}
	if payload.ForceFull {
		return &invalidAutomaticTaskShape{code: "force_full_forbidden"}
	}
	if payload.MaxItems != 0 {
		return &invalidAutomaticTaskShape{code: "partial_enumeration_forbidden"}
	}
	if payload.ReconciliationPolicyID != "" {
		return &invalidAutomaticTaskShape{code: "reconciliation_forbidden"}
	}
	var log types.SyncLog
	if err := m.system.db.WithContext(ctx).First(&log, "id=? AND data_source_id=? AND tenant_id=?",
		payload.SyncLogID, payload.DataSourceID, payload.TenantID).Error; err != nil {
		return err
	}
	if log.Trigger != payload.Trigger {
		return &invalidAutomaticTaskShape{code: "trigger_mismatch"}
	}
	if state.ManualCanaryLocked && (payload.Trigger != "manual" || log.Trigger != "manual") {
		return &invalidAutomaticTaskShape{code: "manual_required"}
	}
	return nil
}

// IncidentVerificationAvailable Public diagnostics reveal availability and public KeyID through a signed
// plan only. A missing verification key never blocks ordinary APP startup.
func (m *RecoveryManager) IncidentVerificationAvailable() bool {
	return m != nil && m.system != nil && len(m.key) == ed25519.PublicKeySize
}
