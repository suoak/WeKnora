package businessdata

import "fmt"

// Default values of the 13 business_data_policy items. They match the D0
// contract exactly; this package never enables the feature by itself.
const (
	DefaultEnabled                    = false
	DefaultGlobalQPS                  = 3
	DefaultMaxConcurrentQueries       = 3
	DefaultPerUserMaxConcurrent       = 1
	DefaultMaxResultBytes             = 262144
	DefaultMaxRows                    = 1000
	DefaultQueryTimeoutSeconds        = 5
	DefaultMaxOpenConnections         = 5
	DefaultMaxIdleConnections         = 2
	DefaultAuditRequired              = true
	DefaultRetainDays                 = 90
	DefaultAllowIsolatedAccess        = false
	DefaultDSLMaxLeaves               = 64
	DefaultDSLPredicateDepth          = 4
	DefaultRequestMaxBytes            = 65536
	DefaultDSLValueMaxBytes           = 4096
)

// Policy is the 13-item global business-data configuration. The struct is a
// value type so callers cannot mutate a shared snapshot after validation.
type Policy struct {
	Enabled                     bool     `json:"enabled"`
	AllowedOrigins              []string `json:"allowed_origins"`
	GlobalQPS                   int      `json:"global_qps"`
	MaxConcurrentQueries        int      `json:"max_concurrent_queries"`
	PerUserMaxConcurrentQueries int      `json:"per_user_max_concurrent_queries"`
	MaxResultBytes              int      `json:"max_result_bytes"`
	MaxRows                     int      `json:"max_rows"`
	QueryTimeoutSeconds         int      `json:"query_timeout_seconds"`
	MaxOpenConnections          int      `json:"max_open_connections"`
	MaxIdleConnections          int      `json:"max_idle_connections"`
	AuditRequired               bool     `json:"audit_required"`
	RetainDays                  int      `json:"retain_days"`
	AllowIsolatedAccess         bool     `json:"allow_isolated_access"`
}

// DefaultPolicy returns the exact 13 contract defaults. allowed_origins is a
// fresh empty slice so callers cannot share backing storage.
func DefaultPolicy() Policy {
	return Policy{
		Enabled:                     DefaultEnabled,
		AllowedOrigins:              []string{},
		GlobalQPS:                   DefaultGlobalQPS,
		MaxConcurrentQueries:        DefaultMaxConcurrentQueries,
		PerUserMaxConcurrentQueries: DefaultPerUserMaxConcurrent,
		MaxResultBytes:              DefaultMaxResultBytes,
		MaxRows:                     DefaultMaxRows,
		QueryTimeoutSeconds:         DefaultQueryTimeoutSeconds,
		MaxOpenConnections:          DefaultMaxOpenConnections,
		MaxIdleConnections:          DefaultMaxIdleConnections,
		AuditRequired:               DefaultAuditRequired,
		RetainDays:                  DefaultRetainDays,
		AllowIsolatedAccess:         DefaultAllowIsolatedAccess,
	}
}

// Support bounds. These are the widest ranges the static core supports. The
// contract only allows review-approved tightening of the shared quotas; a
// policy outside these bounds is rejected rather than silently clamped.
const (
	MinPolicyGlobalQPS                 = 1
	MaxPolicyGlobalQPS                 = 3
	MinPolicyMaxConcurrentQueries      = 1
	MaxPolicyMaxConcurrentQueries      = 3
	MinPolicyPerUserMaxConcurrentQuery = 1
	MaxPolicyPerUserMaxConcurrentQuery = 1
	MinPolicyMaxResultBytes            = 1024
	MaxPolicyMaxResultBytes            = 262144
	MinPolicyMaxRows                   = 1
	MaxPolicyMaxRows                   = 1000
	MinPolicyQueryTimeoutSeconds       = 1
	MaxPolicyQueryTimeoutSeconds       = 5
	MinPolicyMaxOpenConnections        = 1
	MaxPolicyMaxOpenConnections        = 5
	MinPolicyMaxIdleConnections        = 0
	MaxPolicyMaxIdleConnections        = 2
	MinPolicyRetainDays                = 1
	MaxPolicyRetainDays                = 90
)

// ValidatePolicy checks types, nullness (via the pointer-free value) and
// support bounds for the 13 configuration items.
func ValidatePolicy(p Policy) error {
	// Enabled is structurally valid either way; this pure core never turns the
	// feature on (DefaultPolicy keeps enabled=false) and enabling remains an
	// integration/admin decision gated by later work.
	if p.AllowedOrigins == nil {
		return fmt.Errorf("policy: allowed_origins must not be null")
	}
	if len(p.AllowedOrigins) > 32 {
		return fmt.Errorf("policy: too many allowed_origins")
	}
	for _, origin := range p.AllowedOrigins {
		if err := validateOrigin(origin); err != nil {
			return fmt.Errorf("policy: allowed_origins: %w", err)
		}
	}
	if p.GlobalQPS < MinPolicyGlobalQPS || p.GlobalQPS > MaxPolicyGlobalQPS {
		return fmt.Errorf("policy: global_qps out of range")
	}
	if p.MaxConcurrentQueries < MinPolicyMaxConcurrentQueries || p.MaxConcurrentQueries > MaxPolicyMaxConcurrentQueries {
		return fmt.Errorf("policy: max_concurrent_queries out of range")
	}
	if p.PerUserMaxConcurrentQueries < MinPolicyPerUserMaxConcurrentQuery ||
		p.PerUserMaxConcurrentQueries > MaxPolicyPerUserMaxConcurrentQuery {
		return fmt.Errorf("policy: per_user_max_concurrent_queries out of range")
	}
	if p.PerUserMaxConcurrentQueries > p.MaxConcurrentQueries {
		return fmt.Errorf("policy: per_user_max_concurrent_queries must not exceed max_concurrent_queries")
	}
	if p.MaxResultBytes < MinPolicyMaxResultBytes || p.MaxResultBytes > MaxPolicyMaxResultBytes {
		return fmt.Errorf("policy: max_result_bytes out of range")
	}
	if p.MaxRows < MinPolicyMaxRows || p.MaxRows > MaxPolicyMaxRows {
		return fmt.Errorf("policy: max_rows out of range")
	}
	if p.QueryTimeoutSeconds < MinPolicyQueryTimeoutSeconds || p.QueryTimeoutSeconds > MaxPolicyQueryTimeoutSeconds {
		return fmt.Errorf("policy: query_timeout_seconds out of range")
	}
	if p.MaxOpenConnections < MinPolicyMaxOpenConnections || p.MaxOpenConnections > MaxPolicyMaxOpenConnections {
		return fmt.Errorf("policy: max_open_connections out of range")
	}
	if p.MaxIdleConnections < MinPolicyMaxIdleConnections || p.MaxIdleConnections > MaxPolicyMaxIdleConnections {
		return fmt.Errorf("policy: max_idle_connections out of range")
	}
	if p.MaxIdleConnections > p.MaxOpenConnections {
		return fmt.Errorf("policy: max_idle_connections must not exceed max_open_connections")
	}
	if !p.AuditRequired {
		// P0 requires audit; disabling it needs a future policy revision.
		return fmt.Errorf("policy: audit_required cannot be false in P0")
	}
	if p.RetainDays < MinPolicyRetainDays || p.RetainDays > MaxPolicyRetainDays {
		return fmt.Errorf("policy: retain_days out of range")
	}
	return nil
}

// ValidatePolicyJSON decodes an admin-supplied policy JSON object strictly
// (unknown keys, duplicate keys and null values are rejected) and validates
// it. Missing fields keep the contract default; this helper is provided for
// later configuration wiring and does not enable the feature.
func ValidatePolicyJSON(raw []byte) (Policy, error) {
	root, err := parseStrictJSON(raw)
	if err != nil || root.kind != kindObject {
		return Policy{}, fmt.Errorf("policy: must be a JSON object")
	}
	for i := range root.obj {
		if root.obj[i].Value.kind == kindNull {
			return Policy{}, fmt.Errorf("policy: null value for %q is not allowed", root.obj[i].Key)
		}
	}
	out := DefaultPolicy()
	if err := decodeStrictObject(raw, &out); err != nil {
		return Policy{}, err
	}
	if out.AllowedOrigins == nil {
		return Policy{}, fmt.Errorf("policy: allowed_origins must not be null")
	}
	if err := ValidatePolicy(out); err != nil {
		return Policy{}, err
	}
	return out, nil
}

// validateOrigin checks the exact origin form: scheme http(s), host without
// userinfo/path/query/fragment, optional explicit port. Wildcards and
// malformed values are rejected. Origin matching is done elsewhere at HTTP
// level; this only bounds stored configuration.
func validateOrigin(origin string) error {
	if origin == "" || len(origin) > 255 {
		return fmt.Errorf("invalid origin")
	}
	if origin == "*" {
		return fmt.Errorf("wildcard origin is not allowed")
	}
	rest := origin
	if len(rest) >= 7 && rest[:7] == "http://" {
		rest = rest[7:]
	} else if len(rest) >= 8 && rest[:8] == "https://" {
		rest = rest[8:]
	} else {
		return fmt.Errorf("origin must use http or https")
	}
	if rest == "" {
		return fmt.Errorf("origin host missing")
	}
	for _, ch := range rest {
		if ch == '/' || ch == '?' || ch == '#' || ch == '@' || ch == ' ' || ch == '\t' {
			return fmt.Errorf("origin must not contain path, query, fragment or userinfo")
		}
	}
	return nil
}
