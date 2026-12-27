package container

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/service"
	"github.com/Tencent/WeKnora/internal/businessdata"
	"github.com/Tencent/WeKnora/internal/config"
	"github.com/Tencent/WeKnora/internal/testutil/pgfixtureguard"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

type unapprovedPersonalKeys struct {
	interfaces.TenantAPIKeyService
	key *types.TenantAPIKey
}

func (k *unapprovedPersonalKeys) AuthenticateAPIKey(_ context.Context, token string) (*types.TenantAPIKey, error) {
	if token != "synthetic-personal" {
		return nil, businessdata.NewError(businessdata.CodeUnauthenticated)
	}
	return k.key, nil
}

type unapprovedPersonalUsers struct{ interfaces.UserService }

func (unapprovedPersonalUsers) GetUserByID(_ context.Context, id string) (*types.User, error) {
	return &types.User{ID: id, IsActive: true, IsSystemAdmin: true}, nil
}

type unapprovedKnowledgeStore struct {
	access.DocumentPolicyStore
	access.EnterprisePolicyStore
	reads atomic.Int64
}

func (s *unapprovedKnowledgeStore) LoadDocumentReadSnapshot(
	_ context.Context, user string, key uint64, kb string,
) (*types.EnterpriseReadSnapshot, error) {
	s.reads.Add(1)
	owner := "synthetic-owner"
	return &types.EnterpriseReadSnapshot{
		UserID: user, UserActive: true, TenantID: 99, TenantActive: true, KBID: kb, KBType: "document",
		Credential: types.EnterpriseCredential{
			ID: key, OwnerUserID: &owner, ScopeType: types.APIKeyScopeUserMCP,
			Capabilities: types.StringArray{"retrieve"},
		},
		Documents: []types.EnterpriseDocumentState{{
			ID: "synthetic-document", TenantID: 99, KnowledgeBaseID: kb, Type: "file",
			ParseStatus: types.ParseStatusCompleted, EnableStatus: "enabled", CurrentVersion: "v1",
		}},
	}, nil
}

func (*unapprovedKnowledgeStore) CheckDocumentReadBase(
	ctx context.Context, tenant uint64, kb string, _ types.DocumentOperation, _ bool,
) error {
	key, ok := types.TenantAPIKeyScopeFromContext(ctx)
	if !ok || !key.AllowsKnowledgeBase(kb) || tenant != 99 ||
		types.CallerFromContext(ctx).UserID != "synthetic-owner" {
		return access.ErrForbidden
	}
	return nil
}

type unapprovedKnowledgeDirectory struct{}

func (unapprovedKnowledgeDirectory) ListPortalMCPCandidates(context.Context) ([]access.PortalKBDescriptor, error) {
	return []access.PortalKBDescriptor{{ID: "synthetic-kb", Name: "synthetic-knowledge-only", TenantID: 99}}, nil
}

func (unapprovedKnowledgeDirectory) LoadPortalMCPMetadata(
	context.Context, []*access.PortalKBTarget,
) (map[string]access.PortalKBMetadata, error) {
	return map[string]access.PortalKBMetadata{"synthetic-kb": {ID: "synthetic-kb", Type: "document"}}, nil
}

type unapprovedKnowledgeEmployee struct{}

func (unapprovedKnowledgeEmployee) IsEnterpriseEmployee(_ context.Context, user string) (bool, error) {
	return user == "synthetic-owner", nil
}

// The provider, runtime, identity adapter, Personal dispatcher and knowledge
// handler are production code. Only identity and knowledge stores are synthetic.
// PostgreSQL is an opt-in private schema; no source MySQL session is needed.
func TestUnapprovedPersonalPostgresApplication(t *testing.T) {
	dsn := os.Getenv("BUSINESSDATA_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("dedicated synthetic PostgreSQL is not configured")
	}
	operator := make(map[string]string)
	for _, name := range pgfixtureguard.OperatorVariables {
		operator[name] = os.Getenv(name)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	private, err := pgfixtureguard.OpenPrivate(ctx, dsn, os.Getenv(pgfixtureguard.OptIn), operator)
	require.NoError(t, err, "requires authenticated private synthetic PostgreSQL")
	t.Cleanup(func() { require.NoError(t, private.Close()) })
	db := private.DB()
	for _, path := range []string{
		filepath.Join("..", "businessdata", "testdata", "pg_business_data_test_schema.sql"),
		filepath.Join("..", "..", "migrations", "versioned", "003076_business_data_cost_metadata.up.sql"),
	} {
		raw, err := os.ReadFile(path)
		require.NoError(t, err)
		_, err = db.ExecContext(ctx, strings.ReplaceAll(string(raw), "CREATE EXTENSION IF NOT EXISTS pgcrypto;", ""))
		require.NoError(t, err)
	}
	for _, sql := range []string{
		`INSERT INTO users(id,username,email,is_active,is_system_admin)
VALUES ('synthetic-owner','synthetic','synthetic@example.invalid',true,true)`,
		`INSERT INTO tenant_api_keys(id,owner_user_id,scope_type,name,key_hash)
VALUES (42,'synthetic-owner','user_mcp','synthetic',repeat('a',64))`,
		`INSERT INTO business_data_sources(source_id,logical_id,enabled,host,port,database_name,
tls_mode,server_uuid,config_version,catalog_version,credential_key_id,credential_ciphertext)
VALUES ('synthetic-source','synthetic-source',true,'127.0.0.1',1,'synthetic','false',
'synthetic-uuid',3,1,'synthetic-key','\x0102030405060708090a0b0c0d0e0f')`,
		`INSERT INTO business_data_tables
(source_id,table_id,physical_name,catalog_version,query_enabled,stable_sort_key)
VALUES ('synthetic-source','sample_table','sample_table',1,true,'["id"]')`,
		`INSERT INTO business_data_fields
(source_id,table_id,field_id,ordinal,physical_name,mysql_type,nullable,encoding)
VALUES ('synthetic-source','sample_table','id',1,'id','bigint',false,'string')`,
		`INSERT INTO business_data_policy(namespace,enabled,global_qps,max_concurrent_queries,
per_user_max_concurrent_queries,audit_required,version) VALUES ('business_data',true,3,3,1,true,1)`,
		`INSERT INTO business_data_quota_state(namespace,policy_version) VALUES ('business_data',1)`,
		`INSERT INTO business_data_grants(grant_id,source_id,user_id,table_id,actions,version)
VALUES ('bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb','synthetic-source','synthetic-owner','sample_table',
'{"discover":true,"schema":true,"query":true,"count_rows":true}',7)`,
		`INSERT INTO business_data_field_grants(grant_id,source_id,table_id,field_id,discover,schema,project,"order")
VALUES ('bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb','synthetic-source','sample_table','id',true,true,true,true)`,
	} {
		_, err := db.ExecContext(ctx, sql)
		require.NoError(t, err)
	}
	t.Setenv("DB_DRIVER", "postgres")
	t.Setenv("SYSTEM_AES_KEY", strings.Repeat("s", 32))
	owner := "synthetic-owner"
	keys := &unapprovedPersonalKeys{key: &types.TenantAPIKey{
		ID: 42, OwnerUserID: &owner, ScopeType: types.APIKeyScopeUserMCP,
		KeyHash: strings.Repeat("a", 64), Capabilities: types.StringArray{"retrieve"},
	}}
	users := unapprovedPersonalUsers{}
	cfg := &config.Config{PersonalMCP: &config.PersonalMCPConfig{
		Enabled: true, PolicyReference: "synthetic-reviewed-policy",
		BusinessData: &config.BusinessDataConfig{
			Enabled: true, PGDSN: private.ScopedDSN(), InstanceID: "synthetic-app", SourceID: "synthetic-source",
			OutboxIntervalSeconds: 3600, CleanupIntervalSeconds: 3600,
			OutboxBatchSize: 100, CleanupBatchSize: 100, RetainDays: 90,
		},
	}}
	runtime, err := provideBusinessDataRuntime(cfg, keys, users, &businessTestUsage{}, NewResourceCleaner())
	require.NoError(t, err)
	require.True(t, runtime.Enabled())
	t.Cleanup(func() { require.NoError(t, runtime.Close()) })
	// A valid ciphertext prevents an unrelated decrypt failure from explaining denial.
	envelope, err := runtime.Assembly.Resolver.SealCredential("synthetic-source", "synthetic-key", 1,
		"synthetic-user", "synthetic-password")
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `UPDATE business_data_sources SET credential_ciphertext=$1`, envelope)
	require.NoError(t, err)
	store, employee := &unapprovedKnowledgeStore{}, unapprovedKnowledgeEmployee{}
	knowledge := &service.PortalMCPKnowledge{Resolver: &access.PortalMCPResolver{
		Enabled: true, PublishedDefaults: true, Directory: unapprovedKnowledgeDirectory{}, Store: store,
		Employees: employee,
		Public: access.NewEnterprisePublicReader(
			access.EnterprisePublicOptions{Enabled: true, PortalPublishedDefault: true}, store, employee, nil),
		Documents: access.NewDocumentReader(true, store, store, employee),
	}}
	server := providePersonalServer(cfg, knowledge, runtime, keys, users)
	post := func(body string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "/api/v1/mcp/personal", strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer synthetic-personal")
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json, text/event-stream")
		w := httptest.NewRecorder()
		// This is the pre-existing knowledge adapter context, not a business grant.
		callback := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := types.WithCaller(r.Context(), types.Caller{UserID: owner, TenantID: 99})
			ctx = types.WithTenantAPIKeyScope(ctx, types.TenantAPIKeyScope{
				KeyID: 42, ScopeType: types.APIKeyScopeUserMCP, Capabilities: keys.key.Capabilities,
				KnowledgeBaseRestricted: true, KnowledgeBaseIDs: types.StringArray{"synthetic-kb"},
			})
			server.Handler().ServeHTTP(w, r.WithContext(ctx))
		})
		server.ServeShared(w, r, runtime.Identity, callback)
		return w
	}
	t.Run("discovery", func(t *testing.T) {
		w := post(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
		require.Equal(t, http.StatusOK, w.Code)
		require.Contains(t, w.Body.String(), "list_knowledge_bases")
		for _, name := range []string{"list_data_tables", "get_data_table_schema", "query_business_data"} {
			require.NotContains(t, w.Body.String(), name)
		}
	})
	for _, tool := range []string{"list_data_tables", "get_data_table_schema", "query_business_data"} {
		t.Run(tool, func(t *testing.T) {
			arguments := `{}`
			if tool == "get_data_table_schema" {
				arguments = `{"table_id":"sample_table"}`
			}
			if tool == "query_business_data" {
				arguments = `{"schema_version":1,"table_id":"sample_table","select":[{"field":"id"}],"limit":1}`
			}
			w := post(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"` +
				tool + `","arguments":` + arguments + `}}`)
			require.Contains(t, w.Body.String(), "SOURCE_UNAVAILABLE")
			require.NotContains(t, w.Body.String(), "sample_table")
		})
	}
	t.Run("knowledge_allowed", func(t *testing.T) {
		w := post(`{"jsonrpc":"2.0","id":1,"method":"tools/call",` +
			`"params":{"name":"list_knowledge_bases","arguments":{}}}`)
		require.Equal(t, http.StatusOK, w.Code)
		require.Contains(t, w.Body.String(), "synthetic-knowledge-only")
		var response struct{ Result struct{ IsError bool } }
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
		require.False(t, response.Result.IsError)
		require.Positive(t, store.reads.Load(), "actual knowledge authorization must run")
	})
	t.Run("knowledge_denied", func(t *testing.T) {
		keys.key.Capabilities = nil
		t.Cleanup(func() { keys.key.Capabilities = types.StringArray{"retrieve"} })
		w := post(`{"jsonrpc":"2.0","id":1,"method":"tools/call",` +
			`"params":{"name":"list_knowledge_bases","arguments":{}}}`)
		require.Equal(t, http.StatusForbidden, w.Code)
		require.NotContains(t, w.Body.String(), "synthetic-knowledge-only")
	})
	t.Run("history_and_revoke", func(t *testing.T) {
		manager := businessdata.NewPGAdminAccess(runtime.Assembly.Pools)
		actor := businessdata.AccessAdminPrincipal{UserID: owner, Kind: "jwt"}
		scope := businessdata.AccessGrantScope{UserID: owner, SourceID: "synthetic-source", TableID: "sample_table"}
		history, err := manager.Get(ctx, actor, scope)
		require.NoError(t, err)
		require.EqualValues(t, 7, history.Version)
		require.False(t, history.Denied)
		require.True(t, history.SubjectLiveSystemAdmin)
		change := businessdata.AccessGrantChange{
			OperationID: "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", ExpectedVersion: 7, Purpose: "synthetic_revoke",
			Grant: businessdata.AccessGrantSpec{Scope: scope, Denied: true},
		}
		after, err := manager.Put(ctx, actor, change)
		require.NoError(t, err)
		require.EqualValues(t, 8, after.Version)
		require.True(t, after.Denied)
		var audits int
		require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM business_data_admin_audits`).Scan(&audits))
		require.Equal(t, 1, audits)
	})
	var denied, started int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*),count(sql_started_at)
FROM business_data_query_logs WHERE status='denied' AND error_code='SOURCE_UNAVAILABLE'`).Scan(&denied, &started))
	require.Equal(t, 3, denied)
	require.Zero(t, started)
}
