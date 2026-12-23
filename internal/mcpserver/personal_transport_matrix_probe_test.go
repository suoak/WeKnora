package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// Pure in-process protocol fixture: no listener, authentication secret, APP,
// repository, DB, provider, business body or external RPC is initialized.
type transportProbeSink struct {
	mu                         sync.Mutex
	begins, records, successes int
}

func (s *transportProbeSink) Begin(context.Context, types.MCPUsageReport) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.begins++
	return nil
}

func (s *transportProbeSink) Record(_ context.Context, report types.MCPUsageReport) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records++
	if report.Success {
		s.successes++
	}
	return nil
}

type transportProbeWriter struct {
	*httptest.ResponseRecorder
	flushes int
}

func (w *transportProbeWriter) Flush() {
	w.flushes++
	w.ResponseRecorder.Flush()
}

type transportProbeReply struct {
	status      int
	contentType string
	body        []byte
	flushes     int
}

var transportProbeBytes atomic.Int64

func transportProbeEnvelope(method string, id json.RawMessage, params any) []byte {
	message := map[string]any{"jsonrpc": "2.0", "method": method, "params": params}
	if len(id) > 0 {
		message["id"] = id
	}
	raw, _ := json.Marshal(message)
	return raw
}

func transportProbeServe(handler http.Handler, body []byte, version string) transportProbeReply {
	request := httptest.NewRequest(http.MethodPost, personalPath, bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	request.Header.Set("MCP-Protocol-Version", version)
	writer := &transportProbeWriter{ResponseRecorder: httptest.NewRecorder()}
	handler.ServeHTTP(writer, request)
	transportProbeBytes.Add(int64(len(body) + writer.Body.Len()))
	return transportProbeReply{
		writer.Code, writer.Header().Get("Content-Type"),
		append([]byte(nil), writer.Body.Bytes()...), writer.flushes,
	}
}

func transportProbeWrap(m *server.MCPServer, sink *transportProbeSink) http.Handler {
	transport := server.NewStreamableHTTPServer(m, server.WithStateLess(true))
	return observeHTTP(sink, "go_personal", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var envelope struct {
			Method string          `json:"method"`
			ID     json.RawMessage `json:"id"`
		}
		body, _ := ioReadProbeBody(r)
		_ = json.Unmarshal(body, &envelope)
		r.Body = ioProbeBody(body)
		ctx, cancel := context.WithTimeout(r.Context(), time.Second)
		defer cancel()
		if envelope.Method != "tools/call" {
			envelope.ID = nil
		}
		response := newPersonalRPCResponse(w, envelope.ID)
		defer response.finish(ctx)
		transport.ServeHTTP(response, r.WithContext(ctx))
	}))
}

// Small explicit body helpers keep the fixture bounded to128KiB even if changed.
func ioReadProbeBody(r *http.Request) ([]byte, error) {
	return io.ReadAll(io.LimitReader(r.Body, 128<<10))
}
func ioProbeBody(body []byte) io.ReadCloser { return io.NopCloser(bytes.NewReader(body)) }

func transportProbeMessages(t *testing.T, reply transportProbeReply) []map[string]json.RawMessage {
	t.Helper()
	if reply.status != http.StatusOK || len(reply.body) > 128<<10 {
		t.Fatal("unexpected protocol status or oversized synthetic response")
	}
	var messages []map[string]json.RawMessage
	if strings.HasPrefix(reply.contentType, "text/event-stream") {
		for _, line := range strings.Split(string(reply.body), "\n") {
			if !strings.HasPrefix(line, "data:") {
				continue
			}
			var message map[string]json.RawMessage
			if json.Unmarshal(bytes.TrimSpace([]byte(strings.TrimPrefix(line, "data:"))), &message) != nil {
				t.Fatal("SSE event is not valid JSON")
			}
			messages = append(messages, message)
		}
	} else {
		if reply.contentType != "application/json" {
			t.Fatal("unexpected response media type")
		}
		var message map[string]json.RawMessage
		if json.Unmarshal(reply.body, &message) != nil {
			t.Fatal("JSON response malformed")
		}
		messages = append(messages, message)
	}
	return messages
}

func transportProbeRequireFinal(t *testing.T, reply transportProbeReply, id json.RawMessage) int {
	t.Helper()
	finals, progress := 0, 0
	for _, message := range transportProbeMessages(t, reply) {
		if len(message["method"]) > 0 {
			progress++
			continue
		}
		finals++
		if !bytes.Equal(bytes.TrimSpace(message["id"]), bytes.TrimSpace(id)) {
			t.Fatal("final response did not preserve request ID value/type")
		}
		if len(message["result"]) == 0 || len(message["error"]) > 0 {
			t.Fatal("synthetic result missing")
		}
	}
	if finals != 1 {
		t.Fatal("final response missing or duplicated")
	}
	return progress
}

func transportProbeInitialize(t *testing.T, handler http.Handler, version string) {
	t.Helper()
	reply := transportProbeServe(handler, transportProbeEnvelope("initialize", json.RawMessage(`0`),
		map[string]any{
			"protocolVersion": version, "capabilities": map[string]any{},
			"clientInfo": map[string]any{"name": "synthetic-probe", "version": "1"},
		}), version)
	messages := transportProbeMessages(t, reply)
	var result struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if len(messages) != 1 || json.Unmarshal(messages[0]["result"], &result) != nil ||
		result.ProtocolVersion != version {
		t.Fatal("supported protocol version did not round trip")
	}
	transportProbeRequireFinal(t, reply, json.RawMessage(`0`))
}

func TestPersonalTransportMatrixTwoConcurrentFirstCalls(t *testing.T) {
	versions := []string{"2024-11-05", "2025-03-26", "2025-06-18", "2025-11-25"}
	ids := []struct {
		name   string
		values [2]json.RawMessage
	}{
		{"numeric", [2]json.RawMessage{json.RawMessage(`0`), json.RawMessage(`1`)}},
		{"strings", [2]json.RawMessage{json.RawMessage(`"left"`), json.RawMessage(`"right"`)}},
		{"mixed-zero", [2]json.RawMessage{json.RawMessage(`0`), json.RawMessage(`"0"`)}},
	}
	for _, version := range versions {
		for _, progressMode := range []bool{false, true} {
			mode := "json"
			if progressMode {
				mode = "controlled-progress-sse"
			}
			for _, pair := range ids {
				t.Run(version+"/"+mode+"/"+pair.name, func(t *testing.T) {
					sink := &transportProbeSink{}
					m := server.NewMCPServer(
						"synthetic-protocol-probe",
						"1",
						server.WithToolCapabilities(false),
						server.WithRecovery(),
					)
					entered := make(chan struct{}, 2)
					var active, maximum atomic.Int64
					tool := func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
						n := active.Add(1)
						defer active.Add(-1)
						for old := maximum.Load(); n > old; old = maximum.Load() {
							if maximum.CompareAndSwap(old, n) {
								break
							}
						}
						entered <- struct{}{}
						for len(entered) < 2 && ctx.Err() == nil {
							time.Sleep(time.Millisecond)
						}
						if progressMode {
							// Stateless initializes are not retained. Initialize this test
							// ephemeral session deliberately to exercise actual library
							// notification/SSE plumbing, not to claim Personal emits it.
							server.ClientSessionFromContext(ctx).Initialize()
							if err := m.SendNotificationToClient(ctx, "notifications/progress", map[string]any{"progressToken": 1, "progress": 1}); err != nil {
								return nil, err
							}
						}
						time.Sleep(5 * time.Millisecond)
						return mcp.NewToolResultText(strings.Repeat("synthetic-probe", 32)), nil
					}
					m.AddTool(mcp.NewTool("search_knowledge"), observeTool(sink, "go_personal", tool))
					handler := transportProbeWrap(m, sink)
					transportProbeInitialize(t, handler, version)
					transportProbeInitialize(t, handler, version)
					var group sync.WaitGroup
					replies := make([]transportProbeReply, 2)
					for i := range 2 {
						group.Add(1)
						go func(i int) {
							defer group.Done()
							replies[i] = transportProbeServe(
								handler,
								transportProbeEnvelope("tools/call", pair.values[i],
									map[string]any{"name": "search_knowledge", "arguments": map[string]any{}}),
								version,
							)
						}(i)
					}
					group.Wait()
					for i, reply := range replies {
						progress := transportProbeRequireFinal(t, reply, pair.values[i])
						if progressMode &&
							(progress != 1 || reply.flushes < 1 || reply.contentType != "text/event-stream") {
							t.Fatal("actual progress SSE response/flush missing")
						}
						if !progressMode && (progress != 0 || reply.contentType != "application/json") {
							t.Fatal("JSON path changed")
						}
					}
					if maximum.Load() != 2 || active.Load() != 0 {
						t.Fatal("did not exercise two concurrent first calls and drain")
					}
					if sink.begins != 2 || sink.records != 2 || sink.successes != 2 {
						t.Fatal("usage envelope lost/doubled synthetic calls")
					}
					t.Logf(
						"PROTOCOL_PROBE two_calls=2 final_responses=2 id_preserved=2 usage_begins=2 usage_records=2 drained=1",
					)
				})
			}
		}
	}
	if transportProbeBytes.Load() > 128<<10 {
		t.Fatal("total synthetic request/response body budget exceeded")
	}
}

func TestPersonalTransportMatrixCancellationKeyCollision(t *testing.T) {
	for _, secondID := range []json.RawMessage{json.RawMessage(`0`), json.RawMessage(`"0"`)} {
		name := "same-numeric"
		if secondID[0] == '"' {
			name = "numeric-versus-string"
		}
		t.Run(name, func(t *testing.T) {
			sink := &transportProbeSink{}
			m := server.NewMCPServer("synthetic-cancellation-probe", "1")
			firstEntered, secondEntered := make(chan struct{}), make(chan struct{})
			releaseFirst := make(chan struct{})
			var releaseOnce sync.Once
			release := func() { releaseOnce.Do(func() { close(releaseFirst) }) }
			defer release()
			var firstCanceled, secondCanceled atomic.Bool
			m.AddTool(
				mcp.NewTool("search_knowledge", mcp.WithString("tag")),
				observeTool(
					sink,
					"go_personal",
					func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
						if request.GetString("tag", "") == "first" {
							close(firstEntered)
							select {
							case <-ctx.Done():
								firstCanceled.Store(true)
							case <-releaseFirst:
							}
						} else {
							close(secondEntered)
							<-ctx.Done()
							secondCanceled.Store(true)
						}
						return mcp.NewToolResultText("synthetic-finished"), nil
					},
				),
			)
			handler := transportProbeWrap(m, sink)
			doneFirst, doneSecond := make(chan transportProbeReply, 1), make(chan transportProbeReply, 1)
			call := func(id json.RawMessage, tag string) transportProbeReply {
				return transportProbeServe(handler, transportProbeEnvelope("tools/call", id,
					map[string]any{"name": "search_knowledge", "arguments": map[string]any{"tag": tag}}), "2025-03-26")
			}
			go func() { doneFirst <- call(json.RawMessage(`0`), "first") }()
			select {
			case <-firstEntered:
			case <-time.After(time.Second):
				t.Fatal("first synthetic handler not entered")
			}
			go func() { doneSecond <- call(secondID, "second") }()
			select {
			case <-secondEntered:
			case <-time.After(time.Second):
				t.Fatal("second synthetic handler not entered")
			}
			cancelReply := transportProbeServe(handler, transportProbeEnvelope("notifications/cancelled", nil,
				map[string]any{"requestId": 0}), "2025-03-26")
			if cancelReply.status != http.StatusAccepted {
				t.Fatal("cancellation notification not accepted")
			}
			select {
			case <-doneSecond:
			case <-time.After(300 * time.Millisecond):
				t.Fatal("source-predicted collision did not cancel second request")
			}
			if !secondCanceled.Load() || firstCanceled.Load() {
				t.Fatal("unexpected synthetic cancellation routing")
			}
			// This is a dependency cancellation-map fixture, not a reconstruction
			// of any production request or of the historical timeout.
			t.Logf("CANCEL_PROBE first_canceled=0 second_canceled=1 original_70s_cause_proven=0")
			release()
			select {
			case reply := <-doneFirst:
				transportProbeRequireFinal(t, reply, json.RawMessage(`0`))
			case <-time.After(300 * time.Millisecond):
				t.Fatal("first request did not drain after release")
			}
			if sink.begins != 2 || sink.records != 2 {
				t.Fatal("synthetic cancellation requests not fully accounted/drained")
			}
		})
	}
	if transportProbeBytes.Load() > 128<<10 {
		t.Fatal("total synthetic request/response body budget exceeded")
	}
	t.Logf("PROBE_BODY_TOTAL bytes=%d budget_bytes=131072", transportProbeBytes.Load())
}
