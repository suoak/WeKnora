package mcpserver

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/require"
)

type cancelSpySession struct {
	personalHTTPSession
	sampling, roots, elicitation int
	sampleResult                 mcp.CreateMessageResult
	rootResult                   mcp.ListRootsResult
	elicitResult                 mcp.ElicitationResult
}

func (s *cancelSpySession) RequestSampling(
	context.Context,
	mcp.CreateMessageRequest,
) (*mcp.CreateMessageResult, error) {
	s.sampling++
	return &s.sampleResult, nil
}

func (s *cancelSpySession) ListRoots(context.Context, mcp.ListRootsRequest) (*mcp.ListRootsResult, error) {
	s.roots++
	return &s.rootResult, nil
}

func (s *cancelSpySession) RequestElicitation(context.Context, mcp.ElicitationRequest) (*mcp.ElicitationResult, error) {
	s.elicitation++
	return &s.elicitResult, nil
}

type cancelUnknownSession struct {
	*cancelSpySession
	id string
}

func (s *cancelUnknownSession) SessionID() string      { return s.id }
func (*cancelUnknownSession) UnexpectedSDKCapability() {}

type cancelMinimalSession struct{ server.ClientSession }

func cancelFixCaptureSession(t *testing.T) (*personalCancelTransport, personalHTTPSession) {
	t.Helper()
	captured := make(chan personalHTTPSession, 1)
	_, transport, handler := cancelFixFixture(
		func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			view, ok := server.ClientSessionFromContext(ctx).(*personalSessionView)
			if !ok {
				return nil, errPersonalCancelBinding
			}
			captured <- view.personalHTTPSession
			return mcp.NewToolResultText("synthetic"), nil
		},
	)
	reply := cancelFixServe(handler, cancelFixActor("synthetic", 1, false), "tools/call", json.RawMessage(`0`),
		map[string]any{"name": "search_knowledge", "arguments": map[string]any{}})
	transportProbeRequireFinal(t, reply, json.RawMessage(`0`))
	select {
	case session := <-captured:
		return transport, session
	case <-time.After(300 * time.Millisecond):
		t.Fatal("real SDK session was not forwarded")
	}
	return nil, nil
}

func TestPersonalCancelSessionAllOptionalInterfacesForward(t *testing.T) {
	_, base := cancelFixCaptureSession(t)
	spy := &cancelSpySession{personalHTTPSession: base}
	view := &personalSessionView{spy, "synthetic-private-ticket"}
	require.True(t, samePersonalSessionMethods(base, view))
	require.True(t, samePersonalSessionMethods(spy, view))
	require.NotEqual(t, base.SessionID(), view.SessionID())
	require.Equal(t, base.NotificationChannel(), view.NotificationChannel())
	view.Initialize()
	require.True(t, base.Initialized())
	view.SetLogLevel(mcp.LoggingLevelError)
	require.Equal(t, mcp.LoggingLevelError, base.GetLogLevel())
	info := mcp.Implementation{Name: "synthetic-client", Version: "1"}
	view.SetClientInfo(info)
	require.Equal(t, info, base.GetClientInfo())
	view.SetClientCapabilities(mcp.ClientCapabilities{})
	require.Equal(t, mcp.ClientCapabilities{}, base.GetClientCapabilities())
	view.SetSessionTools(map[string]server.ServerTool{"synthetic": {}})
	require.Contains(t, base.GetSessionTools(), "synthetic")
	view.SetSessionResources(map[string]server.ServerResource{"synthetic": {}})
	require.Contains(t, base.GetSessionResources(), "synthetic")
	view.SetSessionResourceTemplates(map[string]server.ServerResourceTemplate{"synthetic": {}})
	require.Contains(t, base.GetSessionResourceTemplates(), "synthetic")
	sample, err := view.RequestSampling(context.Background(), mcp.CreateMessageRequest{})
	require.NoError(t, err)
	require.Same(t, &spy.sampleResult, sample)
	roots, err := view.ListRoots(context.Background(), mcp.ListRootsRequest{})
	require.NoError(t, err)
	require.Same(t, &spy.rootResult, roots)
	elicit, err := view.RequestElicitation(context.Background(), mcp.ElicitationRequest{})
	require.NoError(t, err)
	require.Same(t, &spy.elicitResult, elicit)
	require.Equal(t, 1, spy.sampling)
	require.Equal(t, 1, spy.roots)
	require.Equal(t, 1, spy.elicitation)
	// Real notification delivery and StreamableHTTPConfig forwarding are also
	// exercised by TestPersonalCancelIsolationUniqueSDKSessionAndNotifications.
}

func TestPersonalCancelSessionUnknownOrMissingInterfaceFailsClosed(t *testing.T) {
	transport, base := cancelFixCaptureSession(t)
	for _, session := range []server.ClientSession{
		&cancelUnknownSession{&cancelSpySession{personalHTTPSession: base}, "synthetic-target-ticket"},
		&cancelMinimalSession{base},
	} {
		handle, err := transport.owner.cancellations.register(nil, transport, func() {})
		require.NoError(t, err)
		binding := &personalCancelBinding{handle: handle}
		ctx := context.WithValue(cancelFixActor("synthetic", 1, false), personalCancelBindingKey{}, binding)
		ctx = transport.sdk.WithContext(ctx, session)
		ctx = transport.sessionContext(ctx, nil)
		require.False(t, binding.installed)
		require.IsType(t, &personalRejectedSession{}, server.ClientSessionFromContext(ctx))
		require.NotEqual(t, binding.handle.ticket, server.ClientSessionFromContext(ctx).SessionID())
		response := transport.sdk.HandleMessage(ctx, transportProbeEnvelope("tools/call", json.RawMessage(`1`),
			map[string]any{"name": "search_knowledge", "arguments": map[string]any{}}))
		raw, err := json.Marshal(response)
		require.NoError(t, err)
		var result struct {
			Error *struct {
				Code int `json:"code"`
			} `json:"error"`
		}
		require.NoError(t, json.Unmarshal(raw, &result))
		require.NotNil(t, result.Error)
		require.Equal(t, mcp.INVALID_REQUEST, result.Error.Code)
		transport.owner.cancellations.release(handle)
	}
}

func TestPersonalCancelSessionUnknownNotificationCannotUseTargetNamespace(t *testing.T) {
	_, base := cancelFixCaptureSession(t)
	entered, release := make(chan context.Context, 1), make(chan struct{})
	defer close(release)
	owner, transport, handler := cancelFixFixture(
		func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			entered <- ctx
			select {
			case <-ctx.Done():
			case <-release:
			}
			return mcp.NewToolResultText("synthetic"), nil
		},
	)
	actor := cancelFixActor("synthetic", 1, false)
	parent, stop := context.WithTimeout(actor, time.Second)
	defer stop()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = cancelFixServe(
			handler,
			parent,
			"tools/call",
			json.RawMessage(`0`),
			map[string]any{"name": "search_knowledge", "arguments": map[string]any{}},
		)
	}()
	var task context.Context
	select {
	case task = <-entered:
	case <-time.After(300 * time.Millisecond):
		t.Fatal("target not entered")
	}
	a, _ := personalActorForCancellation(actor)
	id, _ := parsePersonalCancelID(json.RawMessage(`0`))
	handle, status := owner.cancellations.lookup(personalCancelKey{a, id})
	require.Equal(t, "unique", status)
	unknown := &cancelUnknownSession{&cancelSpySession{personalHTTPSession: base}, handle.ticket}
	binding := &personalCancelBinding{handle: handle}
	ctx := context.WithValue(actor, personalCancelBindingKey{}, binding)
	ctx = transport.sdk.WithContext(ctx, unknown)
	ctx = transport.sessionContext(ctx, nil)
	_ = transport.sdk.HandleMessage(
		ctx,
		transportProbeEnvelope("notifications/cancelled", nil, map[string]any{"requestId": 0}),
	)
	require.False(t, binding.installed)
	require.NoError(t, task.Err())
	stop()
	select {
	case <-done:
	case <-time.After(300 * time.Millisecond):
		t.Fatal("synthetic target not drained")
	}
}

// Keep the SDK send-only method signature; tests receive only from their
// own channel. The original session supplies every other optional capability.
type cancelNotificationSpy struct {
	personalHTTPSession
	notifications chan mcp.JSONRPCNotification
}

func (s *cancelNotificationSpy) NotificationChannel() chan<- mcp.JSONRPCNotification {
	return s.notifications
}

// Private cancellation namespaces do not become SDK registered-session keys.
// Context notification delivery is supported; by-specific-client lookup must
// continue using an independently registered original session ID.
func TestPersonalCancelSessionAliasMapBoundary(t *testing.T) {
	transport, original := cancelFixCaptureSession(t)
	notifications := make(chan mcp.JSONRPCNotification, 2)
	base := &cancelNotificationSpy{original, notifications}
	require.True(t, samePersonalSessionMethods(original, base))
	ctx := context.Background()
	base.Initialize()
	require.NoError(t, transport.sdk.RegisterSession(ctx, base))
	defer transport.sdk.UnregisterSession(ctx, base.SessionID())
	view := &personalSessionView{base, "synthetic-private-unregistered-alias"}
	require.ErrorIs(t, transport.sdk.SendNotificationToSpecificClient(view.SessionID(), "notifications/progress", nil), server.ErrSessionNotFound)
	require.NoError(t, transport.sdk.SendNotificationToSpecificClient(base.SessionID(), "notifications/progress", nil))
	select {
	case <-notifications:
	case <-time.After(100 * time.Millisecond):
		t.Fatal("registered original session notification missing")
	}
	require.NoError(t, transport.sdk.SendNotificationToClient(transport.sdk.WithContext(ctx, view), "notifications/progress", nil))
	select {
	case <-notifications:
	case <-time.After(100 * time.Millisecond):
		t.Fatal("context view notification missing")
	}
}
