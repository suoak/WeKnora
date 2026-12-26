package businessdata

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"errors"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

// PersonalIdentity is the server-verified Personal principal material for one
// business-data call. ExpectedKeyHash is an in-memory comparison value and is
// never logged, serialized or persisted. Business authorization comes only
// from live grants; ScopeType and Capabilities are recorded metadata and never
// grant business access. ExpiresAt is required unless the key is explicitly
// marked as never expiring.
type PersonalIdentity struct {
	KeyID             int64
	UserID            string
	ExpectedKeyHash   [32]byte
	ExpiresAt         time.Time
	NeverExpires      bool
	IdentityOnly      bool
	ScopeType         string
	Capabilities      []string
	PersonalScopeMode string
	CallerTenantID    *int64
}

// Valid reports whether the identity has the minimum server-verified shape.
// Time-based expiry is checked against the live clock at every call.
func (p *PersonalIdentity) Valid() bool {
	if p == nil || p.KeyID <= 0 || p.UserID == "" || len(p.UserID) > 128 ||
		containsControl(p.UserID) {
		return false
	}
	if p.CallerTenantID != nil && *p.CallerTenantID <= 0 {
		return false
	}
	var zero [32]byte
	if subtle.ConstantTimeCompare(p.ExpectedKeyHash[:], zero[:]) == 1 {
		return false
	}
	if p.NeverExpires {
		return p.ExpiresAt.IsZero()
	}
	return !p.ExpiresAt.IsZero()
}

// Expired reports whether the identity's key expiry has passed at now. A
// missing expiry is treated as expired unless NeverExpires is explicitly set.
func (p *PersonalIdentity) Expired(now time.Time) bool {
	if p == nil {
		return true
	}
	if p.NeverExpires {
		return false
	}
	return p.ExpiresAt.IsZero() || !now.Before(p.ExpiresAt)
}

// PersonalIdentityProvider resolves an opaque Personal Bearer credential into
// live server-verified identity material. Implementations must authenticate
// exactly once through the existing controlled Key/owner services (no token
// decryption, no static cache, no workspace/retrieve requirement) and must
// never return partial identity on error.
type PersonalIdentityProvider interface {
	ResolvePersonalIdentity(ctx context.Context, opaqueBearer string) (*PersonalIdentity, error)
}

// sealedIdentity is an immutable internal copy of provider-resolved identity
// material. Callers can never construct or mutate it, so only provider
// output verified by the service can reach BeginAttempt/Finalize.
type sealedIdentity struct {
	keyID           int64
	userID          string
	expectedKeyHash [32]byte
	callerTenantID  *int64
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

// ValidateAssemblyConfig rejects malformed allowlist entries and wildcards
// using the same strict origin parser as request matching. It never enables
// the module by itself.
func ValidateAssemblyConfig(cfg AssemblyConfig) error {
	if len(cfg.AllowedOrigins) > 32 {
		return codeError(CodeInvalidArguments)
	}
	for _, origin := range cfg.AllowedOrigins {
		if _, ok := parseStrictOrigin(origin); !ok {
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
	if strings.EqualFold(values[0], "null") {
		return OriginMalformed, ""
	}
	normalized, ok := parseStrictOrigin(values[0])
	if !ok {
		return OriginMalformed, ""
	}
	return OriginSingleValid, normalized
}

// parseStrictOrigin validates one RFC 6454 http(s) origin without trimming any
// input. It enforces the config.go contract: exact lowercase http(s) scheme,
// non-empty host, optional canonical numeric port 1..65535, no userinfo,
// path, query, fragment, wildcard, backslash or control/space bytes. It
// returns the canonical form with lowercased host and default ports removed.
func parseStrictOrigin(raw string) (string, bool) {
	if raw == "" || len(raw) > 255 {
		return "", false
	}
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c <= 0x20 || c == 0x7f || c >= 0x80 {
			return "", false
		}
	}
	var scheme, rest string
	switch {
	case strings.HasPrefix(raw, "http://"):
		scheme, rest = "http", raw[len("http://"):]
	case strings.HasPrefix(raw, "https://"):
		scheme, rest = "https", raw[len("https://"):]
	default:
		return "", false
	}
	if rest == "" || strings.ContainsAny(rest, "/?#@\\") {
		return "", false
	}
	host, port, hasPort, ok := splitOriginHostPort(rest)
	if !ok || !validOriginHost(host) {
		return "", false
	}
	host = strings.ToLower(host)
	if hasPort {
		if len(port) == 0 || len(port) > 5 || port[0] == '0' {
			return "", false
		}
		for i := 0; i < len(port); i++ {
			if port[i] < '0' || port[i] > '9' {
				return "", false
			}
		}
		p, err := strconv.Atoi(port)
		if err != nil || p < 1 || p > 65535 {
			return "", false
		}
		if (scheme == "http" && p == 80) || (scheme == "https" && p == 443) {
			hasPort = false
		} else {
			port = strconv.Itoa(p)
		}
	}
	out := scheme + "://" + host
	if hasPort {
		out += ":" + port
	}
	return out, true
}

func splitOriginHostPort(authority string) (host, port string, hasPort, ok bool) {
	if strings.HasPrefix(authority, "[") {
		end := strings.IndexByte(authority, ']')
		if end < 0 {
			return "", "", false, false
		}
		host = authority[:end+1]
		rest := authority[end+1:]
		if rest == "" {
			return host, "", false, true
		}
		if rest[0] != ':' {
			return "", "", false, false
		}
		return host, rest[1:], true, true
	}
	idx := strings.LastIndexByte(authority, ':')
	if idx < 0 {
		return authority, "", false, true
	}
	if strings.IndexByte(authority, ':') != idx {
		return "", "", false, false
	}
	return authority[:idx], authority[idx+1:], true, true
}

func validOriginHost(host string) bool {
	if host == "" {
		return false
	}
	if strings.HasPrefix(host, "[") {
		if !strings.HasSuffix(host, "]") {
			return false
		}
		inner := host[1 : len(host)-1]
		return strings.Contains(inner, ":") && net.ParseIP(inner) != nil
	}
	if len(host) > 253 || strings.ContainsAny(host, "[]:%@/\\?#") {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			isLetter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
			isDigit := c >= '0' && c <= '9'
			if !isLetter && !isDigit && c != '-' {
				return false
			}
		}
	}
	return true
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
		normalized, ok := parseStrictOrigin(entry)
		if !ok {
			continue
		}
		if normalized == origin {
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

// IsAuditedBusinessToolName additionally recognizes the fixed neutral denial.
func IsAuditedBusinessToolName(name string) bool {
	return IsBusinessToolName(name) || ToolName(name) == ToolUnknown
}

// ServiceDependencies carries only server-trusted ports. Nil ports fail
// closed; credentials are never accepted or resolved here beyond the
// configured SecretProvider owned by the executor/control plane.
type ServiceDependencies struct {
	Control  *PGBeginAdmission
	Executor *PGExecutor
	Identity PersonalIdentityProvider
	// Metadata optionally enables list_data_tables/get_data_table_schema
	// through the reviewed PG metadata-lease executor. When nil those tools
	// stay fail-closed as BUSINESS_DATA_UNSUPPORTED.
	Metadata *MetadataExecutor
	// SourceID is the server-approved logical source for metadata calls. An
	// empty value leaves metadata tools fail-closed.
	SourceID string
	// Authority resolves server-owned catalog and live grants after BEGIN.
	Authority AuthorityLoader
}

// Service is the default-off application service boundary. It owns identity
// resolution, sealing, module/origin/entry gating and delegation to the
// reviewed PGExecutor (query) and MetadataExecutor (list/schema). It never
// auto-enables and never reads real secrets.
type Service struct {
	cfg       AssemblyConfig
	control   *PGBeginAdmission
	executor  *PGExecutor
	identity  PersonalIdentityProvider
	metadata  *MetadataExecutor
	sourceID  string
	authority AuthorityLoader
	now       NowFunc
}

// NewService builds the boundary. Invalid configuration, a missing PG control
// plane or a disabled module produces a service that fails closed with fixed
// codes and never touches the database. The allowlist is copied and
// normalized so later caller mutations cannot change service behavior.
func NewService(cfg AssemblyConfig, deps ServiceDependencies) *Service {
	svc := &Service{
		control: deps.Control, executor: deps.Executor, identity: deps.Identity,
		metadata: deps.Metadata, sourceID: deps.SourceID, authority: deps.Authority,
	}
	if svc.now == nil {
		svc.now = defaultNow()
	}
	if err := ValidateAssemblyConfig(cfg); err != nil {
		svc.cfg = DefaultAssemblyConfig()
		return svc
	}
	normalized := make([]string, 0, len(cfg.AllowedOrigins))
	for _, origin := range cfg.AllowedOrigins {
		parsed, _ := parseStrictOrigin(origin)
		normalized = append(normalized, parsed)
	}
	cfg.AllowedOrigins = normalized
	svc.cfg = cfg
	return svc
}

func defaultNow() NowFunc { return time.Now }

// Enabled reports whether business tool execution is fully wired and active
// under the assembly contract. A configured family with a nil or incomplete
// executor is not reported as enabled; the metadata lease executor alone
// enables metadata tools without advertising the MySQL query tool.
func (s *Service) Enabled() bool {
	return s != nil && BusinessFamilyActive(s.cfg) && s.control != nil &&
		(s.executorReady() || s.metadataReady())
}

func (s *Service) executorReady() bool {
	e := s.executor
	return e != nil && e.Control != nil && e.Sources != nil && e.Secrets != nil &&
		e.Sessions != nil && e.Observer != nil
}

// metadataReady reports whether the metadata lease executor is wired. It is
// independent of the MySQL query executor: metadata calls never open MySQL.
func (s *Service) metadataReady() bool {
	return s != nil && s.metadata != nil && s.metadata.Control != nil &&
		s.control != nil && s.metadata.Control == s.control &&
		s.sourceID != "" && len(s.sourceID) <= 128 && !containsControl(s.sourceID)
}

// RoutesActive reports whether the Personal identity routes must mount
// authentication regardless of tool-family state.
func (s *Service) RoutesActive() bool {
	return s != nil && RoutesActive(s.cfg)
}

// Tools returns the executable business tools for the current wiring. A
// default-off or unwired service advertises none; list/schema are advertised
// only when the PG metadata-lease executor is wired and the query tool only
// when the full MySQL executor path is ready. Callers still enforce per-user
// grant visibility on every request; this list is never an authorization
// substitute.
func (s *Service) Tools() []ToolName {
	if s == nil || !BusinessFamilyActive(s.cfg) || s.control == nil {
		return []ToolName{}
	}
	out := make([]ToolName, 0, 3)
	queryReady := s.executorReady()
	metadataReady := s.metadataReady()
	for _, name := range BusinessToolNames() {
		switch name {
		case ToolQueryBusinessData:
			if queryReady {
				out = append(out, name)
			}
		case ToolListDataTables, ToolGetTableSchema:
			if metadataReady {
				out = append(out, name)
			}
		}
	}
	return out
}

// ServiceCallInput is the server-verified input for one business tool call.
// Identity is never accepted from the caller: only the opaque bearer is
// resolved through the configured PersonalIdentityProvider.
type ServiceCallInput struct {
	// InvalidRequest is set only by the trusted HTTP adapter after bounded
	// envelope/schema classification. It forces audited denial, never SQL.
	InvalidRequest bool
	OpaqueBearer   string
	EntryPoint     EntryPoint
	ToolName       ToolName
	RequestID      RequestID
	OriginHeaders  []string
	RawQuery       []byte
	Catalog        Catalog
	Grant          VerifiedGrant
	// TableID is the bounded owner-provided table identifier for
	// get_data_table_schema; it is validated against live grants by the
	// metadata admission transaction, never trusted as authorization.
	TableID          string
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
// fixed code. The opaque bearer is resolved through the configured identity
// provider and checked against live PG rows before any authenticated attempt
// is persisted; invalid or forged identity material never reaches
// BeginAttempt/Finalize. Authenticated denials are then persisted via the
// reviewed BeginAttempt/Finalize path before parameter, origin or capability
// rejection. A disabled Personal total switch has no authenticated query
// identity and therefore never fabricates a BEGIN.
func (s *Service) Call(ctx context.Context, in ServiceCallInput) (*ServiceCallResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if s == nil || !s.cfg.PersonalMCPEnabled {
		return nil, codeError(CodeBusinessDataDisabled)
	}
	id, err := s.resolveIdentity(ctx, in.OpaqueBearer)
	if err != nil {
		return nil, err
	}
	if !IsAuditedBusinessToolName(string(in.ToolName)) {
		return nil, codeError(CodeInvalidArguments)
	}
	if in.EntryPoint != EntryPointExternal && in.EntryPoint != EntryPointIsolated {
		return nil, codeError(CodeInvalidArguments)
	}
	identityCtx, cancelIdentity := context.WithTimeout(context.WithoutCancel(ctx), PGTxBudgetCap)
	identityCode := s.validateLiveIdentity(identityCtx, id)
	cancelIdentity()
	if identityCode != "" {
		return nil, codeError(identityCode)
	}
	if !BusinessFamilyActive(s.cfg) {
		// Business family is not wired/configured, but the Personal identity
		// entry is live: a recognized direct call is still audited as denied.
		if s.control == nil {
			return nil, codeError(CodeBusinessDataDisabled)
		}
		inv, ierr := s.buildInvocation(id, in)
		if ierr != nil {
			return nil, codeError(CodeInvalidArguments)
		}
		return s.finalizeDenied(ctx, inv, in.RequestID, CodeBusinessDataDisabled)
	}
	if s.control == nil {
		return nil, codeError(CodeCoordinatorUnavailable)
	}
	inv, ierr := s.buildInvocation(id, in)
	if ierr != nil {
		return nil, codeError(CodeInvalidArguments)
	}
	if ctx.Err() != nil {
		code := CodeCanceled
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			code = CodeTimedOut
		}
		return s.finalizeDenied(ctx, inv, in.RequestID, code)
	}
	// Local origin gate: any authenticated call carrying a disallowed Origin
	// is still persisted as a denied attempt below, never silently dropped.
	originOK := BusinessOriginAllowed(in.OriginHeaders, s.cfg.AllowedOrigins)
	isolatedOK := in.EntryPoint != EntryPointIsolated || s.cfg.AllowIsolated
	if !originOK || !isolatedOK {
		return s.finalizeDenied(ctx, inv, in.RequestID, CodePermissionDenied)
	}
	if in.InvalidRequest || in.ToolName == ToolUnknown {
		return s.finalizeDenied(ctx, inv, in.RequestID, CodeInvalidArguments)
	}
	if in.ToolName != ToolQueryBusinessData {
		// list_data_tables and get_data_table_schema use the reviewed PG
		// metadata-lease executor when wired; otherwise they stay fail-closed
		// as unsupported so the attempt is accurately audited as denied and
		// never guessed or executed.
		if !s.metadataReady() {
			return s.finalizeDenied(ctx, inv, in.RequestID, CodeBusinessDataUnsupported)
		}
		attempt, err := s.beginAuditedAttempt(ctx, inv)
		if err != nil {
			return nil, fixedPublicError(err, CodeAuditUnavailable)
		}
		res, merr := s.metadata.Execute(ctx, MetadataRequest{
			Attempt: attempt, Inv: inv, RequestID: in.RequestID, SourceID: s.sourceID, TableID: in.TableID,
		})
		if merr != nil {
			return nil, serviceCallError(merr)
		}
		if res == nil {
			return nil, codeError(CodeOutputEncodingError)
		}
		return &ServiceCallResult{QueryID: res.QueryID, Status: res.Status, RPCBytes: res.RPCBytes}, nil
	}
	if s.executor == nil || s.executor.Control == nil {
		return s.finalizeDenied(ctx, inv, in.RequestID, CodeCoordinatorUnavailable)
	}
	var attempt AttemptHandle
	if s.authority != nil {
		// Production HTTP wiring never accepts catalog/grant from a request.
		// BEGIN precedes every authority read and all denial paths finalize it.
		attempt, err = s.beginAuditedAttempt(ctx, inv)
		if err != nil {
			return nil, fixedPublicError(err, CodeAuditUnavailable)
		}
		in.Catalog, in.Grant, err = s.authority.LoadAuthority(ctx, AuthorityRequest{
			UserID: id.userID, SourceID: s.sourceID, EntryPoint: in.EntryPoint, OriginHeaders: in.OriginHeaders,
		})
		if err != nil {
			return s.finalizeAttemptDenied(ctx, attempt, in.RequestID, CodeOf(err))
		}
	}
	if in.Catalog.SourceID == "" || in.Grant.UserID != id.userID ||
		!validAuthoritySnapshot(in.Catalog, in.Grant) {
		if attempt.inv != nil {
			return s.finalizeAttemptDenied(ctx, attempt, in.RequestID, CodePermissionDenied)
		}
		return s.finalizeDenied(ctx, inv, in.RequestID, CodePermissionDenied)
	}
	res, err := s.executor.Execute(ctx, PGExecuteRequest{
		Attempt: attempt, Inv: inv, RequestID: in.RequestID,
		RawQuery: in.RawQuery, Catalog: in.Catalog, Grant: in.Grant,
	})
	if err != nil {
		return nil, serviceCallError(err)
	}
	if res == nil {
		return nil, codeError(CodeOutputEncodingError)
	}
	return &ServiceCallResult{QueryID: res.QueryID, Status: res.Status, RPCBytes: res.RPCBytes}, nil
}

func serviceCallError(err error) error {
	var fixed *Error
	if errors.As(err, &fixed) && fixed.Code.Valid() && validQueryID(fixed.QueryID) {
		return &Error{Code: fixed.Code, QueryID: fixed.QueryID}
	}
	return fixedPublicError(err, CodeOf(err))
}

// resolveIdentity authenticates the opaque bearer through the configured
// provider and copies only valid, unexpired, sealed identity material.
func (s *Service) resolveIdentity(ctx context.Context, opaqueBearer string) (sealedIdentity, error) {
	if s == nil || s.identity == nil || opaqueBearer == "" {
		return sealedIdentity{}, codeError(CodeUnauthenticated)
	}
	resolved, err := s.identity.ResolvePersonalIdentity(ctx, opaqueBearer)
	if err != nil || resolved == nil || !resolved.Valid() || resolved.Expired(s.now()) {
		return sealedIdentity{}, codeError(CodeUnauthenticated)
	}
	sealed := sealedIdentity{
		keyID: resolved.KeyID, userID: resolved.UserID,
		expectedKeyHash: resolved.ExpectedKeyHash,
	}
	if resolved.CallerTenantID != nil {
		tenant := *resolved.CallerTenantID
		if tenant <= 0 {
			return sealedIdentity{}, codeError(CodeUnauthenticated)
		}
		sealed.callerTenantID = &tenant
	}
	return sealed, nil
}

// validateLiveIdentity rechecks the resolved owner and key against current PG
// rows before an authenticated attempt is persisted. It uses the dedicated
// bounded business pool transaction path (non-blocking local slot, 100ms
// acquire and statement timeout) and never creates an audit row or lease.
// Invalid identity never reaches BeginAttempt/Finalize.
func (s *Service) validateLiveIdentity(ctx context.Context, id sealedIdentity) Code {
	if s == nil || s.control == nil || s.control.pools == nil || s.control.pools.business == nil {
		return CodeCoordinatorUnavailable
	}
	deadline := s.now().Add(PGStatementTimeout)
	code := Code("")
	err := s.control.pools.withBusinessTx(ctx, deadline, "",
		func(txCtx context.Context, tx *sql.Tx, _ pgTxTiming) error {
			var active bool
			var deleted sql.NullTime
			if err := tx.QueryRowContext(txCtx,
				`SELECT is_active, deleted_at FROM users WHERE id = $1`, id.userID).
				Scan(&active, &deleted); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return codeError(CodePermissionDenied)
				}
				return err
			}
			if !active || deleted.Valid {
				return codeError(CodePermissionDenied)
			}
			var owner sql.NullString
			var keyHash string
			var revoked, expires sql.NullTime
			var dbNow time.Time
			if err := tx.QueryRowContext(txCtx, `
SELECT owner_user_id, key_hash, revoked_at, expires_at, clock_timestamp()
FROM tenant_api_keys WHERE id = $1`, id.keyID).
				Scan(&owner, &keyHash, &revoked, &expires, &dbNow); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return codeError(CodePermissionDenied)
				}
				return err
			}
			if !owner.Valid || owner.String != id.userID || revoked.Valid ||
				(expires.Valid && !dbNow.Before(expires.Time)) ||
				!keyHashMatches(keyHash, id.expectedKeyHash) {
				return codeError(CodePermissionDenied)
			}
			return nil
		})
	if err == nil {
		return ""
	}
	if be, ok := err.(*Error); ok && be.Code.Valid() && be.Code != CodeInvalidArguments {
		code = be.Code
	} else if classified := classifyPGError(err); classified != nil {
		if c := CodeOf(classified); c.Valid() && c != CodeInvalidArguments {
			code = c
		}
	}
	if code == "" {
		code = CodeCoordinatorUnavailable
	}
	return code
}

// buildInvocation seals one short-lived invocation from the sealed identity
// and caller-supplied bounded request metadata. All paths use this single
// helper so query and denial attempts are built identically.
func (s *Service) buildInvocation(id sealedIdentity, in ServiceCallInput) (*VerifiedInvocation, error) {
	now := s.now()
	deadline := in.AbsoluteDeadline
	if deadline.IsZero() || !deadline.After(now) || deadline.After(now.Add(MaxAttemptTotal)) {
		deadline = now.Add(MaxAttemptTotal)
	}
	queryID := uuid.NewString()
	return SealVerifiedInvocation(PrincipalBinding{
		UserID:           id.userID,
		KeyID:            id.keyID,
		ExpectedKeyHash:  id.expectedKeyHash,
		CallerTenantID:   id.callerTenantID,
		EntryPoint:       in.EntryPoint,
		ToolName:         in.ToolName,
		QueryID:          queryID,
		EventKey:         "bd:" + uuid.NewString(),
		TraceID:          "trace-" + queryID,
		AbsoluteDeadline: deadline,
		ClientName:       in.ClientName,
		ClientVersion:    in.ClientVersion,
		ClientSource:     in.ClientSource,
		OriginHeaders:    in.OriginHeaders,
	})
}

// finalizeDenied persists a terminal denial for a live-verified authenticated
// attempt that was rejected before any lease or MySQL I/O. StageEncoded is
// used only so the reviewed codeForStage helper reports PERMISSION_DENIED if
// Finalize live revalidation fails, instead of masking it with the requested
// pre-dispatch denial code; no candidate RPC exists and no stage is persisted.
func (s *Service) finalizeDenied(
	ctx context.Context,
	inv *VerifiedInvocation,
	requestID RequestID,
	code Code,
) (*ServiceCallResult, error) {
	started, err := s.beginAuditedAttempt(ctx, inv)
	if err != nil {
		return nil, fixedPublicError(err, CodeAuditUnavailable)
	}
	return s.finalizeAttemptDenied(ctx, started, requestID, code)
}

func (s *Service) beginAuditedAttempt(ctx context.Context, inv *VerifiedInvocation) (AttemptHandle, error) {
	auditCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), PGTxBudgetCap)
	defer cancel()
	return s.control.BeginAttempt(auditCtx, inv)
}

func (s *Service) finalizeAttemptDenied(
	ctx context.Context, started AttemptHandle, requestID RequestID, code Code,
) (*ServiceCallResult, error) {
	inv := started.inv
	if inv == nil {
		return nil, codeError(CodeAuditUnavailable)
	}
	if !code.Valid() {
		code = CodeCoordinatorUnavailable
	}
	cand := FinalizationCandidate{
		Code: code, Stage: StageEncoded, Disposition: LeaseDispositionTerminal, RequestID: requestID,
	}
	res, err := s.control.Finalize(ctx, started, nil, cand)
	if err != nil {
		return nil, fixedPublicError(err, code)
	}
	if res.Code != "" {
		return nil, &Error{Code: res.Code, QueryID: inv.QueryID()}
	}
	return nil, &Error{Code: code, QueryID: inv.QueryID()}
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
