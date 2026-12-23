package businessdata

import "testing"

func TestDefaultPolicyMatchesD0Contract(t *testing.T) {
	p := DefaultPolicy()
	if p.Enabled != false {
		t.Fatalf("enabled must default false")
	}
	if p.AllowedOrigins == nil || len(p.AllowedOrigins) != 0 {
		t.Fatalf("allowed_origins must default to non-nil empty slice")
	}
	if p.GlobalQPS != 3 || p.MaxConcurrentQueries != 3 || p.PerUserMaxConcurrentQueries != 1 {
		t.Fatalf("unexpected quota defaults: %+v", p)
	}
	if p.MaxResultBytes != 262144 || p.MaxRows != 1000 || p.QueryTimeoutSeconds != 5 {
		t.Fatalf("unexpected result defaults: %+v", p)
	}
	if p.MaxOpenConnections != 5 || p.MaxIdleConnections != 2 {
		t.Fatalf("unexpected pool defaults: %+v", p)
	}
	if p.AuditRequired != true || p.RetainDays != 90 || p.AllowIsolatedAccess != false {
		t.Fatalf("unexpected audit defaults: %+v", p)
	}
	if err := ValidatePolicy(p); err != nil {
		t.Fatalf("default policy must validate: %v", err)
	}
	// Fresh slice each call.
	p.AllowedOrigins = append(p.AllowedOrigins, "https://a.example")
	if len(DefaultPolicy().AllowedOrigins) != 0 {
		t.Fatalf("default origin slice must not be shared")
	}
}

func TestValidatePolicyBounds(t *testing.T) {
	valid := DefaultPolicy()
	cases := map[string]func(*Policy){
		"nil origins":                func(p *Policy) { p.AllowedOrigins = nil },
		"wildcard origin":            func(p *Policy) { p.AllowedOrigins = []string{"*"} },
		"origin path":                func(p *Policy) { p.AllowedOrigins = []string{"https://a.example/path"} },
		"origin userinfo":            func(p *Policy) { p.AllowedOrigins = []string{"https://u@a.example"} },
		"origin ftp":                 func(p *Policy) { p.AllowedOrigins = []string{"ftp://a.example"} },
		"qps zero":                   func(p *Policy) { p.GlobalQPS = 0 },
		"qps too high":               func(p *Policy) { p.GlobalQPS = 4 },
		"concurrency zero":           func(p *Policy) { p.MaxConcurrentQueries = 0 },
		"concurrency too high":       func(p *Policy) { p.MaxConcurrentQueries = 4 },
		"per user too high":          func(p *Policy) { p.PerUserMaxConcurrentQueries = 2 },
		"per user above global":      func(p *Policy) { p.MaxConcurrentQueries = 1; p.PerUserMaxConcurrentQueries = 2 },
		"result bytes too small":     func(p *Policy) { p.MaxResultBytes = 10 },
		"result bytes too large":     func(p *Policy) { p.MaxResultBytes = 262145 },
		"max rows zero":              func(p *Policy) { p.MaxRows = 0 },
		"max rows too large":         func(p *Policy) { p.MaxRows = 1001 },
		"timeout zero":               func(p *Policy) { p.QueryTimeoutSeconds = 0 },
		"timeout too large":          func(p *Policy) { p.QueryTimeoutSeconds = 6 },
		"open connections zero":      func(p *Policy) { p.MaxOpenConnections = 0 },
		"open connections too large": func(p *Policy) { p.MaxOpenConnections = 6 },
		"idle negative":              func(p *Policy) { p.MaxIdleConnections = -1 },
		"idle too large":             func(p *Policy) { p.MaxIdleConnections = 3 },
		"idle above open":            func(p *Policy) { p.MaxOpenConnections = 1; p.MaxIdleConnections = 2 },
		"audit disabled":             func(p *Policy) { p.AuditRequired = false },
		"retain days zero":           func(p *Policy) { p.RetainDays = 0 },
		"retain days too large":      func(p *Policy) { p.RetainDays = 91 },
	}
	for name, mutate := range cases {
		p := valid
		p.AllowedOrigins = append([]string(nil), valid.AllowedOrigins...)
		mutate(&p)
		if err := ValidatePolicy(p); err == nil {
			t.Errorf("%s: expected validation error", name)
		}
	}
}

func TestValidatePolicyAllowsReviewedTightening(t *testing.T) {
	p := DefaultPolicy()
	p.GlobalQPS = 1
	p.MaxConcurrentQueries = 1
	p.MaxResultBytes = 4096
	p.MaxRows = 10
	p.QueryTimeoutSeconds = 2
	p.MaxOpenConnections = 2
	p.MaxIdleConnections = 1
	p.RetainDays = 30
	p.AllowedOrigins = []string{"https://console.example", "http://localhost:8443"}
	if err := ValidatePolicy(p); err != nil {
		t.Fatalf("tightened policy should validate: %v", err)
	}
}

func TestValidatePolicyJSONStrict(t *testing.T) {
	good := []byte(`{"enabled":false,"allowed_origins":["https://a.example"],` +
		`"global_qps":2,"max_concurrent_queries":2,"per_user_max_concurrent_queries":1,` +
		`"max_result_bytes":131072,"max_rows":500,"query_timeout_seconds":3,` +
		`"max_open_connections":4,"max_idle_connections":1,"audit_required":true,` +
		`"retain_days":30,"allow_isolated_access":false}`)
	p, err := ValidatePolicyJSON(good)
	if err != nil {
		t.Fatalf("valid policy JSON rejected: %v", err)
	}
	if p.GlobalQPS != 2 || p.MaxRows != 500 || p.RetainDays != 30 {
		t.Fatalf("unexpected decoded policy: %+v", p)
	}

	bad := []string{
		`{"unknown":1}`,
		`{"global_qps":2,"global_qps":3}`,
		`{"allowed_origins":null}`,
		`{"max_rows":null}`,
		`{"audit_required":false}`,
		`{"global_qps":"3"}`,
		`{"global_qps":3.0}`,
		`{"allowed_origins":["*"]}`,
		`[]`,
		`{"allowed_origins":["https://ok.example"]} trailing`,
	}
	for _, raw := range bad {
		if _, err := ValidatePolicyJSON([]byte(raw)); err == nil {
			t.Errorf("invalid policy JSON accepted: %s", raw)
		}
	}
}
