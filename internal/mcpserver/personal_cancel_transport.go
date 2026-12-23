package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"reflect"

	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/mark3labs/mcp-go/server"
)

// The pinned streamable session implements all of these. Embedding only
// ClientSession would silently hide optional interfaces used by notifications,
// tool catalogs, client attribution, sampling and streaming upgrades.
type personalHTTPSession interface {
	server.ClientSession
	server.SessionWithLogging
	server.SessionWithTools
	server.SessionWithResources
	server.SessionWithResourceTemplates
	server.SessionWithClientInfo
	server.SessionWithElicitation
	server.SessionWithRoots
	server.SessionWithSampling
	server.SessionWithStreamableHTTPConfig
}

type personalSessionView struct {
	personalHTTPSession
	ticket string
}

func (s *personalSessionView) SessionID() string { return s.ticket }

type personalRejectedSession struct{ server.ClientSession }

func (*personalRejectedSession) SessionID() string {
	return "personal-cancel-rejected-no-active-request"
}

type (
	personalCancelBindingKey struct{}
	personalCancelBinding    struct {
		handle    *personalCancelHandle
		installed bool
	}
)

type personalCancelTransport struct {
	owner *PersonalServer
	sdk   *server.MCPServer
	raw   http.Handler
}

func samePersonalSessionMethods(base, view any) bool {
	l, r := reflect.TypeOf(base), reflect.TypeOf(view)
	if l == nil || r == nil || l.NumMethod() != r.NumMethod() {
		return false
	}
	for i := 0; i < l.NumMethod(); i++ {
		lm := l.Method(i)
		rm, ok := r.MethodByName(lm.Name)
		if !ok || lm.Type.NumIn() != rm.Type.NumIn() || lm.Type.NumOut() != rm.Type.NumOut() ||
			lm.Type.IsVariadic() != rm.Type.IsVariadic() {
			return false
		}
		for j := 1; j < lm.Type.NumIn(); j++ {
			if lm.Type.In(j) != rm.Type.In(j) {
				return false
			}
		}
		for j := 0; j < lm.Type.NumOut(); j++ {
			if lm.Type.Out(j) != rm.Type.Out(j) {
				return false
			}
		}
	}
	return true
}

func (s *PersonalServer) newCancellationTransport(m *server.MCPServer) http.Handler {
	transport := &personalCancelTransport{owner: s, sdk: m}
	hooks := m.GetHooks()
	if hooks == nil {
		hooks = &server.Hooks{}
		server.WithHooks(hooks)(m)
	}
	hooks.AddOnRequestInitialization(func(ctx context.Context, _ any, _ any) error {
		if binding, ok := ctx.Value(personalCancelBindingKey{}).(*personalCancelBinding); ok &&
			(!binding.installed || binding.handle == nil || binding.handle.transport != transport) {
			return errPersonalCancelBinding
		}
		return nil
	})
	transport.raw = server.NewStreamableHTTPServer(m, server.WithStateLess(true),
		server.WithHTTPContextFunc(transport.sessionContext))
	return transport
}

func (t *personalCancelTransport) sessionContext(ctx context.Context, _ *http.Request) context.Context {
	binding, ok := ctx.Value(personalCancelBindingKey{}).(*personalCancelBinding)
	if !ok {
		return ctx
	}
	base := server.ClientSessionFromContext(ctx)
	full, supported := base.(personalHTTPSession)
	actorMatches := true
	if binding.handle != nil && binding.handle.key != nil {
		actor, authenticated := personalActorForCancellation(ctx)
		actorMatches = authenticated && actor == binding.handle.key.actor
	}
	if binding.handle != nil && binding.handle.transport == t && actorMatches && supported &&
		t.owner.cancellations.ownsActive(binding.handle) {
		view := &personalSessionView{full, binding.handle.ticket}
		if samePersonalSessionMethods(base, view) {
			binding.installed = true
			return t.sdk.WithContext(ctx, view)
		}
	}
	// No shared-namespace fallback. The hook denies requests before execution;
	// a notification cannot find any active request in the quarantine namespace.
	return t.sdk.WithContext(ctx, &personalRejectedSession{base})
}

func personalActorForCancellation(ctx context.Context) (personalCancelActor, bool) {
	principal, ok := ctx.Value(types.PrincipalContextKey).(types.Principal)
	principal = principal.Normalize()
	if !ok || principal.Type != types.PrincipalWebUser || !principal.Valid() {
		return personalCancelActor{}, false
	}
	scope, _ := types.TenantAPIKeyScopeFromContext(ctx)
	return personalCancelActor{principal.Type, principal.ID, scope.KeyID, logger.IsolatedPersonalPayload(ctx)}, true
}

func (t *personalCancelTransport) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if t.owner == nil || t.owner.cancellations == nil {
		http.Error(w, "personal MCP transport unavailable", http.StatusServiceUnavailable)
		return
	}
	if r.Method != http.MethodPost {
		t.raw.ServeHTTP(w, r)
		return
	}
	// Both public paths already impose their original1MiB/12MiB limits. Preserve
	// the reader/closer and original bytes; this independent ceiling protects
	// internal test callers without accepting anything rejected by the outer path.
	original := r.Body
	body, err := io.ReadAll(io.LimitReader(original, (12<<20)+1))
	r.Body = usageReplayBody{Reader: io.MultiReader(bytes.NewReader(body), original), Closer: original}
	if err != nil || len(body) > 12<<20 {
		http.Error(w, "invalid personal MCP request", http.StatusRequestEntityTooLarge)
		return
	}
	var envelope struct {
		Method string          `json:"method"`
		ID     json.RawMessage `json:"id"`
		Params struct {
			RequestID json.RawMessage `json:"requestId"`
		} `json:"params"`
	}
	if json.Unmarshal(body, &envelope) != nil {
		t.raw.ServeHTTP(w, r)
		return
	}
	actor, authenticated := personalActorForCancellation(r.Context())
	notification := len(envelope.ID) == 0 || bytes.Equal(bytes.TrimSpace(envelope.ID), []byte("null"))
	if notification && envelope.Method == "notifications/cancelled" {
		if !authenticated {
			http.Error(w, "personal MCP authentication required", http.StatusUnauthorized)
			return
		}
		id, valid := parsePersonalCancelID(envelope.Params.RequestID)
		if !valid {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		handle, outcome := t.owner.cancellations.lookup(personalCancelKey{actor, id})
		if outcome != "unique" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		binding := &personalCancelBinding{handle: handle}
		r = r.WithContext(context.WithValue(r.Context(), personalCancelBindingKey{}, binding))
		handle.transport.raw.ServeHTTP(w, r)
		return
	}
	if notification {
		t.raw.ServeHTTP(w, r)
		return
	}
	var key *personalCancelKey
	if id, valid := parsePersonalCancelID(envelope.ID); authenticated && valid {
		key = &personalCancelKey{actor, id}
	}
	ctx, stop := context.WithCancel(r.Context())
	handle, err := t.owner.cancellations.register(key, t, stop)
	if err != nil {
		stop()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0", "id": envelope.ID,
			"error": map[string]any{"code": -32603, "message": "personal MCP transport unavailable"},
		})
		return
	}
	defer func() { stop(); t.owner.cancellations.release(handle) }()
	ctx = context.WithValue(ctx, personalCancelBindingKey{}, &personalCancelBinding{handle: handle})
	t.raw.ServeHTTP(w, r.WithContext(ctx))
}

// ClosePersonalCancellationRequests rejects new RPC registrations and drains
// owned active requests. It changes no source/authorization facts or budgets.
func (s *PersonalServer) ClosePersonalCancellationRequests(ctx context.Context) error {
	if s == nil || s.cancellations == nil {
		return nil
	}
	return s.cancellations.close(ctx)
}
