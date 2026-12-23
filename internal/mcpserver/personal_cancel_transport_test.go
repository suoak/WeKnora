package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/require"
)

type cancelFixProtocolKey struct{}

func cancelFixActor(user string, key uint64, isolated bool) context.Context {
	ctx := types.WithPrincipal(context.Background(), types.Principal{Type: types.PrincipalWebUser, ID: user})
	ctx = types.WithTenantAPIKeyScope(ctx, types.TenantAPIKeyScope{KeyID: key})
	if isolated {
		ctx = logger.WithIsolatedPersonalPayload(ctx)
	}
	return ctx
}

func cancelFixServe(
	handler http.Handler,
	ctx context.Context,
	method string,
	id json.RawMessage,
	params any,
) transportProbeReply {
	body := transportProbeEnvelope(method, id, params)
	request := httptest.NewRequest(http.MethodPost, personalPath, bytes.NewReader(body)).WithContext(ctx)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	request.Header.Set("MCP-Session-ID", "untrusted-does-not-select-a-request")
	if version, ok := ctx.Value(cancelFixProtocolKey{}).(string); ok {
		request.Header.Set("MCP-Protocol-Version", version)
	}
	writer := &transportProbeWriter{ResponseRecorder: httptest.NewRecorder()}
	handler.ServeHTTP(writer, request)
	return transportProbeReply{
		writer.Code,
		writer.Header().Get("Content-Type"),
		append([]byte(nil), writer.Body.Bytes()...),
		writer.flushes,
	}
}

func cancelFixFixture(handler server.ToolHandlerFunc) (*PersonalServer, *personalCancelTransport, http.Handler) {
	owner := NewPersonalServer(false, nil)
	m := server.NewMCPServer("synthetic-isolation", "1")
	sink := &transportProbeSink{}
	m.AddTool(mcp.NewTool("search_knowledge", mcp.WithString("tag")), observeTool(sink, "go_personal", handler))
	transport := owner.newCancellationTransport(m).(*personalCancelTransport)
	wrapped := observeHTTP(sink, "go_personal", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		var envelope struct {
			ID json.RawMessage `json:"id"`
		}
		_ = json.Unmarshal(body, &envelope)
		response := newPersonalRPCResponse(w, envelope.ID)
		defer response.finish(r.Context())
		transport.ServeHTTP(response, r)
	}))
	return owner, transport, wrapped
}

type cancelFixTask struct {
	entered chan struct{}
	release chan struct{}
	result  chan transportProbeReply
	ctx     context.Context
}

func newCancelFixTask() *cancelFixTask {
	return &cancelFixTask{
		entered: make(chan struct{}),
		release: make(chan struct{}),
		result:  make(chan transportProbeReply, 1),
	}
}

func cancelFixRunTasks(t *testing.T, firstActor, secondActor context.Context, secondID json.RawMessage,
	cancelActor context.Context, cancelID json.RawMessage, wantFirst, wantSecond bool,
) {
	t.Helper()
	first, second := newCancelFixTask(), newCancelFixTask()
	var release sync.Once
	finish := func() { release.Do(func() { close(first.release); close(second.release) }) }
	defer finish()
	owner, _, handler := cancelFixFixture(
		func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			task := first
			if request.GetString("tag", "") == "second" {
				task = second
			}
			task.ctx = ctx
			close(task.entered)
			select {
			case <-ctx.Done():
			case <-task.release:
			}
			return mcp.NewToolResultText("synthetic-only"), nil
		},
	)
	ctxA, stopA := context.WithTimeout(firstActor, time.Second)
	defer stopA()
	ctxB, stopB := context.WithTimeout(secondActor, time.Second)
	defer stopB()
	go func() {
		first.result <- cancelFixServe(handler, ctxA, "tools/call", json.RawMessage(`0`), map[string]any{"name": "search_knowledge", "arguments": map[string]any{"tag": "first"}})
	}()
	select {
	case <-first.entered:
	case <-time.After(300 * time.Millisecond):
		t.Fatal("first synthetic task not entered")
	}
	go func() {
		second.result <- cancelFixServe(handler, ctxB, "tools/call", secondID, map[string]any{"name": "search_knowledge", "arguments": map[string]any{"tag": "second"}})
	}()
	select {
	case <-second.entered:
	case <-time.After(300 * time.Millisecond):
		t.Fatal("second synthetic task not entered")
	}
	reply := cancelFixServe(handler, cancelActor, "notifications/cancelled", nil, map[string]any{"requestId": cancelID})
	if cancelActor.Value(types.PrincipalContextKey) == nil {
		require.Equal(t, http.StatusUnauthorized, reply.status)
	} else {
		require.Equal(t, http.StatusAccepted, reply.status)
	}
	require.Equal(t, wantFirst, errors.Is(first.ctx.Err(), context.Canceled))
	require.Equal(t, wantSecond, errors.Is(second.ctx.Err(), context.Canceled))
	finish()
	select {
	case result := <-first.result:
		transportProbeRequireFinal(t, result, json.RawMessage(`0`))
	case <-time.After(300 * time.Millisecond):
		t.Fatal("first task not drained")
	}
	select {
	case result := <-second.result:
		transportProbeRequireFinal(t, result, secondID)
	case <-time.After(300 * time.Millisecond):
		t.Fatal("second task not drained")
	}
	owner.cancellations.mu.Lock()
	remaining := len(owner.cancellations.active)
	owner.cancellations.mu.Unlock()
	require.Zero(t, remaining)
}

func TestPersonalCancelIsolationActorTypeAndAmbiguous(t *testing.T) {
	a, b := cancelFixActor("synthetic-a", 1, false), cancelFixActor("synthetic-b", 2, false)
	t.Run("actor-owner", func(t *testing.T) {
		cancelFixRunTasks(t, a, b, json.RawMessage(`0`), a, json.RawMessage(`0`), true, false)
	})
	t.Run("other-owner", func(t *testing.T) {
		cancelFixRunTasks(t, a, b, json.RawMessage(`0`), b, json.RawMessage(`0`), false, true)
	})
	t.Run("number-not-string", func(t *testing.T) {
		cancelFixRunTasks(t, a, a, json.RawMessage(`"0"`), a, json.RawMessage(`0`), true, false)
	})
	t.Run("string-not-number", func(t *testing.T) {
		cancelFixRunTasks(t, a, a, json.RawMessage(`"0"`), a, json.RawMessage(`"0"`), false, true)
	})
	t.Run("same-actor-same-typed-id-ambiguous", func(t *testing.T) {
		cancelFixRunTasks(t, a, a, json.RawMessage(`0`), a, json.RawMessage(`0`), false, false)
	})
	t.Run("unknown-actor", func(t *testing.T) {
		cancelFixRunTasks(
			t,
			a,
			b,
			json.RawMessage(`0`),
			cancelFixActor("unknown", 3, false),
			json.RawMessage(`0`),
			false,
			false,
		)
	})
	t.Run("different-key-same-user", func(t *testing.T) {
		cancelFixRunTasks(
			t,
			a,
			a,
			json.RawMessage(`1`),
			cancelFixActor("synthetic-a", 99, false),
			json.RawMessage(`0`),
			false,
			false,
		)
	})
	t.Run("isolated-policy-fence", func(t *testing.T) {
		cancelFixRunTasks(
			t,
			a,
			a,
			json.RawMessage(`1`),
			cancelFixActor("synthetic-a", 1, true),
			json.RawMessage(`0`),
			false,
			false,
		)
	})
	t.Run("null-is-not-numeric-zero", func(t *testing.T) {
		cancelFixRunTasks(t, a, b, json.RawMessage(`0`), a, json.RawMessage(`null`), false, false)
	})
	t.Run("unauthenticated", func(t *testing.T) {
		cancelFixRunTasks(t, a, b, json.RawMessage(`0`), context.Background(), json.RawMessage(`0`), false, false)
	})
}

func TestPersonalCancelIsolationUniqueSDKSessionAndNotifications(t *testing.T) {
	for _, version := range []string{"2024-11-05", "2025-03-26", "2025-06-18", "2025-11-25"} {
		for _, progress := range []bool{false, true} {
			t.Run(version+map[bool]string{false: "/json", true: "/sse"}[progress], func(t *testing.T) {
				owner, _, handler := cancelFixFixture(
					func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
						session := server.ClientSessionFromContext(ctx)
						view, ok := session.(*personalSessionView)
						if !ok || !samePersonalSessionMethods(view.personalHTTPSession, view) {
							return nil, errPersonalCancelBinding
						}
						if progress {
							session.Initialize()
							if err := server.ServerFromContext(ctx).SendNotificationToClient(ctx, "notifications/progress", map[string]any{"progressToken": 1, "progress": 1}); err != nil {
								return nil, err
							}
							// Allow the real SDK notification pump to flush before final return.
							time.Sleep(5 * time.Millisecond)
						}
						return mcp.NewToolResultText("synthetic-only"), nil
					},
				)
				actor := context.WithValue(cancelFixActor("synthetic", 1, false), cancelFixProtocolKey{}, version)
				initial := cancelFixServe(
					handler,
					actor,
					"initialize",
					json.RawMessage(`0`),
					map[string]any{
						"protocolVersion": version,
						"capabilities":    map[string]any{},
						"clientInfo":      map[string]any{"name": "synthetic", "version": "1"},
					},
				)
				transportProbeRequireFinal(t, initial, json.RawMessage(`0`))
				reply := cancelFixServe(
					handler,
					actor,
					"tools/call",
					json.RawMessage(`"0"`),
					map[string]any{"name": "search_knowledge", "arguments": map[string]any{}},
				)
				count := transportProbeRequireFinal(t, reply, json.RawMessage(`"0"`))
				if progress {
					require.Equal(t, 1, count)
					require.Positive(t, reply.flushes)
				} else {
					require.Zero(t, count)
				}
				require.NoError(t, owner.ClosePersonalCancellationRequests(context.Background()))
			})
		}
	}
}

func TestPersonalCancelIsolationHTTPParentCancellationAndClose(t *testing.T) {
	for _, shutdown := range []bool{false, true} {
		t.Run(map[bool]string{false: "http-context", true: "registry-close"}[shutdown], func(t *testing.T) {
			entered := make(chan struct{})
			var canceled atomic.Bool
			owner, _, handler := cancelFixFixture(
				func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					close(entered)
					<-ctx.Done()
					canceled.Store(errors.Is(ctx.Err(), context.Canceled))
					return mcp.NewToolResultText("synthetic"), nil
				},
			)
			ctx, stop := context.WithCancel(cancelFixActor("synthetic", 1, false))
			defer stop()
			done := make(chan struct{})
			go func() {
				defer close(done)
				_ = cancelFixServe(
					handler,
					ctx,
					"tools/call",
					json.RawMessage(`0`),
					map[string]any{"name": "search_knowledge", "arguments": map[string]any{}},
				)
			}()
			select {
			case <-entered:
			case <-time.After(300 * time.Millisecond):
				t.Fatal("synthetic not entered")
			}
			if shutdown {
				closeCtx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				require.NoError(t, owner.ClosePersonalCancellationRequests(closeCtx))
			} else {
				stop()
			}
			select {
			case <-done:
			case <-time.After(300 * time.Millisecond):
				t.Fatal("canceled HTTP request not drained")
			}
			require.True(t, canceled.Load())
		})
	}
}

func TestPersonalCancelIsolationAuthBeforeRegistry(t *testing.T) {
	for _, mode := range []string{"missing-principal", "revoked-key", "wrong-owner"} {
		t.Run(mode, func(t *testing.T) {
			s, store, ctx := selectedMCPFixture()
			var invoked atomic.Bool
			m := server.NewMCPServer("synthetic", "1")
			m.AddTool(
				mcp.NewTool("search_knowledge"),
				func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					invoked.Store(true)
					return mcp.NewToolResultText("synthetic"), nil
				},
			)
			s.handler = s.newCancellationTransport(m)
			if mode == "missing-principal" {
				ctx = context.Background()
			}
			if mode == "revoked-key" {
				store.revoked = true
			}
			if mode == "wrong-owner" {
				ctx = types.WithPrincipal(ctx, types.Principal{Type: types.PrincipalWebUser, ID: "other"})
			}
			reply := cancelFixServe(s.Handler(), ctx, "notifications/cancelled", nil, map[string]any{"requestId": 0})
			require.GreaterOrEqual(t, reply.status, 400)
			require.False(t, invoked.Load())
			require.Empty(t, s.cancellations.active)
			require.Zero(t, s.cancellations.next, "auth denial must precede SDK registration/binding")
		})
	}
}

func TestPersonalCancelIsolationDeadlineKeepsOriginalTimeoutResponse(t *testing.T) {
	_, _, handler := cancelFixFixture(func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		<-ctx.Done()
		return mcp.NewToolResultError("synthetic-cancelled"), nil
	})
	ctx, stop := context.WithTimeout(cancelFixActor("synthetic", 1, false), 20*time.Millisecond)
	defer stop()
	reply := cancelFixServe(
		handler,
		ctx,
		"tools/call",
		json.RawMessage(`0`),
		map[string]any{"name": "search_knowledge", "arguments": map[string]any{}},
	)
	require.Equal(t, http.StatusGatewayTimeout, reply.status)
	requirePersonalTimeout(t, string(reply.body), `0`)
}

func TestPersonalCancelIsolationRoutesToOriginalSDK(t *testing.T) {
	owner := NewPersonalServer(false, nil)
	entered := make(chan context.Context, 1)
	release := make(chan struct{})
	defer close(release)
	firstSDK := server.NewMCPServer("synthetic-first", "1")
	firstSDK.AddTool(
		mcp.NewTool("search_knowledge"),
		func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			entered <- ctx
			select {
			case <-ctx.Done():
			case <-release:
			}
			return mcp.NewToolResultText("synthetic"), nil
		},
	)
	first := owner.newCancellationTransport(firstSDK)
	second := owner.newCancellationTransport(server.NewMCPServer("synthetic-second", "1"))
	actor := cancelFixActor("synthetic", 1, false)
	ctx, stop := context.WithTimeout(actor, time.Second)
	defer stop()
	done := make(chan transportProbeReply, 1)
	go func() {
		done <- cancelFixServe(first, ctx, "tools/call", json.RawMessage(`0`), map[string]any{"name": "search_knowledge", "arguments": map[string]any{}})
	}()
	var task context.Context
	select {
	case task = <-entered:
	case <-time.After(300 * time.Millisecond):
		t.Fatal("target SDK task did not start")
	}
	reply := cancelFixServe(second, actor, "notifications/cancelled", nil, map[string]any{"requestId": 0})
	require.Equal(t, http.StatusAccepted, reply.status)
	require.ErrorIs(t, task.Err(), context.Canceled)
	select {
	case reply := <-done:
		transportProbeRequireFinal(t, reply, json.RawMessage(`0`))
	case <-time.After(300 * time.Millisecond):
		t.Fatal("original SDK task not drained")
	}
}

func TestPersonalCancelIsolationDuplicateCompletesThenUniqueCanCancel(t *testing.T) {
	first, second := newCancelFixTask(), newCancelFixTask()
	var closeA, closeB sync.Once
	releaseA := func() { closeA.Do(func() { close(first.release) }) }
	releaseB := func() { closeB.Do(func() { close(second.release) }) }
	defer releaseA()
	defer releaseB()
	owner, _, handler := cancelFixFixture(
		func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			task := first
			if request.GetString("tag", "") == "second" {
				task = second
			}
			task.ctx = ctx
			close(task.entered)
			select {
			case <-ctx.Done():
			case <-task.release:
			}
			return mcp.NewToolResultText("synthetic"), nil
		},
	)
	actor := cancelFixActor("synthetic", 1, false)
	ctx, stop := context.WithTimeout(actor, time.Second)
	defer stop()
	call := func(task *cancelFixTask, tag string) {
		task.result <- cancelFixServe(handler, ctx, "tools/call", json.RawMessage(`0`), map[string]any{"name": "search_knowledge", "arguments": map[string]any{"tag": tag}})
	}
	go call(first, "first")
	select {
	case <-first.entered:
	case <-time.After(300 * time.Millisecond):
		t.Fatal("first task not started")
	}
	go call(second, "second")
	select {
	case <-second.entered:
	case <-time.After(300 * time.Millisecond):
		t.Fatal("second task not started")
	}
	_ = cancelFixServe(handler, actor, "notifications/cancelled", nil, map[string]any{"requestId": 0})
	require.NoError(t, first.ctx.Err())
	require.NoError(t, second.ctx.Err())
	releaseA()
	select {
	case <-first.result:
	case <-time.After(300 * time.Millisecond):
		t.Fatal("first task did not finish")
	}
	_ = cancelFixServe(handler, actor, "notifications/cancelled", nil, map[string]any{"requestId": 0})
	require.ErrorIs(t, second.ctx.Err(), context.Canceled)
	select {
	case <-second.result:
	case <-time.After(300 * time.Millisecond):
		t.Fatal("remaining task did not drain")
	}
	owner.cancellations.mu.Lock()
	remaining := len(owner.cancellations.active)
	owner.cancellations.mu.Unlock()
	require.Zero(t, remaining)
}

func TestPersonalCancelIsolationNullIDRemainsSDKNotification(t *testing.T) {
	var invoked atomic.Bool
	owner, _, handler := cancelFixFixture(func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		invoked.Store(true)
		return mcp.NewToolResultText("synthetic"), nil
	})
	reply := cancelFixServe(handler, cancelFixActor("synthetic", 1, false), "tools/call", json.RawMessage(`null`), map[string]any{"name": "search_knowledge", "arguments": map[string]any{}})
	require.Equal(t, http.StatusAccepted, reply.status)
	require.Empty(t, reply.body)
	require.False(t, invoked.Load(), "SDK treats null id as notification, never a tools/call request")
	require.Zero(t, owner.cancellations.next)
	require.Empty(t, owner.cancellations.active)
	control := server.NewMCPServer("synthetic-control", "1")
	control.AddTool(mcp.NewTool("search_knowledge"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		invoked.Store(true)
		return mcp.NewToolResultText("synthetic"), nil
	})
	original := cancelFixServe(transportProbeWrap(control, &transportProbeSink{}), cancelFixActor("synthetic", 1, false), "tools/call", json.RawMessage(`null`), map[string]any{"name": "search_knowledge", "arguments": map[string]any{}})
	require.Equal(t, original.status, reply.status)
	require.Equal(t, original.body, reply.body)
	require.False(t, invoked.Load(), "both pinned SDK and candidate leave null-ID tools notification unexecuted")
}
