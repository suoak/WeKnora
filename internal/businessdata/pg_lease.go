package businessdata

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"strings"
	"time"
)

// PG control-plane termination types. They intentionally do not collide with
// the legacy B2 names still referenced by the original executor tests; the PG
// path uses these stronger, bound-evidence types.

// PGThreadObserver is the PG-path termination observer port. It checks the
// identified MySQL thread from outside the executing connection and returns
// bound observation evidence. It does not collide with the B2 fake-facing
// TerminationObserver interface.
type PGThreadObserver interface {
	ObserveThread(ctx context.Context, endpoint SourceEndpoint, id ThreadIdentity) (ThreadObservation, error)
}

// ThreadObservation is the bound result of an independent observer checking
// the identified MySQL thread from outside the executing connection.
type ThreadObservation struct {
	SourceID         string
	SourceGeneration int64
	ServerUUID       string
	ThreadID         int64
	Active           bool
	Method           ObserverMethod
	ObservedAt       time.Time
}

// ObserverMethod is a fixed enumeration of trusted observation methods.
type ObserverMethod string

const (
	// ObserverProcesslist observes the thread through information_schema.PROCESSLIST
	// from an independent bounded connection.
	ObserverProcesslist ObserverMethod = "processlist"
)

// PGTerminationEvidence binds termination proof to the exact persisted
// holder, lease revision, source generation, MySQL server identity and thread,
// with a real physical send-capability fence. A recorded evidence ID is
// required before any PG quota is released.
type PGTerminationEvidence struct {
	QueryID          string
	InstanceID       string
	BootID           string
	AttemptToken     string
	LeaseRevision    int64
	SourceID         string
	SourceGeneration int64
	ServerUUID       string
	ThreadID         int64
	HolderFenced     bool
	ObservedInactive bool
	Method           ObserverMethod
	ObservedAt       time.Time
}

// EvidenceID is a stable content-free identifier for a persisted evidence
// record, hashing all bound holder/identity/thread fields so it cannot be
// confused across instances, boots, tokens, sources or threads.
func (e PGTerminationEvidence) EvidenceID() string {
	if e.QueryID == "" || !e.ObservedInactive || !e.HolderFenced ||
		e.InstanceID == "" || e.BootID == "" || e.AttemptToken == "" ||
		e.SourceID == "" || e.SourceGeneration <= 0 || e.ServerUUID == "" ||
		e.ThreadID <= 0 || e.LeaseRevision <= 0 {
		return ""
	}
	h := sha256.New()
	for _, part := range []string{
		e.QueryID, e.InstanceID, e.BootID, e.AttemptToken,
		itoa64(e.LeaseRevision), e.SourceID, itoa64(e.SourceGeneration),
		e.ServerUUID, itoa64(e.ThreadID), string(e.Method),
		e.ObservedAt.UTC().Format(time.RFC3339Nano),
	} {
		h.Write([]byte{0})
		h.Write([]byte(strings.TrimSpace(part)))
	}
	return "term:" + e.QueryID + ":" + hex.EncodeToString(h.Sum(nil)[:16])
}

func itoa64(v int64) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

// PGLeaseController is the bound, CAS-propagating lease control port.
type PGLeaseController interface {
	MarkTerminating(ctx context.Context, lease LeaseHandle, cause Code) (LeaseHandle, error)
	ConfirmTerminated(ctx context.Context, lease LeaseHandle, ev PGTerminationEvidence) (LeaseHandle, error)
	Quarantine(ctx context.Context, lease LeaseHandle, cause Code) (LeaseHandle, error)
}

// PGLeaseController methods on PGBeginAdmission. Every mutation CASes on the
// full handle/revision and returns the next handle.

// MarkTerminating CASes the lease from executing to terminating and returns
// the next handle.
func (a *PGBeginAdmission) MarkTerminating(
	ctx context.Context, lease LeaseHandle, cause Code,
) (LeaseHandle, error) {
	return a.mutateLeasePhase(ctx, lease, "terminating", cause)
}

// Quarantine CASes the lease to quarantined and returns the next handle.
// Capacity remains retained until audited recovery.
func (a *PGBeginAdmission) Quarantine(
	ctx context.Context, lease LeaseHandle, cause Code,
) (LeaseHandle, error) {
	return a.mutateLeasePhase(ctx, lease, "quarantined", cause)
}

func (a *PGBeginAdmission) mutateLeasePhase(
	ctx context.Context,
	lease LeaseHandle,
	toPhase string,
	cause Code,
) (LeaseHandle, error) {
	if a == nil || a.pools == nil || !lease.valid() || lease.instance != a.instance || lease.boot != a.boot {
		return LeaseHandle{}, codeError(CodePermissionDenied)
	}
	var next LeaseHandle
	err := a.pools.withBusinessTx(ctx, a.leaseTxDeadline(lease), lease.queryID,
		func(txCtx context.Context, tx *sql.Tx, _ pgTxTiming) error {
			var newRevision int64
			var err error
			if toPhase == "quarantined" {
				err = tx.QueryRowContext(txCtx, `
UPDATE business_data_query_leases SET
  phase = 'quarantined',
  quarantined_at = COALESCE(quarantined_at, clock_timestamp()),
  quarantine_reason = $6,
  revision = revision + 1,
  updated_at = clock_timestamp()
WHERE query_id = $1 AND holder_instance = $2 AND holder_boot = $3
  AND attempt_token = $4 AND revision = $5
  AND phase <> 'terminal' AND terminal_at IS NULL
RETURNING revision`,
					lease.queryID, lease.instance, lease.boot, lease.token, lease.revision,
					truncateText(string(cause), 64)).Scan(&newRevision)
			} else {
				err = tx.QueryRowContext(txCtx, `
UPDATE business_data_query_leases SET
  phase = 'terminating',
  revision = revision + 1,
  updated_at = clock_timestamp()
WHERE query_id = $1 AND holder_instance = $2 AND holder_boot = $3
  AND attempt_token = $4 AND revision = $5
  AND phase = 'executing' AND terminal_at IS NULL
RETURNING revision`,
					lease.queryID, lease.instance, lease.boot, lease.token, lease.revision).
					Scan(&newRevision)
			}
			if err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return codeError(CodePermissionDenied)
				}
				return classifyPGError(err)
			}
			next = lease
			next.revision = newRevision
			return nil
		})
	if err != nil {
		return LeaseHandle{}, err
	}
	return next, nil
}

// BindThreadIdentity records the opened MySQL session's server identity
// (source_generation, server_uuid, thread_id) on the lease via CAS before
// any dispatch. Without this binding, termination evidence can never match.
func (a *PGBeginAdmission) BindThreadIdentity(
	ctx context.Context,
	lease LeaseHandle,
	sourceID string,
	generation int64,
	serverUUID string,
	threadID int64,
) (LeaseHandle, error) {
	if a == nil || a.pools == nil || !lease.valid() || lease.instance != a.instance || lease.boot != a.boot {
		return LeaseHandle{}, codeError(CodePermissionDenied)
	}
	if sourceID == "" || generation <= 0 || serverUUID == "" || len(serverUUID) > 128 || threadID <= 0 {
		return LeaseHandle{}, codeError(CodePermissionDenied)
	}
	var next LeaseHandle
	err := a.pools.withBusinessTx(ctx, a.leaseTxDeadline(lease), lease.queryID,
		func(txCtx context.Context, tx *sql.Tx, _ pgTxTiming) error {
			var newRevision int64
			err := tx.QueryRowContext(txCtx, `
UPDATE business_data_query_leases SET
  source_generation = $6,
  server_uuid = $7,
  thread_id = $8,
  revision = revision + 1,
  updated_at = clock_timestamp()
WHERE query_id = $1 AND holder_instance = $2 AND holder_boot = $3
  AND attempt_token = $4 AND revision = $5
  AND source_id = $9 AND phase = 'executing' AND terminal_at IS NULL
  AND dispatch_intent_at IS NULL
  AND EXISTS (
    SELECT 1 FROM business_data_sources s
    WHERE s.source_id = $9 AND s.server_uuid = $7
  )
RETURNING revision`,
				lease.queryID, lease.instance, lease.boot, lease.token, lease.revision,
				generation, serverUUID, threadID, sourceID).Scan(&newRevision)
			if err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return codeError(CodePermissionDenied)
				}
				return classifyPGError(err)
			}
			next = lease
			next.revision = newRevision
			return nil
		})
	if err != nil {
		return LeaseHandle{}, err
	}
	return next, nil
}

// ConfirmTerminated persists only bound termination evidence matching the
// persisted holder, boot, token, revision, source generation, server_uuid and
// thread with HolderFenced=true and ObservedInactive=true. It does not write
// audit terminal state or outbox and does not release PG quota/count; phase
// stays active/counted. Wrong or incomplete evidence is rejected without state
// change.
func (a *PGBeginAdmission) ConfirmTerminated(
	ctx context.Context,
	lease LeaseHandle,
	ev PGTerminationEvidence,
) (LeaseHandle, error) {
	if a == nil || a.pools == nil || !lease.valid() || lease.instance != a.instance || lease.boot != a.boot {
		return LeaseHandle{}, codeError(CodePermissionDenied)
	}
	if ev.QueryID != lease.queryID || ev.InstanceID != lease.instance || ev.BootID != lease.boot ||
		ev.AttemptToken != lease.token || ev.LeaseRevision != lease.revision ||
		!ev.HolderFenced || !ev.ObservedInactive || ev.Method != ObserverProcesslist ||
		ev.SourceID == "" || ev.SourceGeneration <= 0 || ev.ServerUUID == "" ||
		ev.ThreadID <= 0 || ev.ObservedAt.IsZero() {
		return LeaseHandle{}, codeError(CodePermissionDenied)
	}
	evidenceID := ev.EvidenceID()
	if evidenceID == "" {
		return LeaseHandle{}, codeError(CodePermissionDenied)
	}
	now := a.now()
	// Bound observed evidence to the attempt/recovery window: not in the
	// future and not older than the maximum attempt/recovery retention.
	if ev.ObservedAt.After(now.Add(5*time.Second)) || ev.ObservedAt.Before(now.Add(-5*time.Minute)) {
		return LeaseHandle{}, codeError(CodePermissionDenied)
	}
	var next LeaseHandle
	err := a.pools.withBusinessTx(ctx, a.leaseTxDeadline(lease), lease.queryID,
		func(txCtx context.Context, tx *sql.Tx, _ pgTxTiming) error {
			var newRevision int64
			err := tx.QueryRowContext(txCtx, `
UPDATE business_data_query_leases SET
  termination_confirmed_at = COALESCE(termination_confirmed_at, clock_timestamp()),
  evidence_id = $10,
  evidence = jsonb_build_object(
    'source_id', $11::text, 'source_generation', $12::bigint, 'server_uuid', $13::text,
    'thread_id', $14::bigint, 'holder_fenced', true, 'observed_inactive', true,
    'method', $15::text, 'observed_at', $16::timestamptz),
  revision = revision + 1,
  updated_at = clock_timestamp()
WHERE query_id = $1 AND holder_instance = $2 AND holder_boot = $3
  AND attempt_token = $4 AND revision = $5
  AND source_id = $6 AND source_generation = $7
  AND server_uuid = $8 AND thread_id = $9
  AND evidence_id = ''
  AND phase IN ('terminating', 'quarantined') AND terminal_at IS NULL
RETURNING revision`,
				lease.queryID, lease.instance, lease.boot, lease.token, lease.revision,
				ev.SourceID, ev.SourceGeneration, ev.ServerUUID, ev.ThreadID,
				evidenceID, ev.SourceID, ev.SourceGeneration, ev.ServerUUID, ev.ThreadID,
				string(ev.Method), ev.ObservedAt).Scan(&newRevision)
			if err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return codeError(CodePermissionDenied)
				}
				return classifyPGError(err)
			}
			next = lease
			next.revision = newRevision
			return nil
		})
	if err != nil {
		return LeaseHandle{}, err
	}
	return next, nil
}
