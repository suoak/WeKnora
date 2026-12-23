package businessdata

import (
	"context"
	"strconv"
	"strings"
)

// P0-B2 execution layer: narrow, server-trusted ports. This package never
// accepts client DSNs, hosts, accounts or SQL. Every port defaults to
// fail-closed: a nil implementation denies execution.

// SourceEndpoint is the server-approved MySQL endpoint for one logical
// source generation. It is never derived from client input.
type SourceEndpoint struct {
	SourceID   string
	Generation int64
	Network    string // must be "tcp"
	Address    string // host:port
	Database   string
	// TLSMode is the go-sql-driver TLS mode: "" / "false" for loopback
	// synthetic tests only, otherwise "true", "skip-verify" or "preferred".
	TLSMode string
}

// Validate checks the endpoint shape and generations. Host/database values
// are only allowed from server configuration, never from clients.
func (e SourceEndpoint) Validate() error {
	if e.SourceID == "" || len(e.SourceID) > 128 {
		return codeError(CodeSourceUnavailable)
	}
	if e.Generation < 1 {
		return codeError(CodeSourceUnavailable)
	}
	if e.Network != "tcp" {
		return codeError(CodeSourceUnavailable)
	}
	host, port, err := splitHostPortStrict(e.Address)
	if err != nil || host == "" || port < 1 || port > 65535 {
		return codeError(CodeSourceUnavailable)
	}
	if e.Database == "" || len(e.Database) > 64 || strings.ContainsAny(e.Database, "`;\x00\n\r") {
		return codeError(CodeSourceUnavailable)
	}
	switch e.TLSMode {
	case "", "false", "true", "skip-verify", "preferred":
	default:
		return codeError(CodeSourceUnavailable)
	}
	return nil
}

func splitHostPortStrict(addr string) (string, int, error) {
	if addr == "" || strings.ContainsAny(addr, " \t\n\r@/\\?#;") {
		return "", 0, codeError(CodeSourceUnavailable)
	}
	idx := strings.LastIndexByte(addr, ':')
	if idx <= 0 || idx == len(addr)-1 {
		return "", 0, codeError(CodeSourceUnavailable)
	}
	host := addr[:idx]
	portStr := addr[idx+1:]
	if host == "" || strings.Contains(host, ":") {
		return "", 0, codeError(CodeSourceUnavailable)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return "", 0, codeError(CodeSourceUnavailable)
	}
	return host, port, nil
}

// SourceConfigProvider returns the approved endpoint for a logical source.
// Missing or error results fail closed.
type SourceConfigProvider interface {
	ApprovedSource(ctx context.Context, sourceID string) (SourceEndpoint, error)
}

// StaticSourceConfigs is a server-configured in-memory provider used by
// synthetic tests and trusted wiring; it is never populated from requests.
type StaticSourceConfigs struct {
	Sources map[string]SourceEndpoint
}

// ApprovedSource returns the configured endpoint for sourceID.
func (s StaticSourceConfigs) ApprovedSource(_ context.Context, sourceID string) (SourceEndpoint, error) {
	ep, ok := s.Sources[sourceID]
	if !ok {
		return SourceEndpoint{}, codeError(CodeSourceUnavailable)
	}
	return ep, nil
}

// SecretMaterial is resolved server-side by a SecretProvider. It must never
// be logged, serialized, placed in errors or exposed in results.
type SecretMaterial struct {
	Username   string
	Password   string
	Generation int64
}

// SecretProvider resolves the credential for one source generation from the
// trusted secret store. It never accepts client DSNs or hosts.
type SecretProvider interface {
	Resolve(ctx context.Context, sourceID string, generation int64) (SecretMaterial, error)
}

// StaticSecretProvider is a synthetic-only provider for tests; production
// wiring must replace it with a real secret store provider.
type StaticSecretProvider struct {
	Secrets map[string]SecretMaterial
}

// Resolve returns the configured synthetic secret; unknown sources deny.
func (s StaticSecretProvider) Resolve(_ context.Context, sourceID string, generation int64) (SecretMaterial, error) {
	m, ok := s.Secrets[sourceID]
	if !ok || m.Generation != generation || m.Username == "" {
		return SecretMaterial{}, codeError(CodeSourceUnavailable)
	}
	return m, nil
}

// AdmissionRequest describes the trusted admission attempt for one query.
type AdmissionRequest struct {
	UserID   string
	SourceID string
	QueryID  string
}

// Terminal phase names recorded through the admission/finalization ports.
const (
	TerminalSucceeded = "succeeded"
	TerminalTruncated = "truncated"
	TerminalDenied    = "denied"
	TerminalTimedOut  = "timed_out"
	TerminalCanceled  = "canceled"
	TerminalError     = "error"
)

// AdmissionTicket represents a committed global admission permit (PG audit
// BEGIN plus shared quota lease in later phases). Its lifecycle is managed by
// the trusted coordinator, never by local counters or Redis.
type AdmissionTicket interface {
	QueryID() string
	// Active reports whether the permit is still valid (not canceled/expired,
	// identity/revocation still in force).
	Active(ctx context.Context) error
	// Complete records the terminal state; called exactly once.
	Complete(ctx context.Context, status string) error
}

// AdmissionGate atomically admits a business call into the shared audit and
// quota domain before any MySQL SQL is sent. No implementation means the
// executor refuses every call.
type AdmissionGate interface {
	Admit(ctx context.Context, req AdmissionRequest) (AdmissionTicket, error)
}

// VerificationRequest carries the compiled query identity for the trusted
// pre-return revalidation (Finalizer in later phases).
type VerificationRequest struct {
	UserID     string
	SourceID   string
	TableID    string
	QueryID    string
	Snapshot   AuthoritySnapshot
	References []Reference
}

// PreReturnVerifier re-validates authorization and row policy in a trusted
// store before encoded bytes may be released. Returning any error discards
// all buffered output.
type PreReturnVerifier interface {
	VerifyBeforeReturn(ctx context.Context, req VerificationRequest) error
}

// ThreadIdentity identifies the MySQL server thread owned by one execution
// connection on this source generation. ServerUUID is the actual server UUID
// observed on that execution connection itself (not the catalog value).
type ThreadIdentity struct {
	ConnectionID     int64
	SourceGeneration int64
	ServerUUID       string
}

// ExecutionServerIdentity is optionally implemented by ExecSession adapters
// that can report the actual MySQL server UUID of the opened execution
// connection (for example @@server_uuid read on that connection during
// setup). The executor requires this identity before any business SQL launch
// and compares it to the authoritative source row and to the independent
// termination observer's observation.
type ExecutionServerIdentity interface {
	ExecutionServerUUID() string
}

// TerminationEvidence is produced only by a trusted observer that checked
// the identified thread from outside the executing connection.
type TerminationEvidence struct {
	QueryID          string
	ConnectionID     int64
	SourceGeneration int64
	ObservedInactive bool
}

// TerminationObserver checks whether the identified server thread is still
// active. It must use a separate connection and never the executing one. It
// must not create an unlimited independent pool: the provider owns a bounded
// observer reservation inside the same source physical budget.
type TerminationObserver interface {
	Observe(ctx context.Context, endpoint SourceEndpoint, id ThreadIdentity) (active bool, err error)
}

// LeaseController records termination progress for a query lease. It is the
// trusted port for quarantine/lease recovery; the executor never reuses a
// slot on TTL alone and never claims server termination from ctx.Done.
type LeaseController interface {
	MarkTerminating(ctx context.Context, queryID string) error
	ConfirmTerminated(ctx context.Context, queryID string, evidence TerminationEvidence) error
	Quarantine(ctx context.Context, queryID string, reason string) error
}

// SessionOpenError reports a structured failure from SessionProvider.Open.
// Dispatched is false only when the provider can prove no SQL was sent on the
// new connection (validation, permit/slot refusal, dial). When true the
// caller must fence the transport and run the termination state machine;
// capacity stays reserved until termination is durably confirmed.
type SessionOpenError struct {
	Phase      string
	Thread     ThreadIdentity
	Dispatched bool
	// Holder is the session whose setup failed after SQL may have been sent.
	// The caller owns it until it runs the termination state machine.
	Holder ExecSession
	Code   Code
}

func (e *SessionOpenError) Error() string {
	if e == nil || !e.Code.Valid() {
		return string(CodeSourceUnavailable)
	}
	return string(e.Code)
}

// TrustedNotDispatched reports whether the provider supplied explicit
// evidence that no SQL was sent on the new connection. Only a structured
// error with Dispatched=false, no holder/thread and a known pre-dispatch
// phase qualifies; any zero/unknown shape is treated as unknown dispatch
// state and must take the conservative termination/quarantine path.
func (e *SessionOpenError) TrustedNotDispatched() bool {
	if e == nil || e.Dispatched || e.Holder != nil ||
		e.Thread.ConnectionID > 0 || e.Thread.SourceGeneration > 0 || e.Thread.ServerUUID != "" {
		return false
	}
	switch e.Phase {
	case "validate", "permit", "pool", "generation", "dial", "provider":
		return true
	default:
		return false
	}
}

// TerminationOutcome is the durable disposition returned by the executor's
// termination handler. Nothing may release an execution permit unless
// Confirmed is true (MarkTerminating, positive inactive evidence and
// ConfirmTerminated all succeeded). Any uncertainty attempts quarantine and
// retains capacity.
type TerminationOutcome struct {
	Marked      bool
	Observed    bool
	Inactive    bool
	Confirmed   bool
	Quarantined bool
	Failed      bool
	Cause       Code
}

// AlertSink receives fixed-code, content-free operational alerts when a
// termination control-plane step fails. It never receives SQL, arguments,
// results, credentials or driver text.
type AlertSink interface {
	Alert(ctx context.Context, queryID string, code Code)
}

// ExecSession is one bounded, read-only MySQL session prepared by the trusted
// opener (read-only session/transaction constraints plus positive server
// timeout). It is created and consumed only by the executor.
//
// Close only fences/closes the transport; it must never return the execution
// permit/lease. A session that supports explicit capacity return implements
// Release() error, called by the executor only after a clean completion or a
// durably confirmed termination. Sessions that cannot terminate in-flight SQL
// (synthetic fakes) simply omit Release.
type ExecSession interface {
	// Explain runs the fixed read-only EXPLAIN template with bound args and
	// returns the JSON plan bytes.
	Explain(ctx context.Context, explainSQL string, args []any) ([]byte, error)
	// ArmTimeout sets a positive server-side statement timeout (ms).
	ArmTimeout(ctx context.Context, milliseconds int) error
	// Query runs one read-only SELECT with bound parameters and returns a
	// pull-based RowSource (columns match the compiled output order).
	Query(ctx context.Context, sql string, args []any) (RowSource, error)
	// ConnectionID returns the server thread id captured at open.
	ConnectionID() int64
	// Close fences/closes the transport without releasing the permit.
	Close() error
}

// permitReleaser is implemented by sessions that hold a local execution
// permit/slot separately from the transport. Close must not release it.
// Release performs a clean finish and returns an error without releasing the
// permit when cleanup is uncertain; ReleaseConfirmed releases capacity only
// after durable termination confirmation.
type permitReleaser interface {
	Release() error
}

// confirmedReleaser releases capacity after a durably confirmed termination.
type confirmedReleaser interface {
	ReleaseConfirmed() error
}

// SessionProvider opens bounded sessions for an approved source. Implementations
// enforce physical pool limits (open<=5, idle<=2) and a shared execution permit
// (instance cap 3 across sources/generations, local protection only; global
// quota remains the trusted AdmissionGate's responsibility). The default nil
// provider denies execution.
type SessionProvider interface {
	Open(ctx context.Context, endpoint SourceEndpoint, secret SecretMaterial, serverTimeoutMS int) (ExecSession, error)
	Close() error
}

// validateTLSModeForLoopback restricts plaintext transport to loopback
// synthetic endpoints; non-loopback endpoints require TLS.
func validateTLSModeForLoopback(endpoint SourceEndpoint) bool {
	if endpoint.TLSMode == "" || endpoint.TLSMode == "false" {
		host, _, err := splitHostPortStrict(endpoint.Address)
		if err != nil {
			return false
		}
		return host == "127.0.0.1" || host == "localhost" || host == "::1"
	}
	return true
}
