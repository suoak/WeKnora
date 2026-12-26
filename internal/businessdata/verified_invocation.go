package businessdata

import (
	"crypto/subtle"
	"encoding/hex"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

// EntryPoint is one of the fixed authenticated business-data entry points.
type EntryPoint string

const (
	// EntryPointExternal is the direct external HTTP/MCP business entry point.
	EntryPointExternal EntryPoint = "external"
	// EntryPointIsolated is the isolated/private business entry point.
	EntryPointIsolated EntryPoint = "isolated"
)

// ToolName is one of the three approved business-data tools.
type ToolName string

const (
	// ToolUnknown is an authenticated neutral denial, never an executable or
	// advertised tool. Untrusted routing strings are not copied into audit.
	ToolUnknown ToolName = "unknown"
	// ToolListDataTables is the list_data_tables business tool.
	ToolListDataTables ToolName = "list_data_tables"
	// ToolGetTableSchema is the get_data_table_schema business tool.
	ToolGetTableSchema ToolName = "get_data_table_schema"
	// ToolQueryBusinessData is the query_business_data business tool.
	ToolQueryBusinessData ToolName = "query_business_data"
)

// PrincipalBinding is the server-verified identity material accepted only by
// the trusted identity verifier through SealVerifiedInvocation. ExpectedKeyHash
// is in-memory comparison material and is never logged, serialized or
// persisted. CallerTenantID is nil for pure business context.
type PrincipalBinding struct {
	UserID           string
	KeyID            int64
	ExpectedKeyHash  [32]byte
	CallerTenantID   *int64
	EntryPoint       EntryPoint
	ToolName         ToolName
	QueryID          string
	EventKey         string
	TraceID          string
	AbsoluteDeadline time.Time
	ClientName       string
	ClientVersion    string
	ClientSource     string
	// OriginHeaders is classified by the trusted HTTP adapter, never a claim
	// of authorization. Malformed/present origins remain available for denial.
	OriginHeaders []string
}

// VerifiedInvocation is immutable and sealed. Fields are unexported and no
// decoder or constructor other than SealVerifiedInvocation can create one. It
// contains no client-supplied flags or credentials.
type VerifiedInvocation struct {
	userID           string
	keyID            int64
	expectedKeyHash  [32]byte
	callerTenantID   *int64
	entryPoint       EntryPoint
	toolName         ToolName
	queryID          string
	eventKey         string
	traceID          string
	absoluteDeadline time.Time
	clientName       string
	clientVersion    string
	clientSource     string
	originHeaders    []string
}

// QueryID returns the server-issued query identifier.
func (v *VerifiedInvocation) QueryID() string {
	if v == nil {
		return ""
	}
	return v.queryID
}

// UserID returns the verified owner user identifier.
func (v *VerifiedInvocation) UserID() string {
	if v == nil {
		return ""
	}
	return v.userID
}

// KeyID returns the verified API key identifier.
func (v *VerifiedInvocation) KeyID() int64 {
	if v == nil {
		return 0
	}
	return v.keyID
}

// CallerTenantID returns a copy of the optional caller tenant identifier.
func (v *VerifiedInvocation) CallerTenantID() *int64 {
	if v == nil || v.callerTenantID == nil {
		return nil
	}
	copied := *v.callerTenantID
	return &copied
}

// EntryPoint returns the fixed entry point.
func (v *VerifiedInvocation) EntryPoint() EntryPoint {
	if v == nil {
		return ""
	}
	return v.entryPoint
}

// ToolName returns the fixed tool name.
func (v *VerifiedInvocation) ToolName() ToolName {
	if v == nil {
		return ""
	}
	return v.toolName
}

// EventKey returns the server-issued usage event key.
func (v *VerifiedInvocation) EventKey() string {
	if v == nil {
		return ""
	}
	return v.eventKey
}

// TraceID returns the trace identifier.
func (v *VerifiedInvocation) TraceID() string {
	if v == nil {
		return ""
	}
	return v.traceID
}

// AbsoluteDeadline returns the absolute attempt deadline.
func (v *VerifiedInvocation) AbsoluteDeadline() time.Time {
	if v == nil {
		return time.Time{}
	}
	return v.absoluteDeadline
}

func (v *VerifiedInvocation) clientNameText() string    { return v.clientName }
func (v *VerifiedInvocation) clientVersionText() string { return v.clientVersion }
func (v *VerifiedInvocation) clientSourceText() string  { return v.clientSource }
func (v *VerifiedInvocation) expectedKeyHashCopy() [32]byte {
	return v.expectedKeyHash
}

// SealVerifiedInvocation is called only by the trusted server identity
// assembly after authenticating the principal and loading the current key
// generation/hash. All required fields must be server-issued; the zero hash is
// rejected, and the absolute deadline must be in the future and within the
// server maximum attempt total.
func SealVerifiedInvocation(b PrincipalBinding) (*VerifiedInvocation, error) {
	return sealVerifiedInvocationAt(b, time.Now())
}

func sealVerifiedInvocationAt(b PrincipalBinding, now time.Time) (*VerifiedInvocation, error) {
	if len(b.UserID) == 0 || len(b.UserID) > 128 || !utf8.ValidString(b.UserID) ||
		containsControl(b.UserID) {
		return nil, codeError(CodeInvalidArguments)
	}
	if b.KeyID <= 0 {
		return nil, codeError(CodeInvalidArguments)
	}
	var zero [32]byte
	if subtle.ConstantTimeCompare(b.ExpectedKeyHash[:], zero[:]) == 1 {
		return nil, codeError(CodeInvalidArguments)
	}
	if _, err := uuid.Parse(b.QueryID); err != nil {
		return nil, codeError(CodeInvalidArguments)
	}
	if b.EventKey == "" || len(b.EventKey) > 255 || containsControl(b.EventKey) {
		return nil, codeError(CodeInvalidArguments)
	}
	if len(b.TraceID) > 255 || containsControl(b.TraceID) {
		return nil, codeError(CodeInvalidArguments)
	}
	switch b.EntryPoint {
	case EntryPointExternal, EntryPointIsolated:
	default:
		return nil, codeError(CodeInvalidArguments)
	}
	switch b.ToolName {
	case ToolListDataTables, ToolGetTableSchema, ToolQueryBusinessData, ToolUnknown:
	default:
		return nil, codeError(CodeInvalidArguments)
	}
	if b.CallerTenantID != nil && *b.CallerTenantID <= 0 {
		return nil, codeError(CodeInvalidArguments)
	}
	if b.AbsoluteDeadline.IsZero() || !b.AbsoluteDeadline.After(now) ||
		b.AbsoluteDeadline.After(now.Add(MaxAttemptTotal)) {
		return nil, codeError(CodeInvalidArguments)
	}
	if len(b.ClientName) > 128 || containsControl(b.ClientName) ||
		len(b.ClientVersion) > 64 || containsControl(b.ClientVersion) ||
		len(b.ClientSource) > 32 || containsControl(b.ClientSource) {
		return nil, codeError(CodeInvalidArguments)
	}
	var tenant *int64
	if b.CallerTenantID != nil {
		v := *b.CallerTenantID
		tenant = &v
	}
	return &VerifiedInvocation{
		userID:           b.UserID,
		keyID:            b.KeyID,
		expectedKeyHash:  b.ExpectedKeyHash,
		callerTenantID:   tenant,
		entryPoint:       b.EntryPoint,
		toolName:         b.ToolName,
		queryID:          strings.ToLower(b.QueryID),
		eventKey:         b.EventKey,
		traceID:          b.TraceID,
		absoluteDeadline: b.AbsoluteDeadline,
		clientName:       b.ClientName,
		clientVersion:    b.ClientVersion,
		clientSource:     b.ClientSource,
		originHeaders:    append([]string(nil), b.OriginHeaders...),
	}, nil
}

func containsControl(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

// keyHashMatches compares the persisted hex key hash with the sealed in-memory
// expected hash in constant time. Malformed stored values never match.
func keyHashMatches(storedHash string, expected [32]byte) bool {
	if len(storedHash) != 64 {
		return false
	}
	decoded, err := hex.DecodeString(storedHash)
	if err != nil || len(decoded) != 32 {
		return false
	}
	return subtle.ConstantTimeCompare(decoded, expected[:]) == 1
}
