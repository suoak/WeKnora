//go:build portal_final_auth_operator && linux

package router

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Tencent/WeKnora/internal/application/repository"
	pgretrieve "github.com/Tencent/WeKnora/internal/application/repository/retriever/postgres"
	"github.com/Tencent/WeKnora/internal/application/service"
	filesvc "github.com/Tencent/WeKnora/internal/application/service/file"
	"github.com/Tencent/WeKnora/internal/application/service/retriever"
	"github.com/Tencent/WeKnora/internal/config"
	applog "github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/mcpserver"
	"github.com/Tencent/WeKnora/internal/models/embedding"
	"github.com/Tencent/WeKnora/internal/models/utils/ollama"
	"github.com/Tencent/WeKnora/internal/perftrace"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/gin-gonic/gin"
	"github.com/go-viper/mapstructure/v2"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/panjf2000/ants/v2"
	"github.com/spf13/viper"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlog "gorm.io/gorm/logger"
)

// Enables the real HTTP usage envelope/writer without durable spool or delivery.
// Reports are ignored; no identities, IDs, arguments or content are retained.
type listKBFinalAuthMemoryUsage struct{ begins, records atomic.Int64 }

func (s *listKBFinalAuthMemoryUsage) Begin(context.Context, types.MCPUsageReport) error {
	s.begins.Add(1)
	return nil
}

func (s *listKBFinalAuthMemoryUsage) Record(context.Context, types.MCPUsageReport) error {
	s.records.Add(1)
	return nil
}

func listKBFinalAuthViper() *viper.Viper {
	v := viper.New()
	v.SetConfigType("yaml")
	v.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
	v.AutomaticEnv()
	// Match normal config.registerPersonalMCPRanking and the old harness.
	v.SetDefault("personal_mcp.compatible_global_ranks", false)
	v.SetDefault("personal_mcp.technical_api_routes", false)
	return v
}

func listKBFinalAuthFlagsMatch(cfg *config.Config, env map[string]string) bool {
	if cfg == nil || cfg.PersonalMCP == nil {
		return false
	}
	ranks, rankErr := strconv.ParseBool(env["PERSONAL_MCP_COMPATIBLE_GLOBAL_RANKS"])
	routes, routeErr := strconv.ParseBool(env["PERSONAL_MCP_TECHNICAL_API_ROUTES"])
	return rankErr == nil && routeErr == nil && ranks == cfg.PersonalMCP.CompatibleGlobalRanks &&
		routes == cfg.PersonalMCP.TechnicalAPIRoutes
}

func TestListKBFinalAuthFlagsRegisterOldMountedConfig(t *testing.T) {
	t.Setenv("PERSONAL_MCP_COMPATIBLE_GLOBAL_RANKS", "true")
	t.Setenv("PERSONAL_MCP_TECHNICAL_API_ROUTES", "true")
	v := listKBFinalAuthViper()
	if err := v.ReadConfig(strings.NewReader("personal_mcp:\n  enabled: true\n")); err != nil {
		t.Fatal(err)
	}
	var cfg config.Config
	if err := v.Unmarshal(&cfg, func(dc *mapstructure.DecoderConfig) { dc.TagName = "yaml" }); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{
		"PERSONAL_MCP_COMPATIBLE_GLOBAL_RANKS": "true",
		"PERSONAL_MCP_TECHNICAL_API_ROUTES":    "true",
	}
	if !listKBFinalAuthFlagsMatch(&cfg, env) {
		t.Fatal("environment overrides missing mounted keys must decode exactly as production")
	}
	env["PERSONAL_MCP_TECHNICAL_API_ROUTES"] = "false"
	if listKBFinalAuthFlagsMatch(&cfg, env) {
		t.Fatal("an environment/decoded configuration mismatch must reject the comparison")
	}
	delete(env, "PERSONAL_MCP_TECHNICAL_API_ROUTES")
	if listKBFinalAuthFlagsMatch(&cfg, env) {
		t.Fatal("missing attested environment flags must reject the comparison")
	}
}

type listKBFinalAuthPoolWindow struct {
	Before, After sql.DBStats
	MaxSampleOpen int
	WaitCount     int64
	WaitNanos     int64
}

// Each preflight/request window owns its sampler and includes its final sample.
// Sampling does not prove the true instantaneous maximum between samples.
func listKBFinalAuthPoolSampler(db *sql.DB) func() listKBFinalAuthPoolWindow {
	before := db.Stats()
	done, finished := make(chan struct{}), make(chan int, 1)
	go func() {
		maximum := before.OpenConnections
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				maximum = max(maximum, db.Stats().OpenConnections)
			case <-done:
				finished <- maximum
				return
			}
		}
	}()
	return func() listKBFinalAuthPoolWindow {
		close(done)
		after, maximum := db.Stats(), <-finished
		return listKBFinalAuthPoolWindow{
			Before: before, After: after,
			MaxSampleOpen: max(maximum, after.OpenConnections),
			WaitCount:     after.WaitCount - before.WaitCount,
			WaitNanos:     int64(after.WaitDuration - before.WaitDuration),
		}
	}
}

// Match main de5c031724e0b8679d28dd0af5993a30e8b2e900 PostgreSQL pool setup.
// Invalid/empty values preserve database/sql's unlimited default; no pilot-only cap.
func listKBFinalAuthApplyPool(db *sql.DB, raw string) string {
	db.SetMaxIdleConns(10)
	db.SetConnMaxLifetime(10 * time.Minute)
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "unset_unlimited"
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		return "invalid_ignored_unlimited"
	}
	db.SetMaxOpenConns(n)
	return "configured"
}

func TestListKBFinalAuthPoolMatchesMain(t *testing.T) {
	for _, tc := range []struct {
		raw    string
		want   int
		policy string
	}{
		{"", 0, "unset_unlimited"},
		{" 0 ", 0, "configured"},
		{"3", 3, "configured"},
		{"-1", 0, "invalid_ignored_unlimited"},
		{"bad", 0, "invalid_ignored_unlimited"},
		{"999999999999999999999999999999", 0, "invalid_ignored_unlimited"},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				mock.ExpectClose()
				if err := db.Close(); err != nil {
					t.Error("synthetic pool close failed")
				}
			}()
			policy := listKBFinalAuthApplyPool(db, tc.raw)
			if db.Stats().MaxOpenConnections != tc.want || policy != tc.policy {
				t.Fatalf("unexpected pool configuration: %s %+v", policy, db.Stats())
			}
		})
	}
}

func TestListKBFinalAuthPoolWindowMeasuresActualWait(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		mock.ExpectClose()
		if err := db.Close(); err != nil {
			t.Error("synthetic pool close failed")
		}
	}()
	db.SetMaxOpenConns(1)
	first, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := first.Close(); err != nil {
			t.Error("synthetic connection close failed")
		}
	}()
	finish := listKBFinalAuthPoolSampler(db)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := db.Conn(ctx); err == nil {
		t.Fatal("a second connection must wait for the occupied pool slot")
	}
	window := finish()
	if window.WaitCount != 1 || window.WaitNanos <= 0 || window.MaxSampleOpen != 1 ||
		window.Before.InUse != 1 || window.After.InUse != 1 || window.After.MaxOpenConnections != 1 {
		t.Fatalf("actual pool wait was not recorded: %+v", window)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Deliberate single-tool diagnostic; no list/Resolve/initialize preflight.
// Default execution skips before reading stdin or constructing dependencies.
func TestControlledListKBFinalAuthOperator(t *testing.T) {
	if os.Getenv("CONTROLLED_LISTKB_FINAL_AUTH_OPERATOR") != "1" {
		t.Skip("requires deliberate operator execution and protected stdin")
	}
	input, decodeErr := listKBFinalAuthDecode(os.Stdin)
	if decodeErr != nil || os.Getuid() != 1000 || os.Getgid() != 1000 {
		t.Fatal("protected exact input and UID/GID1000 required")
	}
	originalLogOutput := applog.GetLogger(context.Background()).Logger.Out
	applog.SetOutput(io.Discard)
	t.Cleanup(func() { applog.SetOutput(originalLogOutput) })
	dsn, err := url.Parse(input.DSN)
	if err != nil {
		t.Fatal("invalid protected database connection")
	}
	verifiedTLS := dsn.Query().Get("sslmode") == "verify-full" && dsn.Query().Get("sslrootcert") != ""
	privateNetwork := os.Getenv("CONTROLLED_PRIVATE_APPLICATION_NETWORK") == "1" &&
		dsn.Hostname() == "postgres" && dsn.Port() == "5432" && dsn.Query().Get("sslmode") == "disable"
	if (!verifiedTLS && !privateNetwork) || dsn.Query().Get("default_transaction_read_only") != "on" {
		t.Fatal("verified or attested private transport and database default read-only required")
	}
	for name, value := range input.Env {
		if name == "SYSTEM_AES_KEY" || name == "RETRIEVE_DRIVER" || name == "WEKNORA_MODEL_MAX_CONCURRENCY" ||
			name == "WEKNORA_VERIFY_SSL" || name == "STORAGE_TYPE" || name == "LOCAL_STORAGE_BASE_DIR" ||
			name == "APP_EXTERNAL_URL" || name == "OLLAMA_BASE_URL" || name == "OLLAMA_OPTIONAL" ||
			strings.HasPrefix(name, "PERSONAL_MCP_") || strings.HasPrefix(name, "FEISHU_") ||
			strings.HasPrefix(name, "KNOWHUB_") || strings.HasPrefix(name, "SOURCEID_") ||
			strings.HasPrefix(name, "MODEL_") {
			t.Setenv(name, value)
		}
	}
	if os.Getenv("STORAGE_TYPE") != "local" || os.Getenv("LOCAL_STORAGE_BASE_DIR") != "/data/files" ||
		os.Getenv("FEISHU_PERSONAL_STAGING_DIR") != "/data/feishu-personal-private" {
		t.Fatal("this pilot requires the verified local-provider bindings and existing read-only mounts")
	}
	for _, root := range []string{"/data/files", "/data/feishu-personal-private"} {
		var stat unix.Statfs_t
		if unix.Statfs(root, &stat) != nil || stat.Flags&unix.ST_RDONLY == 0 {
			t.Fatal("both existing source mounts must be read-only")
		}
	}
	v := listKBFinalAuthViper()
	yaml := os.Expand(input.YAML, func(name string) string {
		if value, ok := input.Env[name]; ok {
			return value
		}
		return "${" + name + "}"
	})
	var cfg config.Config
	if v.ReadConfig(strings.NewReader(yaml)) != nil ||
		v.Unmarshal(&cfg, func(dc *mapstructure.DecoderConfig) { dc.TagName = "yaml" }) != nil ||
		cfg.PersonalMCP == nil || !cfg.PersonalMCP.Enabled || !cfg.PersonalMCP.CompatibleGlobalRanks ||
		cfg.PersonalMCP.PolicyReference == "" {
		t.Fatal("exact approved enabled ranking configuration required")
	}
	if !listKBFinalAuthFlagsMatch(&cfg, input.Env) {
		t.Fatal("decoded ranking and technical-route flags differ from the actual attested environment")
	}
	driverCounts := &controlledDriverSQLCounts{stackMode: "none"}
	connectionConfig, err := pgx.ParseConfig(input.DSN)
	if err != nil {
		t.Fatal("database configuration unavailable")
	}
	connectionConfig.Tracer = driverCounts
	conn := sql.OpenDB(controlledSQLConnector{Connector: stdlib.GetConnector(*connectionConfig), counts: driverCounts})
	t.Cleanup(func() { _ = conn.Close() })
	// Require an explicit attested value (empty means unset/empty in APP).
	if _, ok := input.Env["DB_MAX_OPEN_CONNS"]; !ok {
		t.Fatal("attested APP DB_MAX_OPEN_CONNS required; encode unset as explicit empty")
	}
	if input.Env["DB_MAX_OPEN_CONNS"] != "32" {
		t.Fatal("this paired pilot requires the attested normal APP pool value 32")
	}
	poolPolicy := listKBFinalAuthApplyPool(conn, input.Env["DB_MAX_OPEN_CONNS"])
	_, poolEnvPresent := input.Env["DB_MAX_OPEN_CONNS"]
	// Silent does not evaluate GORM's SQL interpolation closure. Driver counting
	// retains fixed categories without the additional per-SQL Explain observer.
	db, err := gorm.Open(postgres.New(postgres.Config{Conn: conn}), &gorm.Config{
		Logger: gormlog.Default.LogMode(gormlog.Silent),
	})
	if err != nil {
		t.Fatal("database unavailable")
	}
	db = types.EnablePrivateKBGuards(types.EnableLegacyReadGuards(db))
	setupPool := listKBFinalAuthPoolSampler(conn)
	var stores int64
	if db.Table("knowledge_bases").Where("id IN ? AND vector_store_id IS NOT NULL AND vector_store_id<>''",
		input.ExpectedKBs).Count(&stores).Error != nil || stores != 0 {
		t.Fatal("concrete stores require the real StoreRegistry loader; never substitute PostgreSQL")
	}
	tenantsRepo := repository.NewTenantRepository(db)
	tenants := service.NewTenantService(tenantsRepo, repository.NewStorageBackendRepository(db))
	usersRepo := repository.NewUserRepository(db)
	members := service.NewTenantMemberService(repository.NewTenantMemberRepository(db), nil, usersRepo, nil)
	users := service.NewUserService(&cfg, usersRepo, nil, tenants, members, nil)
	keys := repository.NewTenantAPIKeyRepository(db)
	kbs, knowledge, chunks := repository.NewKnowledgeBaseRepository(db),
		repository.NewKnowledgeRepository(db), repository.NewChunkRepository(db)
	agentsRepo, organizations := repository.NewCustomAgentRepository(db), repository.NewOrganizationRepository(db)
	shares := service.NewKBShareService(repository.NewKBShareRepository(db), organizations, kbs, knowledge, chunks, nil)
	agents := service.NewAgentShareService(repository.NewAgentShareRepository(db),
		repository.NewTenantDisabledSharedAgentRepository(db), organizations, agentsRepo, usersRepo,
		repository.NewWebSearchProviderRepository(db), kbs)
	pool, err := ants.NewPool(1)
	if err != nil {
		t.Fatal("embedding worker unavailable")
	}
	defer pool.Release()
	ollamaService, err := ollama.GetOllamaService()
	if err != nil {
		t.Fatal("model provider initialization unavailable")
	}
	models := service.NewModelService(repository.NewModelRepository(db), kbs, agentsRepo, ollamaService,
		embedding.NewBatchEmbedder(pool), tenants)
	service.AttachModelUsageAnalytics(
		models,
		service.NewUsageAnalyticsService(repository.NewUsageAnalyticsRepository(db)),
	)
	registry := retriever.NewRetrieveEngineRegistry(nil, nil)
	if registry.Register(retriever.NewKVHybridRetrieveEngine(
		pgretrieve.NewPostgresRetrieveEngineRepository(db), types.PostgresRetrieverEngineType)) != nil {
		t.Fatal("retrieval engine unavailable")
	}
	portal := service.NewPortalPersonalKnowledge(&cfg, db, members, keys, kbs, tenantsRepo,
		knowledge, chunks, models, registry,
		retriever.NewVectorStoreRepoOwnership(repository.NewVectorStoreRepository(db)), shares, agents)
	if portal == nil {
		t.Fatal("normal Portal constructor rejected the approved configuration")
	}
	defer func() { _ = portal.ClosePortalCandidateWork() }()
	if service.BindReadOnlyPublishedSnapshotReads(context.Background(), portal, db, models, shares,
		filesvc.NewLocalFileService("/data/files", os.Getenv("APP_EXTERNAL_URL")),
		"/data/feishu-personal-private") != nil {
		t.Fatal("persisted publication source binding unavailable")
	}

	var capturedFailure *perftrace.FailureDetail
	engine := gin.New()
	engine.ContextWithFallback = true
	engine.Use(legacyReadScopeMiddleware(tenants))
	engine.Use(func(c *gin.Context) {
		c.Next()
		if failure, ok := perftrace.FailureFromContext(c.Request.Context()); ok {
			capturedFailure = &failure
		}
	})
	personal := mcpserver.NewConfiguredPersonalServer(&cfg, portal)
	memoryUsage := &listKBFinalAuthMemoryUsage{}
	personal.SetUsageRecorder(memoryUsage)
	RegisterPersonalMCPRoutes(engine, personal, tenants, users, members, service.NewTenantAPIKeyService(keys), &cfg)
	setupWindow := setupPool()
	if !driverCounts.reset() {
		t.Fatal("setup driver work not drained")
	}
	actualPool := listKBFinalAuthPoolSampler(conn)
	usageBeforeBegins, usageBeforeRecords := memoryUsage.begins.Load(), memoryUsage.records.Load()
	request := listKBFinalAuthRequest(context.Background(), input.Key)
	started := time.Now()
	status, response, sink := listKBFinalAuthDispatch(engine, request)
	duration := time.Since(started)
	candidateClosed := portal.ClosePortalCandidateWork() == nil
	workersDrained := pool.ReleaseTimeout(3*time.Second) == nil
	drain, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	driverDrained := driverCounts.waitForDrain(drain)
	cancel()
	databaseClosed := false
	if driverDrained && workersDrained && candidateClosed {
		databaseClosed = conn.Close() == nil
	}
	actual, driver := actualPool(), driverCounts.snapshot()
	driver.Statements = nil
	driver.Outstanding = nil
	drained := candidateClosed && workersDrained && databaseClosed && driverDrained && driver.InFlight == 0 && actual.After.InUse == 0
	observerState, safeCounters := listKBFinalAuthObserver(sink.Snapshot())
	summary := listKBFinalAuthSummarize(status, response, input.ExpectedKBs)
	digest := sha256.Sum256(response)
	result, err := json.Marshal(map[string]any{
		"tool": "list_knowledge_bases", "requested_scope": "FULL_NO_SELECTORS", "expected_count": 71,
		"serving_runtime_sha": input.RuntimeSHA, "compiled_base_sha": listKBFinalAuthBase,
		"http_status": status, "rpc_parsed": summary.Parsed, "rpc_error": summary.RPCError,
		"tool_result_received": summary.ToolResultReceived, "tool_error": summary.ToolError,
		"actual_scope_equality": summary.ActualScopeEquality, "actual_count_known": summary.ActualCountKnown, "actual_count": summary.ActualCount,
		"observer_state": observerState, "diagnostic_fixed_counters": safeCounters,
		"handler_returned": true, "capture_status": listKBFinalAuthCaptureStatus(summary, observerState, drained),
		"rpc_response_sha256": fmt.Sprintf("%x", digest), "duration_ms": float64(duration.Microseconds()) / 1000,
		"candidate_closed": candidateClosed, "owned_workers_drained": workersDrained, "database_closed": databaseClosed,
		"driver_drained": driverDrained, "operator_drain_valid": drained, "parent_must_confirm_process_termination": true,
		"gin_context_fallback": true, "uid": os.Getuid(), "gid": os.Getgid(), "isolated": false,
		"compatible_global_ranks": cfg.PersonalMCP.CompatibleGlobalRanks, "technical_api_routes": cfg.PersonalMCP.TechnicalAPIRoutes,
		"publication_reader_bound": true, "database_read_only": true, "source_mounts_read_only": true,
		"setup_pool": setupWindow, "actual_request_and_drain_pool": actual, "sample_period_ms": 10, "pgx_driver": driver,
		"pool_configuration": map[string]any{
			"source": "attested_normal_APP", "attested_value_present": poolEnvPresent,
			"policy": poolPolicy, "max_open_measured": actual.After.MaxOpenConnections, "max_idle_requested": 10, "conn_max_lifetime_applied_ns": int64(10 * time.Minute),
		},
		"failure": capturedFailure, "usage_envelope": "memory-only; real HTTP wrapper; durable spool/delivery omitted",
		"usage_begin_calls": memoryUsage.begins.Load() - usageBeforeBegins, "usage_final_calls": memoryUsage.records.Load() - usageBeforeRecords,
		"single_tool_call": true, "list_or_resolve_preflight_calls": 0, "protocol_initialize_sent": false,
		"prior_scope_receipt_context_only": true, "scope_narrowed": false,
		"scalar_transport": false, "set_proof": false, "parallelism_override": false,
		"metric_limits": "diagnostic process only; no TCP/TLS/nginx/background graph; inclusive driver timings are not CPU/exclusive latency; expected71 is not observed scope on failure",
	})
	if err != nil {
		t.Fatal("safe diagnostic row unavailable")
	}
	fmt.Println("CONTROLLED_LISTKB_FINAL_AUTH_OPERATOR_ROW:" + string(result))
	if !drained {
		t.Fatal("diagnostic owned work did not drain")
	}
	// Original tool error/UNKNOWN is retained as diagnostic evidence, not a
	// synthetic benchmark pass. Parent requires a tool result before own hold release.
}
