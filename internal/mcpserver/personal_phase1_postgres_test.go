package mcpserver

import (
	"context"
	"database/sql"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/service"
	"github.com/Tencent/WeKnora/internal/businessdata"
	"github.com/Tencent/WeKnora/internal/config"
	"github.com/Tencent/WeKnora/internal/testutil/pgfixtureguard"
	"github.com/stretchr/testify/require"
)

type phase1HTTPIdentity struct{}

func (phase1HTTPIdentity) ResolvePersonalIdentity(
	_ context.Context, bearer string,
) (*businessdata.PersonalIdentity, error) {
	if bearer != "synthetic-personal" {
		return nil, &businessdata.Error{Code: businessdata.CodeUnauthenticated}
	}
	return &businessdata.PersonalIdentity{
		KeyID: 42, UserID: "phase1-owner",
		ExpectedKeyHash: [32]byte{1}, NeverExpires: true,
	}, nil
}

// This fixture uses only the dedicated disposable CI PG service, never the
// source MySQL or a production user. It reuses the core frozen schema and actual
// additive migration; metadata and denials never open a MySQL session.
func phase1HTTPFixture(t *testing.T) (*sql.DB, *businessdata.Service) {
	t.Helper()
	dsn := os.Getenv("BUSINESSDATA_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("dedicated synthetic PostgreSQL is not configured")
	}
	operator := make(map[string]string)
	for _, name := range pgfixtureguard.OperatorVariables {
		operator[name] = os.Getenv(name)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	private, err := pgfixtureguard.OpenPrivate(ctx, dsn, os.Getenv(pgfixtureguard.OptIn), operator)
	require.NoError(t, err, "fixture must be opt-in, loopback, authenticated and private")
	t.Cleanup(func() { require.NoError(t, private.Close()) })
	db := private.DB()
	for _, path := range []string{
		filepath.Join("..", "businessdata", "testdata", "pg_business_data_test_schema.sql"),
		filepath.Join("..", "..", "migrations", "versioned", "003076_business_data_cost_metadata.up.sql"),
	} {
		raw, err := os.ReadFile(path)
		require.NoError(t, err)
		// PostgreSQL 17 provides gen_random_uuid in pg_catalog. Do not create
		// or manage a database-global extension as part of this private schema.
		ddl := strings.ReplaceAll(string(raw), "CREATE EXTENSION IF NOT EXISTS pgcrypto;", "")
		_, err = db.ExecContext(ctx, ddl)
		require.NoError(t, err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := db.Exec(query, args...)
		require.NoError(t, err)
	}
	exec(`INSERT INTO users(id,username,email,is_active,is_system_admin)
VALUES ('phase1-owner','synthetic','synthetic@example.invalid',true,false)`)
	hash := [32]byte{1}
	exec(`INSERT INTO tenant_api_keys(id,owner_user_id,scope_type,name,key_hash)
VALUES (42,'phase1-owner','user_mcp','synthetic',$1)`, hex.EncodeToString(hash[:]))
	exec(`INSERT INTO business_data_sources(source_id,logical_id,enabled,host,port,database_name,
server_uuid,config_version,catalog_version,credential_key_id,credential_ciphertext)
VALUES ('phase1-source','phase1-source',true,'127.0.0.1',3306,'synthetic','synthetic-uuid',3,1,
'synthetic-key-id','\x0102030405060708090a0b0c0d0e0f')`)
	exec(`INSERT INTO business_data_tables
(source_id,table_id,physical_name,catalog_version,query_enabled,stable_sort_key)
VALUES ('phase1-source','sample_table','sample_table',1,true,'["id"]')`)
	exec(`INSERT INTO business_data_fields
(source_id,table_id,field_id,ordinal,physical_name,mysql_type,nullable,encoding)
VALUES ('phase1-source','sample_table','id',1,'id','bigint',false,'string')`)
	// Explicitly enable both isolated-entry gates only in this private CI fixture.
	exec(`INSERT INTO business_data_policy(namespace,enabled,allow_isolated_access,allowed_origins,version)
VALUES ('business_data',true,true,'["https://business.example"]',1)`)
	exec(`INSERT INTO business_data_quota_state(namespace,policy_version) VALUES ('business_data',1)`)
	exec(`INSERT INTO business_data_grants(grant_id,source_id,user_id,table_id,actions,version)
VALUES ('bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb','phase1-source','phase1-owner','sample_table',
'{"discover":true,"schema":true,"query":true,"count_rows":true}',7)`)
	exec(`INSERT INTO business_data_field_grants(grant_id,source_id,table_id,field_id,discover,schema,project,"order")
VALUES ('bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb','phase1-source','sample_table','id',true,true,true,true)`)
	pools, err := businessdata.OpenPGPools(ctx, private.ScopedDSN(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pools.Close()) })
	control, err := businessdata.NewPGBeginAdmission(pools, "phase1-http", nil, nil)
	require.NoError(t, err)
	svc := businessdata.NewService(businessdata.AssemblyConfig{
		PersonalMCPEnabled: true, BusinessFamilyConfigured: true, IdentityAvailable: true,
		AllowIsolated:  true,
		AllowedOrigins: []string{"https://business.example"},
	}, businessdata.ServiceDependencies{
		Control: control, Executor: &businessdata.PGExecutor{Control: control}, SourceID: "phase1-source",
		Metadata:  &businessdata.MetadataExecutor{Control: control},
		Authority: &businessdata.PGPersonalAuthority{Configs: businessdata.NewPGSourceConfigs(control)},
	})
	return db, svc
}

func TestPersonalPhase1SystemAdminPostgresSharedHTTP(t *testing.T) {
	db, svc := phase1HTTPFixture(t)
	s := ConfigurePersonalFamilies(NewPersonalServer(true, &service.PortalMCPKnowledge{}),
		&config.Config{PersonalMCP: &config.PersonalMCPConfig{
			Enabled:      true,
			BusinessData: &config.BusinessDataConfig{AllowedOrigins: []string{"https://business.example"}},
		}}, svc, true)
	const knowledgeCanary = "synthetic-ordinary-knowledge-contract"
	knowledge := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, err := io.WriteString(w, `{"result":{"tools":[{"name":"read_document","title":"`+knowledgeCanary+`"}]}}`)
		require.NoError(t, err)
	})
	post := func(bearer, body, origin string) (int, string) {
		t.Helper()
		// Knowledge Origin isolation belongs to the dedicated isolated route;
		// the legacy personalPath intentionally retains its compatibility policy.
		r := httptest.NewRequest(http.MethodPost,
			"https://service.example"+isolatedPersonalPath, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+bearer)
		r.Header.Set("Content-Type", "application/json")
		// None of these client claims can replace the authoritative PG flag.
		r.Header.Set("X-Is-System-Admin", "true")
		r.Header.Set("X-Tenant-ID", "999")
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		w := httptest.NewRecorder()
		s.ServeShared(w, r, phase1HTTPIdentity{}, knowledge)
		return w.Code, w.Body.String()
	}
	discovery := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	_, body := post("synthetic-personal", discovery, "")
	require.Contains(t, body, knowledgeCanary)
	require.NotContains(t, body, "list_data_tables")
	require.NotContains(t, body, "query_business_data")
	for _, tool := range []string{"list_data_tables", "get_data_table_schema", "query_business_data"} {
		args := `{}`
		if tool == "get_data_table_schema" {
			args = `{"table_id":"sample_table"}`
		}
		_, body := post("synthetic-personal", `{"jsonrpc":"2.0","id":1,"method":"tools/call",`+
			`"params":{"name":"`+tool+`","arguments":`+args+`}}`, "")
		require.Contains(t, body, "PERMISSION_DENIED")
		require.NotContains(t, body, "sample_table")
	}
	var denied int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM business_data_query_logs
WHERE status='denied' AND error_code='PERMISSION_DENIED' AND sql_started_at IS NULL`).Scan(&denied))
	require.Equal(t, 3, denied)
	// Live promotion permits metadata only because the same existing grants
	// are present. The fixture never executes a source MySQL query.
	_, err := db.Exec(`UPDATE users SET is_system_admin=true WHERE id='phase1-owner'`)
	require.NoError(t, err)
	_, body = post("synthetic-personal", discovery, "")
	require.Contains(t, body, "list_data_tables")
	_, body = post("synthetic-personal", discovery, "https://business.example")
	require.Contains(t, body, "list_data_tables")
	require.NotContains(t, body, knowledgeCanary)
	knowledgeStatus, knowledgeBody := post("synthetic-personal",
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"read_document","arguments":{}}}`,
		"https://business.example")
	require.Equal(t, http.StatusForbidden, knowledgeStatus)
	require.NotContains(t, knowledgeBody, knowledgeCanary)
	_, body = post("synthetic-personal", discovery, "https://service.example")
	require.Contains(t, body, knowledgeCanary, "same-Origin knowledge discovery must remain available")
	for _, tool := range []string{"list_data_tables", "get_data_table_schema"} {
		args := `{}`
		if tool == "get_data_table_schema" {
			args = `{"table_id":"sample_table"}`
		}
		_, body := post("synthetic-personal", `{"jsonrpc":"2.0","id":1,"method":"tools/call",`+
			`"params":{"name":"`+tool+`","arguments":`+args+`}}`, "")
		require.Contains(t, body, "succeeded")
		require.Contains(t, body, "sample_table")
	}
	_, err = db.Exec(`UPDATE users SET is_system_admin=false WHERE id='phase1-owner'`)
	require.NoError(t, err)
	_, body = post("synthetic-personal", discovery, "")
	require.NotContains(t, body, "list_data_tables")
	require.NotContains(t, body, "query_business_data")
	require.Contains(t, body, knowledgeCanary)
	_, body = post("synthetic-personal", discovery, "https://business.example")
	require.NotContains(t, body, "list_data_tables")
	require.NotContains(t, body, knowledgeCanary)
	status, _ := post("eyJ.synthetic.stale-admin-jwt", discovery, "")
	require.Equal(t, http.StatusUnauthorized, status, "Personal transport never accepts JWT as a personnel key")
}
