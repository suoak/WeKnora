//go:build portal_document_index_probe

package router

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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

const controlledGateReplayBase = "7ec46cacf22c814eecbfd478c0b6c09fbda045ef"

type controlledReadPathInput struct {
	DSN, Key, YAML, RuntimeSHA, BaselineSHA string
	Isolated                                *bool
	Env                                     map[string]string
	ExpectedKBs                             []string
	Case                                    struct {
		ID, Tool  string
		Arguments map[string]any
	}
}

// Enables the real HTTP usage envelope/writer without durable spool or delivery.
// Reports are ignored; no identities, IDs, arguments or content are retained.
type gateReplayMemoryUsage struct{ begins, records atomic.Int64 }

func (s *gateReplayMemoryUsage) Begin(context.Context, types.MCPUsageReport) error {
	s.begins.Add(1)
	return nil
}

func (s *gateReplayMemoryUsage) Record(context.Context, types.MCPUsageReport) error {
	s.records.Add(1)
	return nil
}

func controlledReadPathViper() *viper.Viper {
	v := viper.New()
	v.SetConfigType("yaml")
	v.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
	v.AutomaticEnv()
	// Match normal config.registerPersonalMCPRanking and the old harness.
	v.SetDefault("personal_mcp.compatible_global_ranks", false)
	v.SetDefault("personal_mcp.technical_api_routes", false)
	return v
}

func controlledReadPathFlagsMatch(cfg *config.Config, env map[string]string) bool {
	if cfg == nil || cfg.PersonalMCP == nil {
		return false
	}
	ranks, rankErr := strconv.ParseBool(env["PERSONAL_MCP_COMPATIBLE_GLOBAL_RANKS"])
	routes, routeErr := strconv.ParseBool(env["PERSONAL_MCP_TECHNICAL_API_ROUTES"])
	return rankErr == nil && routeErr == nil && ranks == cfg.PersonalMCP.CompatibleGlobalRanks &&
		routes == cfg.PersonalMCP.TechnicalAPIRoutes
}

func TestControlledReadPathFlagsRegisterOldMountedConfig(t *testing.T) {
	t.Setenv("PERSONAL_MCP_COMPATIBLE_GLOBAL_RANKS", "true")
	t.Setenv("PERSONAL_MCP_TECHNICAL_API_ROUTES", "true")
	v := controlledReadPathViper()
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
	if !controlledReadPathFlagsMatch(&cfg, env) {
		t.Fatal("environment overrides missing mounted keys must decode exactly as production")
	}
	env["PERSONAL_MCP_TECHNICAL_API_ROUTES"] = "false"
	if controlledReadPathFlagsMatch(&cfg, env) {
		t.Fatal("an environment/decoded configuration mismatch must reject the comparison")
	}
	delete(env, "PERSONAL_MCP_TECHNICAL_API_ROUTES")
	if controlledReadPathFlagsMatch(&cfg, env) {
		t.Fatal("missing attested environment flags must reject the comparison")
	}
}

type controlledPoolWindow struct {
	Before, After sql.DBStats
	MaxSampleOpen int
	WaitCount     int64
	WaitNanos     int64
}

// Each preflight/request window owns its sampler and includes its final sample.
// Sampling does not prove the true instantaneous maximum between samples.
func controlledPoolSampler(db *sql.DB) func() controlledPoolWindow {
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
	return func() controlledPoolWindow {
		close(done)
		after, maximum := db.Stats(), <-finished
		return controlledPoolWindow{
			Before: before, After: after,
			MaxSampleOpen: max(maximum, after.OpenConnections),
			WaitCount:     after.WaitCount - before.WaitCount,
			WaitNanos:     int64(after.WaitDuration - before.WaitDuration),
		}
	}
}

// Match main 7ec46cacf22c814eecbfd478c0b6c09fbda045ef PostgreSQL pool setup.
// Invalid/empty values preserve database/sql's unlimited default; no pilot-only cap.
func controlledReadPathApplyPool(db *sql.DB, raw string) string {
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

func TestControlledReadPathPoolMatchesMain(t *testing.T) {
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
			policy := controlledReadPathApplyPool(db, tc.raw)
			if db.Stats().MaxOpenConnections != tc.want || policy != tc.policy {
				t.Fatalf("unexpected pool configuration: %s %+v", policy, db.Stats())
			}
		})
	}
}

func TestControlledReadPathPoolWindowMeasuresActualWait(t *testing.T) {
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
	finish := controlledPoolSampler(db)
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

// Operator-only independent read-path comparison. The frozen ranking test is
// unchanged. One retained grep/read call on exact main7ec and the complete
// authenticated 71-KB scope are required per process. Normal CI always skips.
func TestControlledPortalDocumentIndexProbe(t *testing.T) {
	if os.Getenv("CONTROLLED_PORTAL_DOCUMENT_INDEX_PROBE") != "1" {
		t.Skip("requires deliberate operator execution and protected stdin")
	}
	var input controlledReadPathInput
	if json.NewDecoder(io.LimitReader(os.Stdin, 4<<20)).Decode(&input) != nil ||
		!regexp.MustCompile(`^F[0-9]{3}$`).MatchString(input.Case.ID) || len(input.ExpectedKBs) != 71 ||
		!regexp.MustCompile(`^[0-9a-f]{40}$`).
			MatchString(input.RuntimeSHA) ||
		input.BaselineSHA != controlledGateReplayBase ||
		input.Isolated == nil || input.Case.Tool != "read_document" ||
		len(input.Case.Arguments) == 0 || os.Getuid() != 1000 || os.Getgid() != 1000 {
		t.Fatal("one original case, complete scope, exact source and UID/GID 1000 required")
	}
	if mcpserver.DocumentIndexProbeCompiledBase() != controlledGateReplayBase {
		t.Fatal("exact main7ec document-index overlay required")
	}
	if pgretrieve.DocumentIndexProbeProjectionLimit() != 83886 {
		t.Fatal("exact candidate projection payload ceiling overlay required")
	}
	if query, ok := input.Case.Arguments["query"].(string); !ok || query == "" {
		t.Fatal("the retained nonempty query branch is required")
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
	v := controlledReadPathViper()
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
	if !controlledReadPathFlagsMatch(&cfg, input.Env) {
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
	poolPolicy := controlledReadPathApplyPool(conn, input.Env["DB_MAX_OPEN_CONNS"])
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
	preflightPool := controlledPoolSampler(conn)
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

	gateWindow := false
	var capturedFailure *perftrace.FailureDetail
	engine := gin.New()
	engine.ContextWithFallback = true
	engine.Use(legacyReadScopeMiddleware(tenants))
	engine.Use(func(c *gin.Context) {
		c.Next()
		capturedFailure = nil
		if failure, ok := perftrace.FailureFromContext(c.Request.Context()); ok {
			capturedFailure = &failure
		}
	})
	personal := mcpserver.NewConfiguredPersonalServer(&cfg, portal)
	memoryUsage := &gateReplayMemoryUsage{}
	personal.SetUsageRecorder(memoryUsage)
	RegisterPersonalMCPRoutes(engine, personal,
		tenants, users, members, service.NewTenantAPIKeyService(keys), &cfg)
	rpcPath := "/api/v1/mcp/personal"
	if *input.Isolated {
		rpcPath = "/internal/mcp/isolated/personal"
	}
	rpc := func(key, method string, params any) (int, json.RawMessage) {
		raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
		req := httptest.NewRequest(http.MethodPost, rpcPath, bytes.NewReader(raw))
		if gateWindow {
			req = req.WithContext(mcpserver.WithDocumentIndexProbe(req.Context()))
		}
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		reply := httptest.NewRecorder()
		engine.ServeHTTP(reply, req)
		return reply.Code, append(json.RawMessage(nil), reply.Body.Bytes()...)
	}
	if status, _ := rpc("", "initialize", nil); status != http.StatusUnauthorized {
		t.Fatal("unauthenticated request accepted")
	}
	if status, _ := rpc(input.Key, "initialize", map[string]any{
		"protocolVersion": "2024-11-05",
		"capabilities":    map[string]any{}, "clientInfo": map[string]any{"name": "read-path-ab", "version": "1"},
	}); status != http.StatusOK {
		t.Fatal("initialization failed")
	}
	status, body := rpc(
		input.Key,
		"tools/call",
		map[string]any{"name": "list_knowledge_bases", "arguments": map[string]any{}},
	)
	var directory struct {
		Result struct {
			Content []struct{ Text string }
			IsError bool
		}
	}
	var rows []struct{ ID string }
	if status != http.StatusOK || json.Unmarshal(body, &directory) != nil || directory.Result.IsError ||
		len(directory.Result.Content) != 1 || json.Unmarshal([]byte(directory.Result.Content[0].Text), &rows) != nil {
		t.Fatal("complete scope preflight failed")
	}
	ids := make([]string, len(rows))
	for i, row := range rows {
		ids[i] = row.ID
	}
	slices.Sort(ids)
	slices.Sort(input.ExpectedKBs)
	if !slices.Equal(ids, input.ExpectedKBs) {
		t.Fatal("authenticated scope differs")
	}
	preflight := preflightPool()
	if !driverCounts.reset() {
		t.Fatal("preflight driver work not drained")
	}
	actualPool := controlledPoolSampler(conn)
	gateWindow = true
	usageBeforeBegins, usageBeforeRecords := memoryUsage.begins.Load(), memoryUsage.records.Load()
	started := time.Now()
	status, response := rpc(input.Key, "tools/call", map[string]any{
		"name": input.Case.Tool, "arguments": input.Case.Arguments,
	})
	duration := time.Since(started)
	if portal.ClosePortalCandidateWork() != nil {
		t.Fatal("candidate shutdown failed")
	}
	drain, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	drained := driverCounts.waitForDrain(drain)
	cancel()
	actual, driver := actualPool(), driverCounts.snapshot()
	// Never print original response text, object IDs, arguments, SQL or errors.
	var envelope struct {
		Error  json.RawMessage
		Result struct {
			IsError bool
			Content []struct{ Text string }
		}
	}
	parsed := json.Unmarshal(response, &envelope) == nil
	safeStatus := "unknown"
	returned := 0
	candidateCoverage := "unknown"
	totalKnown := false
	candidateCount, literalMatches, totalLowerBound := 0, 0, 0
	if parsed && len(envelope.Result.Content) == 1 {
		var body struct {
			Status            string
			Results           []json.RawMessage
			Chunks            []json.RawMessage
			CandidateCoverage string `json:"candidate_coverage"`
			TotalKnown        bool   `json:"total_known"`
			Candidates        int    `json:"candidates"`
			LiteralMatches    int    `json:"literal_matches"`
			TotalLowerBound   int    `json:"total_lower_bound"`
		}
		if json.Unmarshal([]byte(envelope.Result.Content[0].Text), &body) == nil {
			switch body.Status {
			case "complete", "partial", "failed", "no_scope", "no_searchable_index":
				safeStatus = body.Status
			}
			returned = len(body.Results) + len(body.Chunks)
			if body.CandidateCoverage == "unknown" {
				candidateCoverage = body.CandidateCoverage
			}
			totalKnown = body.TotalKnown
			candidateCount, literalMatches, totalLowerBound = body.Candidates, body.LiteralMatches, body.TotalLowerBound
		}
	}
	// Statement text/arguments are never retained; omit shape/outstanding details too.
	driver.Statements = nil
	driver.Outstanding = nil
	digest := sha256.Sum256(response)
	result, err := json.Marshal(map[string]any{
		"retained_case": input.Case.ID, "tool": input.Case.Tool, "serving_runtime_sha": input.RuntimeSHA,
		"compiled_base_sha": controlledGateReplayBase, "http": status, "rpc_parsed": parsed,
		"tool_error": envelope.Result.IsError, "rpc_error": len(envelope.Error) > 0 && string(envelope.Error) != "null",
		"status": safeStatus, "returned_items": returned, "rpc_response_sha256": fmt.Sprintf("%x", digest),
		"candidate_coverage": candidateCoverage, "total_known": totalKnown, "candidate_count": candidateCount,
		"literal_matches": literalMatches, "total_lower_bound": totalLowerBound,
		"projection_body_per_candidate_bytes": 83886, "candidate_limit": 100, "application_byte_budget": 8 << 20,
		"duration_ms": float64(duration.Microseconds()) / 1000, "authorized_kbs": len(ids), "scope_narrowed": false,
		"original_arguments_forwarded": true, "failure": capturedFailure,
		"gin_context_fallback": true, "uid": os.Getuid(), "gid": os.Getgid(), "isolated": *input.Isolated,
		"compatible_global_ranks":  cfg.PersonalMCP.CompatibleGlobalRanks,
		"technical_api_routes":     cfg.PersonalMCP.TechnicalAPIRoutes,
		"publication_reader_bound": true, "database_read_only": true, "prototype_enabled": true,
		"preflight_pool": preflight, "actual_request_and_drain_pool": actual, "sample_period_ms": 10, "pgx_driver": driver,
		"pool_configuration": map[string]any{
			"source": "normal_APP_main_7ec", "attested_value_present": poolEnvPresent,
			"policy": poolPolicy, "max_open_measured": actual.After.MaxOpenConnections, "max_idle_requested": 10,
			"conn_max_lifetime_applied_ns": int64(10 * time.Minute),
		},
		"usage_envelope":    "memory-only; real HTTP wrapper; durable spool/delivery omitted",
		"usage_begin_calls": memoryUsage.begins.Load() - usageBeforeBegins,
		"usage_final_calls": memoryUsage.records.Load() - usageBeforeRecords,
		"metric_limits": "diagnostic process only; no TCP/TLS/nginx/background production graph; " +
			"GORM Explain observation disabled; RowsAffected/driver duration not collected; not a latency A/B",
	})
	if err != nil {
		t.Fatal("result cannot be retained")
	}
	fmt.Println("CONTROLLED_PORTAL_DOCUMENT_INDEX_PROBE_ROW:" + string(result))
	if !drained || driver.InFlight != 0 || driver.InvalidEnd != 0 || driver.StackCaptures != 0 {
		t.Fatal("driver work not drained or counting observer invalid")
	}
	if status == http.StatusOK && parsed && !envelope.Result.IsError &&
		(len(envelope.Error) == 0 || string(envelope.Error) == "null") &&
		(safeStatus != "partial" || candidateCoverage != "unknown" || totalKnown) {
		t.Fatal("an indexed document probe cannot claim complete coverage or known total")
	}
}
