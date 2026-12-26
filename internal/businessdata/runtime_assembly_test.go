package businessdata

import (
	"context"
	"testing"
)

func TestRuntimeAssemblyDefaultOffHasZeroSideEffects(t *testing.T) {
	ctx := context.Background()
	// A broken/missing system AES key and a key-fetch function must never be
	// touched or rejected when the assembly is default-off: the disabled path
	// returns before any key, key func or DSN handling.
	t.Setenv("SYSTEM_AES_KEY", "bad")
	keyFuncCalls := 0
	keyFunc := func() []byte {
		keyFuncCalls++
		return testCredentialKey()
	}
	for _, tc := range []struct {
		name string
		cfg  RuntimeAssemblyConfig
	}{
		{"zero assembly", RuntimeAssemblyConfig{}},
		{"default assembly", RuntimeAssemblyConfig{Assembly: DefaultAssemblyConfig()}},
		{"business flag without personal switch", RuntimeAssemblyConfig{
			Assembly: AssemblyConfig{BusinessFamilyConfigured: true},
		}},
		{"personal switch without business family", RuntimeAssemblyConfig{
			Assembly: AssemblyConfig{PersonalMCPEnabled: true, KnowledgeFamilyConfigured: true},
		}},
		{"disabled ignores sqlite dsn", RuntimeAssemblyConfig{
			Assembly: DefaultAssemblyConfig(), PGDSN: "sqlite3:///tmp/x.db",
			SystemKeyFunc: keyFunc,
		}},
		{"disabled ignores postgres dsn", RuntimeAssemblyConfig{
			Assembly: DefaultAssemblyConfig(), PGDSN: "postgres://u:p@127.0.0.1:1/db",
			InstanceID: "instance-x", SourceID: "source-x", SystemKeyFunc: keyFunc,
		}},
		{"disabled with business family but personal switch off", RuntimeAssemblyConfig{
			Assembly: AssemblyConfig{BusinessFamilyConfigured: true},
			PGDSN:    "postgres://u:p@127.0.0.1:1/db", InstanceID: "instance-x",
			SourceID: "source-x", SystemKeyFunc: keyFunc,
		}},
	} {
		assembly, err := BuildRuntimeAssembly(ctx, tc.cfg)
		if err != nil {
			t.Fatalf("%s: BuildRuntimeAssembly err=%v want nil", tc.name, err)
		}
		if assembly == nil || assembly.Service == nil {
			t.Fatalf("%s: disabled assembly must still return a safe Service", tc.name)
		}
		if assembly.Enabled() {
			t.Fatalf("%s: disabled assembly must report Enabled=false", tc.name)
		}
		if assembly.Pools != nil || assembly.Control != nil || assembly.Configs != nil ||
			assembly.Resolver != nil || assembly.Secrets != nil || assembly.Catalog != nil ||
			assembly.Sessions != nil || assembly.Observer != nil || assembly.Executor != nil ||
			assembly.Metadata != nil {
			t.Fatalf("%s: default-off assembly must not build runtime components", tc.name)
		}
		if tools := assembly.Service.Tools(); len(tools) != 0 {
			t.Fatalf("%s: disabled service advertised tools: %v", tc.name, tools)
		}
		res, callErr := assembly.Service.Call(ctx, ServiceCallInput{
			OpaqueBearer: "opaque-unused",
			EntryPoint:   EntryPointExternal, ToolName: ToolQueryBusinessData,
		})
		if res != nil {
			t.Fatalf("%s: disabled call returned a result", tc.name)
		}
		// With the Personal total switch off the boundary reports
		// BUSINESS_DATA_DISABLED before any identity resolution. With the
		// Personal switch on but no identity provider wired, the call fails
		// closed as UNAUTHENTICATED (never reaches business execution).
		wantCall := CodeBusinessDataDisabled
		if tc.cfg.Assembly.PersonalMCPEnabled {
			wantCall = CodeUnauthenticated
		}
		if CodeOf(callErr) != wantCall {
			t.Fatalf("%s: disabled call err=%v want %v", tc.name, callErr, wantCall)
		}
		if err := assembly.Close(); err != nil {
			t.Fatalf("%s: Close on disabled assembly err=%v", tc.name, err)
		}
		if err := assembly.Close(); err != nil {
			t.Fatalf("%s: second Close must be idempotent, err=%v", tc.name, err)
		}
	}
	// A nil assembly and a nil receiver are safe to close.
	var nilAssembly *RuntimeAssembly
	if err := nilAssembly.Close(); err != nil {
		t.Fatalf("nil assembly Close err=%v", err)
	}
	if nilAssembly.Enabled() {
		t.Fatal("nil assembly must not report Enabled")
	}
	if keyFuncCalls != 0 {
		t.Fatalf("default-off assembly must never call SystemKeyFunc (calls=%d)", keyFuncCalls)
	}
}

func TestRuntimeAssemblyEnabledRejectsUnsupportedAndInvalidInput(t *testing.T) {
	ctx := context.Background()
	enabled := func() AssemblyConfig {
		return AssemblyConfig{PersonalMCPEnabled: true, BusinessFamilyConfigured: true, IdentityAvailable: true}
	}
	// Lite/SQLite/non-postgres DSN fails closed before any connection attempt.
	for _, dsn := range []string{"", "sqlite3:///tmp/x.db", "mysql://u:p@127.0.0.1/db", "host=127.0.0.1"} {
		_, err := BuildRuntimeAssembly(ctx, RuntimeAssemblyConfig{
			Assembly: enabled(), PGDSN: dsn, InstanceID: "instance-1",
			SourceID: "source-1", SystemKey: testCredentialKey(),
		})
		if CodeOf(err) != CodeBusinessDataUnsupported {
			t.Fatalf("dsn=%q err=%v want BUSINESS_DATA_UNSUPPORTED", dsn, err)
		}
	}
	// Missing/invalid AES key fails closed before opening pools.
	for _, key := range [][]byte{nil, make([]byte, 31), make([]byte, 32)} {
		_, err := BuildRuntimeAssembly(ctx, RuntimeAssemblyConfig{
			Assembly: enabled(), PGDSN: "postgres://u:p@127.0.0.1:1/db",
			InstanceID: "instance-1", SourceID: "source-1", SystemKey: key,
		})
		if CodeOf(err) != CodeSourceUnavailable {
			t.Fatalf("key len=%d err=%v want SOURCE_UNAVAILABLE", len(key), err)
		}
	}
	// No key and no SystemKeyFunc fails closed; an invalid SystemKeyFunc result
	// or a panicking func also fails closed.
	if _, err := BuildRuntimeAssembly(ctx, RuntimeAssemblyConfig{
		Assembly: enabled(), PGDSN: "postgres://u:p@127.0.0.1:1/db",
		InstanceID: "instance-1", SourceID: "source-1",
	}); CodeOf(err) != CodeSourceUnavailable {
		t.Fatalf("missing key func err=%v want SOURCE_UNAVAILABLE", err)
	}
	for _, tc := range []struct {
		name string
		fn   func() []byte
	}{
		{"short func key", func() []byte { return make([]byte, 16) }},
		{"all zero func key", func() []byte { return make([]byte, 32) }},
		{"nil func key", func() []byte { return nil }},
		{"panicking func", func() []byte { panic("synthetic panic") }},
	} {
		_, err := BuildRuntimeAssembly(ctx, RuntimeAssemblyConfig{
			Assembly: enabled(), PGDSN: "postgres://u:p@127.0.0.1:1/db",
			InstanceID: "instance-1", SourceID: "source-1", SystemKeyFunc: tc.fn,
		})
		if CodeOf(err) != CodeSourceUnavailable {
			t.Fatalf("%s: err=%v want SOURCE_UNAVAILABLE", tc.name, err)
		}
	}
	// Invalid instance/source/origins are rejected before any connection.
	for _, tc := range []struct {
		name string
		cfg  RuntimeAssemblyConfig
		want Code
	}{
		{"empty instance", RuntimeAssemblyConfig{
			Assembly: enabled(), PGDSN: "postgres://u:p@127.0.0.1:1/db",
			SourceID: "source-1", SystemKey: testCredentialKey(),
		}, CodeCoordinatorUnavailable},
		{"control char instance", RuntimeAssemblyConfig{
			Assembly: enabled(), PGDSN: "postgres://u:p@127.0.0.1:1/db",
			InstanceID: "inst\x00x", SourceID: "source-1", SystemKey: testCredentialKey(),
		}, CodeCoordinatorUnavailable},
		{"oversized instance", RuntimeAssemblyConfig{
			Assembly: enabled(), PGDSN: "postgres://u:p@127.0.0.1:1/db",
			InstanceID: string(make([]byte, 129)), SourceID: "source-1", SystemKey: testCredentialKey(),
		}, CodeCoordinatorUnavailable},
		{"control char source", RuntimeAssemblyConfig{
			Assembly: enabled(), PGDSN: "postgres://u:p@127.0.0.1:1/db",
			InstanceID: "instance-1", SourceID: "src\x00", SystemKey: testCredentialKey(),
		}, CodeInvalidArguments},
		{"wildcard origin", RuntimeAssemblyConfig{
			Assembly: AssemblyConfig{
				PersonalMCPEnabled: true, BusinessFamilyConfigured: true,
				AllowedOrigins: []string{"*"},
			},
			PGDSN: "postgres://u:p@127.0.0.1:1/db", InstanceID: "instance-1",
			SourceID: "source-1", SystemKey: testCredentialKey(),
		}, CodeInvalidArguments},
	} {
		_, err := BuildRuntimeAssembly(ctx, tc.cfg)
		if CodeOf(err) != tc.want {
			t.Fatalf("%s: err=%v want %v", tc.name, err, tc.want)
		}
	}
}
