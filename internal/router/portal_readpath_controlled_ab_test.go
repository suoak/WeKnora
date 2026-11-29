package router

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Tencent/WeKnora/internal/application/repository"
	pgretrieve "github.com/Tencent/WeKnora/internal/application/repository/retriever/postgres"
	"github.com/Tencent/WeKnora/internal/application/service"
	filesvc "github.com/Tencent/WeKnora/internal/application/service/file"
	"github.com/Tencent/WeKnora/internal/application/service/retriever"
	"github.com/Tencent/WeKnora/internal/config"
	"github.com/Tencent/WeKnora/internal/mcpserver"
	"github.com/Tencent/WeKnora/internal/models/embedding"
	"github.com/Tencent/WeKnora/internal/models/utils/ollama"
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

// The common A/B overlay leaves this nil. Only C supplies a separate adapter
// file assigning its existing operator-only context option. Never copy C's
// authorization implementation into A/B to make the harness compile.
var controlledPortalSetProofContext func(context.Context) context.Context

type controlledReadPathInput struct {
	DSN, Key, YAML, RuntimeSHA, Variant string
	SetProof                            bool
	Env                                 map[string]string
	ExpectedKBs                         []string
	Case                                struct{ ID, Question string }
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

type controlledReadPathQuerySummary struct {
	Calls, Errors, RowsKnown, RowsUnknown int64
	Rows, DurationNanos                   int64
}

type controlledReadPathLogger struct {
	gormlog.Interface
	mu         sync.Mutex
	categories map[string]controlledReadPathQuerySummary
}

func (l *controlledReadPathLogger) Trace(_ context.Context, started time.Time,
	statement func() (string, int64), err error,
) {
	query, rows := statement()
	l.mu.Lock()
	defer l.mu.Unlock()
	category := controlledSQLCategory(query)
	value := l.categories[category]
	value.Calls++
	value.DurationNanos += int64(time.Since(started))
	if err != nil {
		value.Errors++
	}
	if rows < 0 {
		value.RowsUnknown++
	} else {
		value.RowsKnown++
		value.Rows += rows
	}
	l.categories[category] = value
}

func (l *controlledReadPathLogger) reset() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.categories = make(map[string]controlledReadPathQuerySummary)
}

func (l *controlledReadPathLogger) snapshot() map[string]controlledReadPathQuerySummary {
	l.mu.Lock()
	defer l.mu.Unlock()
	result := make(map[string]controlledReadPathQuerySummary, len(l.categories))
	for category, value := range l.categories {
		result[category] = value
	}
	return result
}

func TestControlledReadPathPoolWindowMeasuresActualWait(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	first, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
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

func TestControlledReadPathRowsUnknownAreNotZero(t *testing.T) {
	logger := &controlledReadPathLogger{}
	logger.reset()
	logger.Trace(context.Background(), time.Now(), func() (string, int64) { return "SELECT id", -1 }, nil)
	logger.Trace(context.Background(), time.Now(), func() (string, int64) { return "SELECT id", 7 }, nil)
	value := logger.snapshot()["other"]
	if value.Calls != 2 || value.RowsKnown != 1 || value.RowsUnknown != 1 || value.Rows != 7 {
		t.Fatalf("unknown row count was lost: %+v", value)
	}
}

// Operator-only independent read-path comparison. The frozen ranking test is
// unchanged. One source variant, one original Hybrid question and the complete
// authenticated 71-KB scope are required per process. Normal CI always skips.
func TestControlledPortalReadPathAB(t *testing.T) {
	if os.Getenv("CONTROLLED_PORTAL_READPATH_AB") != "1" {
		t.Skip("requires deliberate operator execution and protected stdin")
	}
	var input controlledReadPathInput
	if json.NewDecoder(io.LimitReader(os.Stdin, 4<<20)).Decode(&input) != nil ||
		input.Case.ID == "" || input.Case.Question == "" || len(input.ExpectedKBs) != 71 ||
		input.RuntimeSHA == "" || input.Variant == "" || os.Getuid() != 1000 || os.Getgid() != 1000 {
		t.Fatal("one original case, complete scope, exact source and UID/GID 1000 required")
	}
	if input.SetProof && controlledPortalSetProofContext == nil {
		t.Fatal("prototype adapter unavailable; do not substitute baseline implementation")
	}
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
	conn.SetMaxOpenConns(10)
	logger := &controlledReadPathLogger{Interface: gormlog.Default.LogMode(gormlog.Silent)}
	logger.reset()
	db, err := gorm.Open(postgres.New(postgres.Config{Conn: conn}), &gorm.Config{Logger: logger})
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
	engine := gin.New()
	engine.ContextWithFallback = true
	engine.Use(legacyReadScopeMiddleware(tenants))
	RegisterPersonalMCPRoutes(engine, mcpserver.NewConfiguredPersonalServer(&cfg, portal),
		tenants, users, members, service.NewTenantAPIKeyService(keys), &cfg)
	rpc := func(key, method string, params any) (int, json.RawMessage) {
		raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
		req := httptest.NewRequest(http.MethodPost, "/internal/mcp/isolated/personal", bytes.NewReader(raw))
		if input.SetProof {
			req = req.WithContext(controlledPortalSetProofContext(req.Context()))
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
	logger.reset()
	actualPool := controlledPoolSampler(conn)
	started := time.Now()
	status, response := rpc(input.Key, "tools/call", map[string]any{
		"name":      "search_knowledge",
		"arguments": map[string]any{"query": input.Case.Question, "mode": "hybrid", "limit": 10},
	})
	duration := time.Since(started)
	if portal.ClosePortalCandidateWork() != nil {
		t.Fatal("candidate shutdown failed")
	}
	drain, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	drained := driverCounts.waitForDrain(drain)
	cancel()
	actual, driver := actualPool(), driverCounts.snapshot()
	var payload any = response
	if !json.Valid(response) {
		payload = string(response)
	}
	result, err := json.Marshal(map[string]any{
		"case": input.Case.ID, "variant": input.Variant,
		"source_sha": input.RuntimeSHA, "http": status, "response": payload,
		"duration_ms": float64(duration.Microseconds()) / 1000, "authorized_kbs": len(ids),
		"scope_narrowed": false, "result_limit": 10, "ranking_unchanged": true,
		"compatible_global_ranks": cfg.PersonalMCP.CompatibleGlobalRanks,
		"technical_api_routes":    cfg.PersonalMCP.TechnicalAPIRoutes,
		"set_proof":               input.SetProof, "gin_context_fallback": true, "uid": os.Getuid(), "gid": os.Getgid(),
		"publication_reader_bound": true, "database_read_only": true,
		"preflight_pool": preflight, "actual_request_and_drain_pool": actual,
		"sample_period_ms": 10, "gorm_completions": logger.snapshot(), "pgx_driver": driver,
		"metric_limits": "pool maximum sampled; GORM rows unknown when negative; driver durations not collected; " +
			"global DB CPU not attributable; fixed phase breakdown pending common overlay; no listener/worker/scheduler",
	})
	if err != nil {
		t.Fatal("result cannot be retained")
	}
	fmt.Println("CONTROLLED_PORTAL_READPATH_AB_ROW:" + string(result))
	if !drained || driver.InFlight != 0 || driver.InvalidEnd != 0 || driver.StackCaptures != 0 {
		t.Fatal("driver work not drained or counting observer invalid")
	}
}
