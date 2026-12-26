package mcpserver

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/service"
	"github.com/Tencent/WeKnora/internal/businessdata"
	"github.com/Tencent/WeKnora/internal/config"
	"github.com/stretchr/testify/require"
)

// These tests exercise real stateless HTTP transport with synthetic ports.
// They do not claim PG/MySQL audit or business acceptance evidence.
type sharedIdentityStub struct {
	mu    sync.Mutex
	calls int
}

func (p *sharedIdentityStub) ResolvePersonalIdentity(
	_ context.Context, bearer string,
) (*businessdata.PersonalIdentity, error) {
	p.mu.Lock()
	p.calls++
	p.mu.Unlock()
	if bearer != "business" && bearer != "knowledge" {
		return nil, &businessdata.Error{Code: businessdata.CodeUnauthenticated}
	}
	return &businessdata.PersonalIdentity{
		KeyID: 1, UserID: bearer, ExpectedKeyHash: [32]byte{1}, NeverExpires: true,
	}, nil
}

type sharedBusinessStub struct {
	mu         sync.Mutex
	inputs     []businessdata.ServiceCallInput
	corrupt    bool
	deliveries []bool
}

func (*sharedBusinessStub) Enabled() bool { return true }
func (*sharedBusinessStub) VisibleTools(_ context.Context, _ businessdata.PersonalIdentityProvider,
	bearer string, entry businessdata.EntryPoint, _ []string,
) ([]businessdata.ToolName, error) {
	if bearer != "business" || entry == businessdata.EntryPointIsolated {
		return nil, nil
	}
	return businessdata.BusinessToolNames(), nil
}

func (b *sharedBusinessStub) Call(_ context.Context, _ businessdata.PersonalIdentityProvider,
	in businessdata.ServiceCallInput,
) (*businessdata.ServiceCallResult, error) {
	b.mu.Lock()
	b.inputs = append(b.inputs, in)
	corrupt := b.corrupt
	b.mu.Unlock()
	const queryID = "11111111-2222-3333-4444-555555555555"
	if in.EntryPoint == businessdata.EntryPointIsolated || in.OpaqueBearer != "business" {
		return nil, &businessdata.Error{Code: businessdata.CodePermissionDenied, QueryID: queryID}
	}
	if in.InvalidRequest || in.ToolName == businessdata.ToolUnknown {
		return nil, &businessdata.Error{Code: businessdata.CodeInvalidArguments, QueryID: queryID}
	}
	raw, err := businessdata.NewEncoder(businessdata.MaxRPCBytes).EncodeMeta(in.RequestID, queryID,
		businessdata.ListTablesPayload{
			QueryID: queryID, Status: "succeeded", SchemaVersion: 1,
			Tables: []businessdata.TableActionPayload{},
		})
	if corrupt {
		raw = []byte("invalid packet")
	}
	return &businessdata.ServiceCallResult{QueryID: queryID, Status: "succeeded", RPCBytes: raw}, err
}

func (b *sharedBusinessStub) RecordDelivery(_ context.Context, _ string, accepted bool) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.deliveries = append(b.deliveries, accepted)
	return nil
}

type originBusinessStub struct{ *sharedBusinessStub }

func (*originBusinessStub) VisibleTools(_ context.Context, _ businessdata.PersonalIdentityProvider,
	bearer string, _ businessdata.EntryPoint, origins []string,
) ([]businessdata.ToolName, error) {
	if bearer != "business" || !businessdata.BusinessOriginAllowed(origins,
		[]string{"https://business.example", "https://both.example"}) {
		return nil, nil
	}
	return businessdata.BusinessToolNames(), nil
}

func TestPersonalSharedDiscoveryOriginFamilyIsolation(t *testing.T) {
	const canary = "private-knowledge-schema-title-content"
	for _, family := range []struct {
		name                string
		knowledge, business bool
	}{
		{"knowledge_only", true, false},
		{"business_only", false, true},
		{"both", true, true},
		{"off", false, false},
	} {
		for _, origin := range []struct {
			name, host          string
			values              []string
			knowledge, business bool
		}{
			{"native", "service.example", nil, true, true},
			{"both", "both.example", []string{"https://both.example"}, true, true},
			{"knowledge_only", "service.example", []string{"https://service.example"}, true, false},
			{"business_only", "service.example", []string{"https://business.example"}, false, true},
			{"neither", "service.example", []string{"https://other.example"}, false, false},
			{"invalid", "service.example", []string{"null"}, false, false},
			{"duplicate", "service.example", []string{"https://both.example", "https://both.example"}, false, false},
		} {
			t.Run(family.name+"/"+origin.name, func(t *testing.T) {
				s := ConfigurePersonalFamilies(NewPersonalServer(family.knowledge, &service.PortalMCPKnowledge{}),
					&config.Config{PersonalMCP: &config.PersonalMCPConfig{Enabled: true}}, nil, true)
				if family.business {
					s.business = &originBusinessStub{&sharedBusinessStub{}}
				}
				s.businessOrigins = []string{"https://business.example", "https://both.example"}
				knowledge := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Header.Get("Authorization") != "Bearer knowledge" {
						w.WriteHeader(http.StatusForbidden)
						return
					}
					_, _ = io.WriteString(w, `{"result":{"tools":[{"name":"read_document","title":"`+
						canary+`","inputSchema":{"type":"object"}}],"content":"`+canary+`"}}`)
				})
				for _, path := range []string{personalPath, isolatedPersonalPath} {
					for _, bearer := range []string{"knowledge", "business"} {
						for _, call := range []bool{false, true} {
							body := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
							if call {
								body = `{"jsonrpc":"2.0","id":1,"method":"tools/call",` +
									`"params":{"name":"read_document","arguments":{}}}`
							}
							address := "https://" + origin.host + path
							r := httptest.NewRequest(http.MethodPost, address, strings.NewReader(body))
							r.Header.Set("Authorization", "Bearer "+bearer)
							r.Header.Set("Content-Type", "application/json")
							for _, value := range origin.values {
								r.Header.Add("Origin", value)
							}
							w := httptest.NewRecorder()
							s.ServeShared(w, r, &sharedIdentityStub{}, knowledge)
							validOrigin := origin.name != "invalid" && origin.name != "duplicate"
							knowAllowed := origin.knowledge || (path == personalPath && validOrigin)
							wantKnowledge := family.knowledge && bearer == "knowledge" && knowAllowed
							require.Equal(t, wantKnowledge, strings.Contains(w.Body.String(), canary),
								"path=%s bearer=%s call=%v", path, bearer, call)
							if !call {
								wantBusiness := family.business && bearer == "business" && origin.business
								require.Equal(t, wantBusiness, strings.Contains(w.Body.String(), "query_business_data"))
							}
						}
					}
				}
			})
		}
	}
}

func TestPersonalSharedEncodingFailureRecordsDelivery(t *testing.T) {
	server, _, business, _ := sharedHTTPFixture(t, false, true)
	business.mu.Lock()
	business.corrupt = true
	business.mu.Unlock()
	_, raw, _ := sharedPost(t, server.URL+personalPath, "business",
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_data_tables","arguments":{}}}`)
	require.Contains(t, string(raw), "OUTPUT_ENCODING_ERROR")
	business.mu.Lock()
	defer business.mu.Unlock()
	require.Equal(t, []bool{false}, business.deliveries)
}

func sharedHTTPFixture(
	t *testing.T, knowledgeEnabled, businessEnabled bool,
) (*httptest.Server, *PersonalServer, *sharedBusinessStub, *sharedIdentityStub) {
	t.Helper()
	s := NewPersonalServer(knowledgeEnabled, &service.PortalMCPKnowledge{})
	s = ConfigurePersonalFamilies(s, &config.Config{PersonalMCP: &config.PersonalMCPConfig{Enabled: true}}, nil, true)
	b := &sharedBusinessStub{}
	if businessEnabled {
		s.business = b
	}
	s.businessOrigins = []string{"https://approved.example"}
	provider := &sharedIdentityStub{}
	knowledge := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer knowledge" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,`+
			`"result":{"tools":[{"name":"read_document","inputSchema":{"type":"object"}}]}}`)
	})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.ServeShared(w, r, provider, knowledge)
	}))
	t.Cleanup(server.Close)
	return server, s, b, provider
}

func sharedPost(t *testing.T, url, bearer, body string) (int, []byte, http.Header) {
	t.Helper()
	request, err := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	require.NoError(t, err)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	if bearer != "" {
		request.Header.Set("Authorization", "Bearer "+bearer)
	}
	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	defer func() { require.NoError(t, response.Body.Close()) }()
	raw, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	return response.StatusCode, raw, response.Header
}

func TestPersonalSharedFamilyDiscoveryCombinations(t *testing.T) {
	for _, tc := range []struct {
		name                string
		knowledge, business bool
	}{
		{"knowledge_only", true, false},
		{"business_only", false, true},
		{"both", true, true},
		{"neither", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, s, _, _ := sharedHTTPFixture(t, tc.knowledge, tc.business)
			require.True(t, s.RoutesActive(), "authentication stays mounted independently of tools")
			require.Equal(t, tc.knowledge || tc.business, s.Enabled())
			for _, bearer := range []string{"business", "knowledge", "business"} {
				status, raw, _ := sharedPost(t, server.URL+personalPath, bearer,
					`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
				require.Equal(t, http.StatusOK, status)
				var envelope struct {
					Result struct {
						Tools []struct {
							Name string `json:"name"`
						} `json:"tools"`
					} `json:"result"`
				}
				require.NoError(t, json.Unmarshal(raw, &envelope))
				names := []string{}
				for _, tool := range envelope.Result.Tools {
					names = append(names, tool.Name)
				}
				if bearer == "business" && tc.business {
					require.ElementsMatch(t,
						[]string{"list_data_tables", "get_data_table_schema", "query_business_data"}, names)
				} else if bearer == "knowledge" && tc.knowledge {
					require.Equal(t, []string{"read_document"}, names)
				} else {
					require.Empty(t, names)
				}
			}
			status, _, _ := sharedPost(t, server.URL+personalPath, "", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
			require.Equal(t, http.StatusUnauthorized, status)
			for _, body := range []string{
				`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":null}}`,
				`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"unknown"}}`,
			} {
				_, raw, _ := sharedPost(t, server.URL+personalPath, "business", body)
				require.Contains(t, string(raw), "INVALID_ARGUMENTS")
			}
		})
	}
}

func TestPersonalSharedBusinessFrozenRPCAndDenials(t *testing.T) {
	server, _, business, _ := sharedHTTPFixture(t, false, true)
	call := `{"jsonrpc":"2.0","id":"request","method":"tools/call","params":{"name":"list_data_tables","arguments":{}}}`
	status, raw, _ := sharedPost(t, server.URL+personalPath, "business", call)
	require.Equal(t, http.StatusOK, status)
	var envelope struct {
		ID     string `json:"id"`
		Result struct {
			Content    []json.RawMessage `json:"content"`
			Structured json.RawMessage   `json:"structuredContent"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal(raw, &envelope))
	require.Equal(t, "request", envelope.ID)
	require.Len(t, envelope.Result.Content, 1)
	require.Empty(t, envelope.Result.Structured)
	for _, body := range []string{
		`{"jsonrpc":"2.0","id":2,"method":"tools/call",` +
			`"params":{"name":"query_business_data","arguments":{"padding":"` + strings.Repeat("x", 70000) + `"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"read_document","name":"query_business_data"}}`,
	} {
		status, raw, _ := sharedPost(t, server.URL+personalPath, "business", body)
		require.Equal(t, http.StatusOK, status)
		require.Contains(t, string(raw), "INVALID_ARGUMENTS")
	}
	_, raw, _ = sharedPost(t, server.URL+isolatedPersonalPath, "business", call)
	require.Contains(t, string(raw), "PERMISSION_DENIED")
	business.mu.Lock()
	defer business.mu.Unlock()
	require.Len(t, business.inputs, 4)
	require.True(t, business.inputs[1].InvalidRequest)
	require.Equal(t, businessdata.ToolUnknown, business.inputs[2].ToolName)
	require.True(t, business.inputs[2].InvalidRequest)
	require.Equal(t, businessdata.EntryPointIsolated, business.inputs[3].EntryPoint)
}

func TestPersonalSharedPreflightHasNoIdentityOrWildcard(t *testing.T) {
	server, _, _, provider := sharedHTTPFixture(t, false, true)
	request, err := http.NewRequest(http.MethodOptions, server.URL+personalPath, nil)
	require.NoError(t, err)
	request.Header.Set("Origin", "https://approved.example")
	request.Header.Set("Access-Control-Request-Method", "POST")
	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	require.Equal(t, http.StatusNoContent, response.StatusCode)
	require.Equal(t, "https://approved.example", response.Header.Get("Access-Control-Allow-Origin"))
	provider.mu.Lock()
	require.Zero(t, provider.calls)
	provider.mu.Unlock()
	request.Header.Add("Origin", "https://approved.example")
	response, err = http.DefaultClient.Do(request)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	require.Equal(t, http.StatusForbidden, response.StatusCode)
	require.NotEqual(t, "*", response.Header.Get("Access-Control-Allow-Origin"))
}
