package businessdata

import (
	"context"
	"crypto/subtle"
	"encoding/hex"
	"strings"
	"time"

	"github.com/google/uuid"
)

// PersonalIdentity is the server-verified Personal principal material for one
// business-data call. ExpectedKeyHash is an in-memory comparison value and is
// never logged, serialized or persisted. Business authorization comes only
// from live grants; ScopeType and Capabilities are recorded metadata and never
// grant business access.
type PersonalIdentity struct {
	KeyID             int64
	UserID            string
	ExpectedKeyHash   [32]byte
	ExpiresAt         time.Time
	IdentityOnly      bool
	ScopeType         string
	Capabilities      []string
	PersonalScopeMode string
}

// Valid reports whether the identity has the minimum server-verified shape.
// Time-based expiry is checked against the live clock at every call.
func (p *PersonalIdentity) Valid() bool {
	if p == nil || p.KeyID <= 0 || p.UserID == "" || len(p.UserID) > 128 ||
		containsControl(p.UserID) {
		return false
	}
	var zero [32]byte
	return subtle.ConstantTimeCompare(p.ExpectedKeyHash[:], zero[:]) != 1
}

// Expired reports whether the identity's key expiry has passed at now.
func (p *PersonalIdentity) Expired(now time.Time) bool {
	return p == nil || (!p.ExpiresAt.IsZero() && !now.Before(p.ExpiresAt))
}

// PersonalIdentityProvider resolves an opaque Personal Bearer credential into
// live server-verified identity material. Implementations must authenticate
// exactly once through the existing controlled Key/owner services (no token
// decryption, no static cache, no workspace/retrieve requirement) and must
// never return partial identity on error.
type PersonalIdentityProvider interface {
	ResolvePersonalIdentity(ctx context.Context, opaqueBearer string) (*PersonalIdentity, error)
}

// AssemblyConfig is the trusted, server-owned application wiring input for
// the default-off business-data boundary. It is not a client payload and it
// never reads credentials. Zero values are the contract default: off.
type AssemblyConfig struct {
	// PersonalMCPEnabled is the existing Personal total switch. Business data
	// can never be active unless this switch is explicitly enabled.
	PersonalMCPEnabled bool
	// KnowledgeFamilyConfigured reports that the existing knowledge/content
	// family has its trusted dependencies (policy reference/knowledge).
	KnowledgeFamilyConfigured bool
	// BusinessFamilyConfigured reports that PG support and the audit/quota/secret
	// components are fully wired. It does not enable any source or grant.
	BusinessFamilyConfigured bool
	// IdentityAvailable reports that the Personal identity service is usable.
	// RoutesActive follows this flag, never Enabled.
	IdentityAvailable bool
	// AllowedOrigins is the explicit business origin allowlist. Empty rejects
	// every request that carries an Origin header but allows native clients
	// with no Origin. Wildcards are invalid.
	AllowedOrigins []string
	// AllowIsolated is the local fast-deny gate for the isolated entry point.
	// The authoritative PG policy row still gates every attempt.
	AllowIsolated bool
}

// DefaultAssemblyConfig returns the exact default-off assembly input.
func DefaultAssemblyConfig() AssemblyConfig {
	return AssemblyConfig{AllowedOrigins: []string{}}
}

// ValidateAssemblyConfig rejects malformed allowlist entries and wildcards.
// It never enables the module by itself.
func ValidateAssemblyConfig(cfg AssemblyConfig) error {
	if len(cfg.AllowedOrigins) > 32 {
		return codeError(CodeInvalidArguments)
	}
	for _, origin := range cfg.AllowedOrigins {
		if err := validateOrigin(origin); err != nil {
			return codeError(CodeInvalidArguments)
		}
	}
	return nil
}

// PersonalFamilyEnabled implements the D0 formula
// Enabled = Personal总开关 AND (KnowledgeFamilyConfigured OR BusinessFamilyConfigured).
func PersonalFamilyEnabled(cfg AssemblyConfig) bool {
	return cfg.PersonalMCPEnabled && (cfg.KnowledgeFamilyConfigured || cfg.BusinessFamilyConfigured)
}

// RoutesActive implements the D0 identity-route rule: authentication is
// mounted whenever the Personal switch and the identity service are active,
// even when every tool family is off. Enabled must never decide authentication.
func RoutesActive(cfg AssemblyConfig) bool {
	return cfg.PersonalMCPEnabled && cfg.IdentityAvailable
}

// BusinessFamilyActive reports whether a business tool call may proceed to the
// audited service boundary. Configured components or sources do not enable it;
// the default assembly keeps BusinessFamilyConfigured false.
func BusinessFamilyActive(cfg AssemblyConfig) bool {
	return cfg.PersonalMCPEnabled && cfg.BusinessFamilyConfigured
}

// OriginDecision is the fixed outcome of the business Origin classification.
type OriginDecision string

const (
	// OriginAbsent means the request carried no Origin header (native client).
	OriginAbsent OriginDecision = "absent"
	// OriginSingleValid means exactly one well-formed http(s) Origin was sent.
	OriginSingleValid OriginDecision = "single_valid"
	// OriginMalformed means any other present Origin shape (empty, null, multi).
	OriginMalformed OriginDecision = "malformed"
)

// ClassifyOrigin classifies raw Origin header values per the D0 contract:
// Absent is a native client (no values), SingleValid is exactly one
// non-empty http(s) origin without userinfo/path/query/fragment, and every
// other present shape (empty, null-like, repeated, invalid) is Malformed.
func ClassifyOrigin(values []string) (decision OriginDecision, origin string) {
	if len(values) == 0 {
		return OriginAbsent, ""
	}
	if len(values) != 1 {
		return OriginMalformed, ""
	}
	raw := strings.TrimSpace(values[0])
	if raw == "" || strings.EqualFold(raw, "null") || len(raw) > 255 {
		return OriginMalformed, ""
	}
	lower := strings.ToLower(raw)
	var rest string
	switch {
	case strings.HasPrefix(lower, "http://"):
		rest = raw[len("http://"):]
	case strings.HasPrefix(lower, "https://"):
		rest = raw[len("https://"):]
	default:
		return OriginMalformed, ""
	}
	if rest == "" || strings.ContainsAny(rest, "/?#@ \t\r\n") {
		return OriginMalformed, ""
	}
	return OriginSingleValid, normalizeOrigin(raw)
}

// normalizeOrigin lowercases scheme and host while keeping an explicit
// non-default port. Default ports are removed so matching is exact.
func normalizeOrigin(raw string) string {
	raw = strings.ToLower(strings.TrimSpace(raw))
	if strings.HasPrefix(raw, "http://") {
		rest := raw[len("http://"):]
		if strings.HasSuffix(rest, ":80") && strings.Count(rest, ":") == 1 {
			return "http://" + strings.TrimSuffix(rest, ":80")
		}
		return raw
	}
	if strings.HasPrefix(raw, "https://") {
		rest := raw[len("https://"):]
		if strings.HasSuffix(rest, ":443") && strings.Count(rest, ":") == 1 {
			return "https://" + strings.TrimSuffix(rest, ":443")
		}
		return raw
	}
	return raw
}

// BusinessOriginAllowed applies the D0 origin policy: native clients without
// an Origin header are allowed to continue to identity verification; any
// present Origin is only allowed when it exactly matches an explicit entry in
// the non-empty allowlist. Wildcards are never permitted.
func BusinessOriginAllowed(values []string, allowed []string) bool {
	decision, origin := ClassifyOrigin(values)
	if decision == OriginAbsent {
		return true
	}
	if decision != OriginSingleValid {
		return false
	}
	for _, entry := range allowed {
		if entry == "*" || validateOrigin(entry) != nil {
			continue
		}
		if strings.EqualFold(normalizeOrigin(entry), origin) {
			return true
		}
	}
	return false
}

// BusinessToolNames returns the fixed three D0 tool names in contract order.
func BusinessToolNames() []ToolName {
	return []ToolName{ToolListDataTables, ToolGetTableSchema, ToolQueryBusinessData}
}

// IsBusinessToolName reports whether name is one of the exact three fixed
// business tool names. Alias or prefix matching is intentionally absent.
func IsBusinessToolName(name string) bool {
	switch ToolName(name) {
	case ToolListDataTables, ToolGetTableSchema, ToolQueryBusinessData:
		return true
	default:
		return false
	}
}

// ServiceDependencies carries only server-trusted ports. Nil ports fail
// closed; credentials are never accepted or resolved here beyond the
// configured SecretProvider owned by the executor/control plane.
type ServiceDependencies struct {
	Control  *PGBeginAdmission
	Executor *PGExecutor
	Encoder  *Encoder
}

// Service is the default-off application service boundary. It owns identity
// sealing, module/origin/entry gating and delegation to the reviewed
// PGExecutor. It never auto-enables and never reads real secrets.
type Service struct {
	cfg      AssemblyConfig
	control  *PGBeginAdmission
	executor *PGExecutor
	now      NowFunc
}

// NewService builds the boundary. Invalid configuration, a missing PG control
// plane or a disabled module produces a service that fails closed with fixed
// codes and never touches the database.
func NewService(cfg AssemblyConfig, deps ServiceDependencies) *Service {
	svc := &Service{cfg: cfg, control: deps.Control, executor: deps.Executor}
	if svc.now == nil {
		svc.now = defaultNow()
	}
	if err := ValidateAssemblyConfig(cfg); err != nil {
		svc.cfg = DefaultAssemblyConfig()
	}
	return svc
}

func defaultNow() NowFunc { return time.Now }

// Enabled reports whether business tool execution is active under the
// assembly contract.
func (s *Service) Enabled() bool {
	return s != nil && BusinessFamilyActive(s.cfg) && s.control != nil && s.executor != nil
}

// RoutesActive reports whether the Personal identity routes must mount
// authentication regardless of tool-family state.
func (s *Service) RoutesActive() bool {
	return s != nil && RoutesActive(s.cfg)
}

// Tools returns the recognized business tools. An inactive service advertises
// no executable tools so callers cannot rely on list filtering for security.
func (s *Service) Tools() []ToolName {
	if !s.Enabled() {
		return []ToolName{}
	}
	names := BusinessToolNames()
	out := make([]ToolName, 0, len(names))
	for _, name := range names {
		// Only query_business_data has a complete reviewed executor path.
		// Metadata tools are recognized but reported unsupported, never guessed.
		if name == ToolQueryBusinessData {
			out = append(out, name)
		}
	}
	return out
}

// ServiceCallInput is the server-verified input for one business tool call.
// Identity material is filled only by the trusted identity verifier.
type ServiceCallInput struct {
	Identity         *PersonalIdentity
	EntryPoint       EntryPoint
	ToolName         ToolName
	RequestID        RequestID
	OriginHeaders    []string
	RawQuery         []byte
	Catalog          Catalog
	Grant            VerifiedGrant
	ClientName       string
	ClientVersion    string
	ClientSource     string
	AbsoluteDeadline time.Time
}

// ServiceCallResult mirrors the PG executor result at the service boundary.
type ServiceCallResult struct {
	QueryID  string
	Status   string
	RPCBytes []byte
}

// Call executes one authenticated business tool call or fails closed with a
// fixed code. The authenticated attempt is persisted before parameter, origin
// or capability rejection; unsupported metadata tools are audited and never
// executed. A disabled Personal total switch has no authenticated query
// identity and therefore never fabricates a BEGIN.
func (s *Service) Call(ctx context.Context, in ServiceCallInput) (*ServiceCallResult, error) {
	if s == nil || !s.cfg.PersonalMCPEnabled {
		return nil, codeError(CodeBusinessDataDisabled)
	}
	if in.Identity == nil || !in.Identity.Valid() ||
		in.Identity.Expired(s.now()) || !IsBusinessToolName(string(in.ToolName)) {
		return nil, codeError(CodeUnauthenticated)
	}
	if in.EntryPoint != EntryPointExternal && in.EntryPoint != EntryPointIsolated {
		return nil, codeError(CodeInvalidArguments)
	}
	if !BusinessFamilyActive(s.cfg) {
		// Business family is not wired/configured, but the Personal identity
		// entry is live: a recognized direct call is still audited as denied.
		if s.control == nil {
			return nil, codeError(CodeBusinessDataDisabled)
		}
		inv, ierr := s.sealCallInvocation(in)
		if ierr != nil {
			return nil, codeError(CodeUnauthenticated)
		}
		return s.finalizeDenied(ctx, inv, in.RequestID, CodeBusinessDataDisabled)
	}
	now := s.now()
	deadline := in.AbsoluteDeadline
	if deadline.IsZero() || !deadline.After(now) || deadline.After(now.Add(MaxAttemptTotal)) {
		deadline = now.Add(MaxAttemptTotal)
	}
	queryID := uuid.NewString()
	eventKey := "bd:" + uuid.NewString()
	inv, err := SealVerifiedInvocation(PrincipalBinding{
		UserID:           in.Identity.UserID,
		KeyID:            in.Identity.KeyID,
		ExpectedKeyHash:  in.Identity.ExpectedKeyHash,
		EntryPoint:       in.EntryPoint,
		ToolName:         in.ToolName,
		QueryID:          queryID,
		EventKey:         eventKey,
		TraceID:          "trace-" + queryID,
		AbsoluteDeadline: deadline,
		ClientName:       in.ClientName,
		ClientVersion:    in.ClientVersion,
		ClientSource:     in.ClientSource,
	})
	if err != nil {
		return nil, codeError(CodeUnauthenticated)
	}
	if s.executor == nil || s.control == nil {
		return nil, codeError(CodeCoordinatorUnavailable)
	}
	// Local origin gate: any authenticated call carrying a disallowed Origin
	// is still persisted as a denied attempt below, never silently dropped.
	originOK := BusinessOriginAllowed(in.OriginHeaders, s.cfg.AllowedOrigins)
	isolatedOK := in.EntryPoint != EntryPointIsolated || s.cfg.AllowIsolated
	if !originOK || !isolatedOK {
		return s.finalizeDenied(ctx, inv, in.RequestID, CodePermissionDenied)
	}
	if in.ToolName == ToolQueryBusinessData {
		if in.Catalog.SourceID == "" || in.Grant.UserID != in.Identity.UserID ||
			!validAuthoritySnapshot(in.Catalog, in.Grant) {
			return s.finalizeDenied(ctx, inv, in.RequestID, CodePermissionDenied)
		}
		res, err := s.executor.Execute(ctx, PGExecuteRequest{
			Inv: inv, RequestID: in.RequestID, RawQuery: in.RawQuery, Catalog: in.Catalog, Grant: in.Grant,
		})
		if err != nil {
			return nil, fixedPublicError(err, CodeOf(err))
		}
		if res == nil {
			return nil, codeError(CodeOutputEncodingError)
		}
		return &ServiceCallResult{QueryID: res.QueryID, Status: res.Status, RPCBytes: res.RPCBytes}, nil
	}
	// list_data_tables and get_data_table_schema have catalog/encoder helpers
	// but no reviewed PG metadata-lease path yet. Fail closed after BEGIN so
	// the authenticated attempt is accurately audited as unsupported.
	return s.finalizeDenied(ctx, inv, in.RequestID, CodeBusinessDataUnsupported)
}

// sealCallInvocation seals a short-lived invocation for an audited denial
// path that runs before any parameter or origin validation.
func (s *Service) sealCallInvocation(in ServiceCallInput) (*VerifiedInvocation, error) {
	now := s.now()
	deadline := in.AbsoluteDeadline
	if deadline.IsZero() || !deadline.After(now) || deadline.After(now.Add(MaxAttemptTotal)) {
		deadline = now.Add(MaxAttemptTotal)
	}
	queryID := uuid.NewString()
	return SealVerifiedInvocation(PrincipalBinding{
		UserID:           in.Identity.UserID,
		KeyID:            in.Identity.KeyID,
		ExpectedKeyHash:  in.Identity.ExpectedKeyHash,
		EntryPoint:       in.EntryPoint,
		ToolName:         in.ToolName,
		QueryID:          queryID,
		EventKey:         "bd:" + uuid.NewString(),
		TraceID:          "trace-" + queryID,
		AbsoluteDeadline: deadline,
		ClientName:       in.ClientName,
		ClientVersion:    in.ClientVersion,
		ClientSource:     in.ClientSource,
	})
}

// finalizeDenied persists a terminal denial for an authenticated attempt that
// was rejected before any lease or MySQL I/O.
func (s *Service) finalizeDenied(
	ctx context.Context,
	inv *VerifiedInvocation,
	requestID RequestID,
	code Code,
) (*ServiceCallResult, error) {
	started, err := s.control.BeginAttempt(ctx, inv)
	if err != nil {
		return nil, fixedPublicError(err, CodeAuditUnavailable)
	}
	cand := FinalizationCandidate{
		Code: code, Stage: StageStarted, Disposition: LeaseDispositionTerminal, RequestID: requestID,
	}
	res, err := s.control.Finalize(ctx, started, nil, cand)
	if err != nil {
		return nil, fixedPublicError(err, code)
	}
	if res.Code != "" {
		return nil, &Error{Code: res.Code, QueryID: inv.QueryID()}
	}
	return nil, codeError(code)
}

// DecodeKeyHashHex parses a stored 64-character key hash into its in-memory
// comparison form. It is used only by trusted identity loading paths.
func DecodeKeyHashHex(hash string) ([32]byte, error) {
	var out [32]byte
	if len(hash) != 64 {
		return out, codeError(CodeUnauthenticated)
	}
	raw, err := hex.DecodeString(hash)
	if err != nil || len(raw) != 32 {
		return out, codeError(CodeUnauthenticated)
	}
	copy(out[:], raw)
	return out, nil
}
