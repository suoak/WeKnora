package businessdata

import (
	"context"
	"sync"
	"time"
)

// RuntimeAssemblyConfig is the trusted, server-owned input for building the
// default-off business-data runtime. PGDSN, InstanceID and the AES key are
// supplied only by trusted deployment configuration; nothing here reads
// client input, enables a source or creates a grant.
type RuntimeAssemblyConfig struct {
	// Assembly is the reviewed default-off assembly boundary configuration.
	Assembly AssemblyConfig
	// PGDSN is the PostgreSQL control-plane URL DSN. Lite/SQLite/non-postgres
	// values fail closed with BUSINESS_DATA_UNSUPPORTED when enabled.
	PGDSN string
	// InstanceID identifies this process for PG lease holder fencing.
	InstanceID string
	// SourceID is the server-approved logical source for metadata tools.
	// Empty keeps metadata tools fail-closed.
	SourceID string
	// SourceScope is a trusted deployment approval, never request input.
	// Nil keeps every runtime source/catalog unavailable, including PG rows
	// marked verified. No production scope is inferred from identifier syntax.
	SourceScope *TrustedSourceScope
	// Optional trusted deployment file plus independently approved file digest.
	// Empty keeps the runtime unbound; malformed or ambiguous input is refused.
	SourceScopeFile   string
	SourceScopeSHA256 string
	// SystemKey overrides the AES-256 key for trusted tests. When nil and the
	// assembly is enabled, SystemKeyFunc is consulted once. A non-nil invalid
	// key fails closed with SOURCE_UNAVAILABLE without consulting the func.
	SystemKey []byte
	// SystemKeyFunc supplies the system AES key when SystemKey is nil (for
	// example the application wiring passes a closure over its existing
	// system-key getter). It is never called for a default-off/disabled
	// assembly. A nil or panicking function fails closed with SOURCE_UNAVAILABLE.
	SystemKeyFunc func() []byte
	// Identity is the optional Personal identity provider. When nil the
	// service still fails closed on every authenticated call.
	Identity PersonalIdentityProvider
	// Alerts is the optional content-free fixed-code alert sink.
	Alerts AlertSink
	// Now overrides the clock for deterministic tests.
	Now NowFunc
}

// RuntimeAssembly owns the components built for one enabled business-data
// runtime instance. Every field is nil for a default-off/disabled assembly.
// Close is idempotent and releases the MySQL session provider and both
// dedicated PG pools.
type RuntimeAssembly struct {
	Service  *Service
	Pools    *PGPools
	Control  *PGBeginAdmission
	Configs  *PGSourceConfigs
	Resolver *AESGCMCredentialResolver
	Secrets  *PGSecretProvider
	Catalog  *PGSourceCatalog
	Sessions *MySQLSessionProvider
	Observer *MySQLTerminationObserver
	Executor *PGExecutor
	Metadata *MetadataExecutor

	closeOnce sync.Once
	closeErr  error
}

// Enabled reports whether the assembly built a full business family. A
// default-off assembly reports false.
func (r *RuntimeAssembly) Enabled() bool {
	return r != nil && r.Service != nil && r.Service.Enabled()
}

// BuildRuntimeAssembly constructs the default-off business-data runtime.
//
// Default-off contract: when the Personal total switch is off or the business
// family is not configured, it opens no PG/MySQL pool, starts no goroutine or
// timer, never reads or resolves the AES key, and returns a safe disabled
// Service whose calls fail closed.
//
// Enabled non-postgres DSNs (Lite/SQLite) fail closed with
// BUSINESS_DATA_UNSUPPORTED. A configured environment without a valid
// AES-256 key (SystemKey or SystemKeyFunc) fails closed with SOURCE_UNAVAILABLE.
func BuildRuntimeAssembly(ctx context.Context, cfg RuntimeAssemblyConfig) (*RuntimeAssembly, error) {
	return buildRuntimeAssembly(ctx, cfg, OpenPGPools)
}

func buildRuntimeAssembly(
	ctx context.Context, cfg RuntimeAssemblyConfig,
	openPools func(context.Context, string, NowFunc) (*PGPools, error),
) (*RuntimeAssembly, error) {
	if err := ValidateAssemblyConfig(cfg.Assembly); err != nil {
		return nil, err
	}
	if !cfg.Assembly.PersonalMCPEnabled || !cfg.Assembly.BusinessFamilyConfigured {
		return &RuntimeAssembly{
			Service: NewService(cfg.Assembly, ServiceDependencies{}),
		}, nil
	}
	if !isPostgresDSN(cfg.PGDSN) {
		return nil, codeError(CodeBusinessDataUnsupported)
	}
	if cfg.InstanceID == "" || len(cfg.InstanceID) > 128 || containsControl(cfg.InstanceID) {
		return nil, codeError(CodeCoordinatorUnavailable)
	}
	if cfg.SourceID != "" && (len(cfg.SourceID) > 128 || containsControl(cfg.SourceID)) {
		return nil, codeError(CodeInvalidArguments)
	}
	if cfg.SourceScopeFile != "" || cfg.SourceScopeSHA256 != "" {
		if cfg.SourceScope != nil {
			return nil, codeError(CodeSourceUnavailable)
		}
		scope, err := LoadTrustedSourceScopeFile(cfg.SourceScopeFile, cfg.SourceScopeSHA256)
		if err != nil {
			return nil, err
		}
		cfg.SourceScope = scope
	}
	// Phase one approves exactly nine mappings. Generic compiler/engine tests
	// may use smaller manifests; only the application deployment has this cap.
	if cfg.SourceScope != nil &&
		(len(cfg.SourceScope.tables) != 9 || cfg.SourceID != cfg.SourceScope.binding.SourceID) {
		return nil, codeError(CodeSourceUnavailable)
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	key := cfg.SystemKey
	if key == nil {
		if cfg.SystemKeyFunc == nil {
			return nil, codeError(CodeSourceUnavailable)
		}
		fetched, ok := safeFetchAES256Key(cfg.SystemKeyFunc)
		if !ok {
			return nil, codeError(CodeSourceUnavailable)
		}
		key = fetched
	}
	copiedKey, ok := copyAES256Key(key)
	if !ok {
		return nil, codeError(CodeSourceUnavailable)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	pools, err := openPools(ctx, cfg.PGDSN, now)
	if err != nil {
		return nil, err
	}
	pools.sourceBoundary = &sourceBoundary{scope: cfg.SourceScope}
	control, err := NewPGBeginAdmission(pools, cfg.InstanceID, nil, nil)
	if err != nil {
		_ = pools.Close()
		return nil, err
	}
	configs := NewPGSourceConfigs(control)
	resolver, err := NewAESGCMCredentialResolver(configs, copiedKey)
	if err != nil {
		_ = pools.Close()
		return nil, err
	}
	secrets := NewPGSecretProvider(configs, resolver)
	catalog := NewPGSourceCatalog(configs)
	sessions := NewMySQLSessionProvider(now)
	observer := &MySQLTerminationObserver{Provider: sessions, Secrets: secrets, Now: now}
	executor := &PGExecutor{
		Control: control, Observer: observer, Sources: configs, Secrets: secrets,
		Sessions: sessions, Alerts: cfg.Alerts, Now: now,
	}
	metadata := &MetadataExecutor{Control: control, Now: now}
	svc := NewService(cfg.Assembly, ServiceDependencies{
		Control: control, Executor: executor, Identity: cfg.Identity,
		Metadata: metadata, SourceID: cfg.SourceID,
		Authority: &PGPersonalAuthority{Configs: configs},
	})
	return &RuntimeAssembly{
		Service: svc, Pools: pools, Control: control, Configs: configs,
		Resolver: resolver, Secrets: secrets, Catalog: catalog,
		Sessions: sessions, Observer: observer, Executor: executor, Metadata: metadata,
	}, nil
}

// Close releases the assembled runtime resources. It is nil-safe and
// idempotent; the first close error is returned on later calls as well.
func (r *RuntimeAssembly) Close() error {
	if r == nil {
		return nil
	}
	r.closeOnce.Do(func() {
		if r.Sessions != nil {
			if err := r.Sessions.Close(); err != nil && r.closeErr == nil {
				r.closeErr = err
			}
		}
		if r.Pools != nil {
			if err := r.Pools.Close(); err != nil && r.closeErr == nil {
				r.closeErr = err
			}
		}
	})
	return r.closeErr
}
