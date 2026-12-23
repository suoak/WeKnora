package businessdata

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"time"

	"github.com/google/uuid"
)

// AttemptHandle is an opaque per-attempt handle returned by BeginAttempt. It
// has unexported fields and can be obtained only from the trusted control
// plane; it carries the sealed invocation and process instance/boot identity.
type AttemptHandle struct {
	inv      *VerifiedInvocation
	instance string
	boot     string
}

// LeaseHandle is an opaque per-attempt lease handle returned only by
// AdmitExecution. It carries query_id, instance_id, boot_id, per-attempt
// admission token and the CAS revision; it is never logged, serialized,
// returned to clients or placed in usage/audit rows.
type LeaseHandle struct {
	queryID   string
	instance  string
	boot      string
	token     string
	revision  int64
	generated bool
	deadline  time.Time
}

// QueryID returns the server-issued query identifier of the attempt.
func (h AttemptHandle) QueryID() string {
	if h.inv == nil {
		return ""
	}
	return h.inv.QueryID()
}

// QueryID returns the server-issued query identifier bound to the lease.
func (h LeaseHandle) QueryID() string {
	return h.queryID
}

func (h LeaseHandle) valid() bool {
	return h.generated && h.queryID != "" && h.instance != "" && h.boot != "" &&
		h.token != "" && h.revision > 0
}

// PGBeginAdmission implements AttemptGate, ExecutionAdmission, DispatchGate,
// LeaseController and Finalizer over one shared PostgreSQL control plane. It
// holds no per-request identity: only the bounded pools, frozen settings and
// this process's instance/boot identifiers.
type PGBeginAdmission struct {
	pools    *PGPools
	instance string
	boot     string
	secrets  SecretProvider
	observer TerminationObserver
	// Alerts is an optional content-free fixed-code alert sink; nil disables
	// alert emission without affecting fail-closed behavior.
	Alerts AlertSink
	// Test-only clock; never set by production construction.
	now         NowFunc
	testErrSink func(error)
	testDBG     func(string)
}

// NewPGBeginAdmission constructs the trusted PG control plane for this
// process. A fresh boot identifier is generated per process start (never
// reused across restarts). The instance identifier is server-configured.
func NewPGBeginAdmission(
	pools *PGPools,
	instanceID string,
	secrets SecretProvider,
	observer TerminationObserver,
) (*PGBeginAdmission, error) {
	if pools == nil || pools.business == nil || pools.maintenance == nil {
		return nil, codeError(CodeCoordinatorUnavailable)
	}
	if instanceID == "" || len(instanceID) > 128 || containsControl(instanceID) {
		return nil, codeError(CodeCoordinatorUnavailable)
	}
	boot := uuid.NewString()
	now := pools.now
	if now == nil {
		now = time.Now
	}
	a := &PGBeginAdmission{
		pools:    pools,
		instance: instanceID,
		boot:     boot,
		secrets:  secrets,
		observer: observer,
		now:      now,
	}
	return a, nil
}

func randomToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", codeError(CodeCoordinatorUnavailable)
	}
	return hex.EncodeToString(buf), nil
}

// BeginAttempt persists the authenticated attempt as started BEFORE decode,
// validation or permission checks. The audit row has no SQL template or
// parameters yet; those are written only by Finalize. If Begin fails the
// caller gets a fixed code and must not claim any persisted audit row.
func (a *PGBeginAdmission) BeginAttempt(
	ctx context.Context,
	inv *VerifiedInvocation,
) (AttemptHandle, error) {
	if a == nil || a.pools == nil {
		return AttemptHandle{}, codeError(CodeCoordinatorUnavailable)
	}
	if inv == nil {
		return AttemptHandle{}, codeError(CodeInvalidArguments)
	}
	if !validQueryID(inv.QueryID()) {
		return AttemptHandle{}, codeError(CodeInvalidArguments)
	}
	namespace := PGNamespaceDefault
	now := a.now()
	err := a.pools.withBusinessTx(ctx, inv.AbsoluteDeadline(), inv.QueryID(),
		func(txCtx context.Context, tx *sql.Tx, _ pgTxTiming) error {
			var tenant sql.NullInt64
			if t := inv.CallerTenantID(); t != nil {
				tenant = sql.NullInt64{Int64: *t, Valid: true}
			}
			_, err := tx.ExecContext(txCtx, `
INSERT INTO business_data_query_logs (
  query_id, event_key, namespace, trace_id, user_id, api_key_id, caller_tenant_id,
  client_name, client_version, client_source, entry_point, tool_name, table_ids,
  status, phase, sql_template, parameters_redacted, delivery_state,
  started_at, holder_instance, holder_boot, attempt_no
) VALUES (
  $1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, '{}'::jsonb,
  'started', 'started', '', '[]'::jsonb, 'pending', $13, $14, $15, 1
)`,
				inv.QueryID(), inv.EventKey(), namespace, inv.TraceID(), inv.UserID(), inv.KeyID(), tenant,
				truncateText(inv.clientNameText(), 128), truncateText(inv.clientVersionText(), 64),
				truncateText(inv.clientSourceText(), 32), string(inv.EntryPoint()), string(inv.ToolName()),
				now, a.instance, a.boot)
			return classifyPGError(err)
		})
	if err != nil {
		if isCommitUncertain(err) {
			return AttemptHandle{}, err
		}
		return AttemptHandle{}, err
	}
	return AttemptHandle{inv: inv, instance: a.instance, boot: a.boot}, nil
}

func isCommitUncertain(err error) bool {
	var u *CommitUncertainError
	return errors.As(err, &u)
}

func truncateText(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	return s[:limit]
}

// The remaining Admission, Finalize and lease/termination methods live in
// pg_admission.go, pg_lease.go and pg_finalizer.go.
