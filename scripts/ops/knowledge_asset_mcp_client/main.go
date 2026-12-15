// A real streamable-HTTP MCP SDK client for the isolated asset acceptance.
// Credentials come only from the environment. JSON replies can contain source
// text/capability URLs: the caller must retain them in private evidence storage.
package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
)

type command struct {
	Tool      string         `json:"tool"`
	Arguments map[string]any `json:"arguments"`
}

type testGatewayTransport struct{ inner http.RoundTripper }

func (t testGatewayTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	// Reach only the pinned loopback SSH forward while satisfying the existing
	// gateway's exact Host/SNI policy. This performs no production DNS lookup.
	forwarded := request.Clone(request.Context())
	forwarded.Host = "knowhub.ruijie.com.cn"
	return t.inner.RoundTrip(forwarded)
}

func main() {
	if err := run(); err != nil {
		message := err.Error()
		if token := os.Getenv("KNOWHUB_ASSET_MCP_TOKEN"); token != "" {
			message = strings.ReplaceAll(message, token, "[redacted]")
		}
		fmt.Fprintln(os.Stderr, message)
		os.Exit(1)
	}
}

func run() (err error) {
	endpoint := os.Getenv("KNOWHUB_ASSET_MCP_URL")
	const direct = "http://172.30.232.42:8080/api/v1/mcp/personal"
	const forwardedTLS = "https://127.0.0.1:38443/api/v1/mcp/personal"
	if endpoint != direct && endpoint != forwardedTLS {
		return fmt.Errorf("acceptance client only permits the pinned test Personal MCP endpoint")
	}
	token := os.Getenv("KNOWHUB_ASSET_MCP_TOKEN")
	if token == "" {
		return fmt.Errorf("scoped test MCP credential is missing")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	connection := &http.Transport{Proxy: nil, TLSHandshakeTimeout: 15 * time.Second}
	if endpoint == forwardedTLS {
		// The operator forwards only the pinned test host's loopback 8443 proxy.
		// Trust its dedicated test CA for this client, without changing OS trust
		// or disabling certificate, hostname or expiry verification.
		pem, err := os.ReadFile(os.Getenv("KNOWHUB_ASSET_MCP_TEST_CA"))
		if err != nil {
			return fmt.Errorf("read isolated test CA: %w", err)
		}
		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM(pem) {
			return fmt.Errorf("invalid isolated test CA")
		}
		connection.TLSClientConfig = &tls.Config{
			MinVersion: tls.VersionTLS12, RootCAs: roots, ServerName: "knowhub.ruijie.com.cn",
		}
	}
	httpClient := &http.Client{Transport: connection, Timeout: 2 * time.Minute}
	if endpoint == forwardedTLS {
		httpClient.Transport = testGatewayTransport{inner: connection}
	}
	c, err := client.NewStreamableHttpClient(endpoint,
		transport.WithHTTPBasicClient(httpClient),
		transport.WithHTTPHeaders(map[string]string{"Authorization": "Bearer " + token}))
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, c.Close()) }()
	if err := c.Start(ctx); err != nil {
		return err
	}
	initialized, err := c.Initialize(ctx, mcp.InitializeRequest{Params: mcp.InitializeParams{
		ProtocolVersion: mcp.LATEST_PROTOCOL_VERSION,
		ClientInfo:      mcp.Implementation{Name: "knowhub-asset-p0-acceptance", Version: "1"},
	}})
	if err != nil {
		return err
	}
	output := json.NewEncoder(os.Stdout)
	if err := output.Encode(map[string]any{"kind": "initialized", "server": initialized.ServerInfo}); err != nil {
		return err
	}
	input := bufio.NewScanner(os.Stdin)
	input.Buffer(make([]byte, 4096), 16<<20)
	for input.Scan() {
		var request command
		if err := json.Unmarshal(input.Bytes(), &request); err != nil {
			return fmt.Errorf("invalid bounded acceptance command")
		}
		start := time.Now()
		var result any
		if request.Tool == "" {
			result, err = c.ListTools(ctx, mcp.ListToolsRequest{})
		} else {
			call := mcp.CallToolRequest{}
			call.Params.Name, call.Params.Arguments = request.Tool, request.Arguments
			result, err = c.CallTool(ctx, call)
		}
		if err != nil {
			return err
		}
		if err := output.Encode(map[string]any{
			"kind": "result", "tool": request.Tool,
			"elapsed_ms": float64(time.Since(start).Microseconds()) / 1000, "result": result,
		}); err != nil {
			return err
		}
	}
	return input.Err()
}
