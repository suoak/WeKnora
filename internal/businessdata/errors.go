// Package businessdata implements the pure, in-memory core of the Personal
// MCP external MySQL business-data query path (P0-B1).
//
// The package deliberately contains no network client, database connection,
// audit writer, quota coordinator, secret provider, MCP transport handler,
// file writer or logger. It provides:
//
//   - strict typed decoding of the 07 tool schemas and the 13-item default
//     configuration with support bounds;
//   - a trusted server-side catalog plus per-request ACL resolution;
//   - read-only parameterized MySQL SELECT compilation (identifiers only from
//     the trusted catalog; every client value is bound via "?");
//   - conservative static complexity budgets and read-only EXPLAIN templates;
//   - final JSON-RPC output encoding with a hard UTF-8 byte budget.
//
// All errors are fixed codes plus an optional server-issued query_id. Driver
// errors, DSNs, credentials, SQL arguments and row values must never be added
// to errors or logs by callers of this package.
package businessdata

import "fmt"

// Code is one of the fixed business-data error codes from the D0 contract.
// No free-form text, driver message or internal identifier may replace it.
type Code string

// Fixed contract error codes returned as code plus optional query_id.
const (
	CodeUnauthenticated         Code = "UNAUTHENTICATED"
	CodeBusinessDataDisabled    Code = "BUSINESS_DATA_DISABLED"
	CodeBusinessDataUnsupported Code = "BUSINESS_DATA_UNSUPPORTED"
	CodePermissionDenied        Code = "PERMISSION_DENIED"
	CodeInvalidArguments        Code = "INVALID_ARGUMENTS"
	CodeSchemaChanged           Code = "SCHEMA_CHANGED"
	CodeRelationUnverified      Code = "RELATION_UNVERIFIED"
	CodeMetricUnverified        Code = "METRIC_UNVERIFIED"
	CodeQueryBudgetExceeded     Code = "QUERY_BUDGET_EXCEEDED"
	CodeRateLimited             Code = "RATE_LIMITED"
	CodeConcurrencyLimited      Code = "CONCURRENCY_LIMITED"
	CodeCoordinatorUnavailable  Code = "COORDINATOR_UNAVAILABLE"
	CodeAuditUnavailable        Code = "AUDIT_UNAVAILABLE"
	CodeSourceUnavailable       Code = "SOURCE_UNAVAILABLE"
	CodeTimedOut                Code = "TIMED_OUT"
	CodeCanceled                Code = "CANCELED"
	CodeRevokedBeforeReturn     Code = "REVOKED_BEFORE_RETURN"
	CodeOutputEncodingError     Code = "OUTPUT_ENCODING_ERROR"
)

var allCodes = [...]Code{
	CodeUnauthenticated,
	CodeBusinessDataDisabled,
	CodeBusinessDataUnsupported,
	CodePermissionDenied,
	CodeInvalidArguments,
	CodeSchemaChanged,
	CodeRelationUnverified,
	CodeMetricUnverified,
	CodeQueryBudgetExceeded,
	CodeRateLimited,
	CodeConcurrencyLimited,
	CodeCoordinatorUnavailable,
	CodeAuditUnavailable,
	CodeSourceUnavailable,
	CodeTimedOut,
	CodeCanceled,
	CodeRevokedBeforeReturn,
	CodeOutputEncodingError,
}

// Valid reports whether c is one of the fixed contract codes.
func (c Code) Valid() bool {
	for _, known := range allCodes {
		if c == known {
			return true
		}
	}
	return false
}

// FailureStatus is the payload status for a failed call. Authorization-family
// codes use "denied"; validation, budget, dependency and encoding failures use
// "error".
type FailureStatus string

// Failure status values used by the fixed failure payload.
const (
	FailureStatusDenied FailureStatus = "denied"
	FailureStatusError  FailureStatus = "error"
)

// FailureStatus maps a fixed code to the payload status used by rejected or
// failed tool calls.
func (c Code) FailureStatus() FailureStatus {
	switch c {
	case CodeUnauthenticated, CodeBusinessDataDisabled, CodeBusinessDataUnsupported,
		CodePermissionDenied, CodeRelationUnverified, CodeMetricUnverified,
		CodeRevokedBeforeReturn:
		return FailureStatusDenied
	default:
		return FailureStatusError
	}
}

// Error is a fixed-code business-data error. Its message contains only the
// code and an optional server-issued query_id; it never carries SQL, bound
// arguments, row data or underlying driver text.
type Error struct {
	Code    Code
	QueryID string
}

func (e *Error) Error() string {
	if e == nil {
		return ""
	}
	if e.QueryID != "" {
		return fmt.Sprintf("%s (query %s)", e.Code, e.QueryID)
	}
	return string(e.Code)
}

// NewError builds a fixed-code error with no query_id.
func NewError(code Code) *Error {
	return &Error{Code: code}
}

// WithQueryID returns a copy of the error tagged with a server-issued
// query_id. Non-business errors are normalised to the supplied fallback code
// so that foreign error text never escapes through this package.
func WithQueryID(err error, queryID string) *Error {
	if err == nil {
		return nil
	}
	if be, ok := err.(*Error); ok {
		copied := *be
		copied.QueryID = queryID
		return &copied
	}
	return &Error{Code: CodeInvalidArguments, QueryID: queryID}
}

// CodeOf extracts the fixed code of err. Foreign errors map to
// CodeInvalidArguments. A nil error returns the empty code.
func CodeOf(err error) Code {
	if err == nil {
		return ""
	}
	if be, ok := err.(*Error); ok {
		return be.Code
	}
	return CodeInvalidArguments
}

// codeError is an internal helper keeping construction terse.
func codeError(code Code) *Error {
	return &Error{Code: code}
}
