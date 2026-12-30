package service

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/synthesistiming"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

// Vector order: user, membership, list-memberships, tenants, KB, document,
// KB policy, document policy. These are real scope dependencies, not a fake
// ValidateOutput implementation. All mutation/read hooks are synchronized.
type synthesisReadVector [8]int64

func (v synthesisReadVector) sub(b synthesisReadVector) synthesisReadVector {
	for i := range v {
		v[i] -= b[i]
	}
	return v
}

func (v synthesisReadVector) times(n int64) synthesisReadVector {
	for i := range v {
		v[i] *= n
	}
	return v
}

type synthesisGuardReads struct {
	mu      sync.Mutex
	counts  synthesisReadVector
	revoked bool
	changed bool
	docHook func()
}

func (f *synthesisGuardReads) snapshot() synthesisReadVector {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.counts
}

func (f *synthesisGuardReads) GetUserByID(ctx context.Context, _ string) (*types.User, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.counts[0]++
	return &types.User{ID: "timing-user", IsActive: !f.revoked}, nil
}

func (f *synthesisGuardReads) GetMembership(context.Context, string, uint64) (*types.TenantMember, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.counts[1]++
	return &types.TenantMember{
		UserID: "timing-user", TenantID: 1,
		Role: types.TenantRoleViewer, Status: types.TenantMemberStatusActive,
	}, nil
}

func (f *synthesisGuardReads) ListByUser(context.Context, string) ([]*types.TenantMember, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.counts[2]++
	return nil, nil // Current-workspace resolution must never use this reader.
}

func (f *synthesisGuardReads) GetTenantsByIDs(context.Context, []uint64) (map[uint64]*types.Tenant, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.counts[3]++
	return map[uint64]*types.Tenant{1: {ID: 1, Status: "active"}}, nil
}

func (f *synthesisGuardReads) GetKnowledgeBaseByIDOnly(context.Context, string) (*types.KnowledgeBase, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.counts[4]++
	return &types.KnowledgeBase{
		ID: "timing-kb", TenantID: 1, Type: types.KnowledgeBaseTypeDocument,
		IndexingStrategy: types.DefaultIndexingStrategy(),
	}, nil
}

func (f *synthesisGuardReads) GetKnowledgeByIDOnly(_ context.Context, id string) (*types.Knowledge, error) {
	f.mu.Lock()
	f.counts[5]++
	hook, changed := f.docHook, f.changed
	f.docHook = nil
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	stamp := time.Unix(100, 0)
	if changed && id == "uncited" {
		stamp = stamp.Add(time.Second)
	}
	return &types.Knowledge{ID: id, TenantID: 1, KnowledgeBaseID: "timing-kb", UpdatedAt: stamp}, nil
}

func (f *synthesisGuardReads) CheckKnowledgeBaseRead(context.Context, types.Caller, *types.KnowledgeBase) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.counts[6]++
	return nil
}

func (f *synthesisGuardReads) ResolveDocuments(context.Context, types.Caller,
	*types.KnowledgeBase,
) (access.WebDocumentSelection, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.counts[7]++
	return access.WebDocumentSelection{Mode: access.WebDocumentsInherit}, nil
}

func synthesisGuardScope(t *testing.T) (context.Context, *access.WebKnowledgeReadScope, *synthesisGuardReads) {
	t.Helper()
	f := &synthesisGuardReads{}
	root := types.WithCaller(t.Context(), types.Caller{
		UserID: "timing-user", TenantID: 1, Role: types.TenantRoleViewer,
	})
	root = types.WithPrincipal(root, types.Principal{Type: types.PrincipalWebUser, ID: "timing-user"})
	root = types.WithExecutionTenant(root, 1)
	resolver := access.NewWebWorkspaceAccessResolver(f, f, f)
	ws, err := resolver.Resolve(root, &types.KnowledgeScope{Mode: types.KnowledgeScopeModeCurrentWorkspace})
	require.NoError(t, err)
	root, err = ws.Context(root)
	require.NoError(t, err)
	kb, err := f.GetKnowledgeBaseByIDOnly(root, "timing-kb")
	require.NoError(t, err)
	scope, err := access.NewWebKnowledgeReadScope(root, ws, []*types.KnowledgeBase{kb}, f, f, f)
	require.NoError(t, err)
	for _, id := range []string{"cited", "uncited"} {
		doc, err := f.GetKnowledgeByIDOnly(root, id)
		require.NoError(t, err)
		require.NoError(t, scope.CheckDocument(root, doc))
	}
	root, err = scope.Context(root)
	require.NoError(t, err)
	return root, scope, f
}

type synthesisGuardProvider struct {
	frames []types.StreamResponse
	open   func()
	before func(context.Context)
	sent   chan struct{}
}

func (*synthesisGuardProvider) GetModelName() string { return "timing-fixture" }
func (*synthesisGuardProvider) GetModelID() string   { return "timing-fixture" }
func (*synthesisGuardProvider) Chat(context.Context, []chat.Message, *chat.ChatOptions) (*types.ChatResponse, error) {
	panic("unexpected non-stream model call")
}

func (p *synthesisGuardProvider) ChatStream(ctx context.Context, _ []chat.Message,
	_ *chat.ChatOptions,
) (<-chan types.StreamResponse, error) {
	if p.open != nil {
		p.open()
	}
	out := make(chan types.StreamResponse)
	go func() {
		defer close(out)
		if p.before != nil {
			p.before(ctx)
		}
		for _, frame := range p.frames {
			select {
			case <-ctx.Done():
				return
			case out <- frame:
			}
			if p.sent != nil {
				p.sent <- struct{}{}
			}
		}
	}()
	return out, nil
}

func synthesisSixFrames() []types.StreamResponse {
	return []types.StreamResponse{
		{ResponseType: types.ResponseTypeAnswer, Content: "one"},
		{ResponseType: types.ResponseTypeAnswer, Content: "two"},
		{ResponseType: types.ResponseTypeAnswer, Content: "three"},
		{ResponseType: types.ResponseTypeAnswer, Content: "four"},
		{ResponseType: types.ResponseTypeAnswer, Usage: &types.TokenUsage{TotalTokens: 9}},
		{ResponseType: types.ResponseTypeAnswer, Done: true, FinishReason: "stop"},
	}
}

func TestSynthesisTimingGuardSixFramesAndReadVector(t *testing.T) {
	ctx, scope, reads := synthesisGuardScope(t)
	init := reads.snapshot()
	_, strict, err := access.WebKnowledgeReadScopeFromContext(ctx)
	require.True(t, strict)
	require.NoError(t, err)
	lookup := reads.snapshot().sub(init)
	before := reads.snapshot()
	require.NoError(t, scope.ValidateOutput(ctx))
	validation := reads.snapshot().sub(before)
	// Independent source derivation: two namespace rechecks, one selection
	// and two documents, each with one KB recheck; policy adds a second KB
	// lookup per selection/document. Scope extraction adds one namespace read.
	wantLookup := synthesisReadVector{1, 1, 0, 1, 0, 0, 0, 0}
	wantValidation := synthesisReadVector{5, 5, 0, 5, 6, 2, 3, 3}
	wantGuard := synthesisReadVector{6, 6, 0, 6, 6, 2, 3, 3}
	ctx, timing := synthesistiming.Begin(ctx)
	before = reads.snapshot()
	frames := synthesisSixFrames()
	guard := &webKnowledgeGuardedChat{inner: &synthesisGuardProvider{frames: frames}}
	out, err := guard.ChatStream(ctx, nil, nil)
	require.NoError(t, err)
	var got []types.StreamResponse
	for frame := range out {
		got = append(got, frame)
	}
	flow := reads.snapshot().sub(before)
	fields := timing.Close(false, false)
	t.Logf("init=%v lookup=%v single_validate=%v flow=%v timing=%v", init, lookup, validation, flow, fields)
	require.Equal(t, wantLookup, lookup)
	require.Equal(t, wantValidation, validation)
	require.Equal(t, wantGuard.times(int64(1+len(frames))), flow)
	require.Equal(t, frames, got)
	require.Equal(t, int64(1), fields["guard_validate_entry_finished"])
	require.Equal(t, int64(6), fields["guard_validate_frame_finished"])
	require.Equal(t, int64(7), fields["guard_scope_finished"])
	require.Equal(t, int64(6), fields["guard_send_finished"])
	require.Equal(t, int64(1), fields["guard_stream_finished"])
}

func TestSynthesisTimingGuardBlockedSegments(t *testing.T) {
	for _, kind := range []string{"upstream_receive", "authorization", "out_send"} {
		t.Run(kind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, _, reads := synthesisGuardScope(t)
				ctx, timing := synthesistiming.Begin(ctx)
				entered, release := make(chan struct{}), make(chan struct{})
				provider := &synthesisGuardProvider{frames: synthesisSixFrames(), sent: make(chan struct{}, 6)}
				switch kind {
				case "upstream_receive":
					provider.before = func(context.Context) { close(entered); <-release }
				case "authorization":
					provider.open = func() {
						reads.mu.Lock()
						reads.docHook = func() { close(entered); <-release }
						reads.mu.Unlock()
					}
				}
				out, err := (&webKnowledgeGuardedChat{inner: provider}).ChatStream(ctx, nil, nil)
				require.NoError(t, err)
				if kind == "out_send" {
					<-provider.sent
					<-provider.sent
				} else {
					<-entered
				}
				synctest.Wait()
				time.Sleep(17 * time.Millisecond) // Virtual clock; all workers are held by the gates.
				close(release)
				frameCount := 0
				for range out {
					frameCount++
				}
				synctest.Wait()
				fields := timing.Close(false, false)
				t.Logf("segment=%s timing=%v", kind, fields)
				require.Equal(t, len(provider.frames), frameCount)
				want := map[string]string{
					"upstream_receive": "guard_receive", "authorization": "guard_validate_frame",
					"out_send": "guard_send",
				}[kind]
				require.Equal(t, int64(17*time.Millisecond), fields[want+"_total_ns"])
				require.Equal(t, int64(17*time.Millisecond), fields[want+"_max_ns"])
				require.Equal(t, int64(6), fields["guard_validate_frame_finished"])
				require.Equal(t, true, fields["timing_complete"])
			})
		})
	}
}

func TestSynthesisTimingGuardWithoutFinalContext(t *testing.T) {
	ctx, _, reads := synthesisGuardScope(t)
	before := reads.snapshot()
	frames := synthesisSixFrames()
	out, err := (&webKnowledgeGuardedChat{inner: &synthesisGuardProvider{frames: frames}}).ChatStream(ctx, nil, nil)
	require.NoError(t, err)
	var got []types.StreamResponse
	for frame := range out {
		got = append(got, frame)
	}
	flow := reads.snapshot().sub(before)
	t.Logf("ordinary guard reads=%v", flow)
	require.Equal(t, frames, got)
	require.Equal(t, (synthesisReadVector{6, 6, 0, 6, 6, 2, 3, 3}).times(7), flow)
	_, fresh := synthesistiming.Begin(ctx)
	require.Equal(t, int64(0), fresh.Close(false, false)["guard_validate_frame_started"])
}

func TestSynthesisTimingGuardRevokeVersionAndCancel(t *testing.T) {
	for _, kind := range []string{"revoke", "uncited_version", "cancel", "entry_denied"} {
		t.Run(kind, func(t *testing.T) {
			ctx, _, reads := synthesisGuardScope(t)
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			ctx, timing := synthesistiming.Begin(ctx)
			if kind == "entry_denied" {
				reads.revoked = true // No reader goroutine exists yet.
			}
			provider := &synthesisGuardProvider{frames: synthesisSixFrames(), open: func() {
				reads.mu.Lock()
				reads.revoked, reads.changed = kind == "revoke", kind == "uncited_version"
				reads.mu.Unlock()
				if kind == "cancel" {
					cancel()
				}
			}}
			out, err := (&webKnowledgeGuardedChat{inner: provider}).ChatStream(ctx, nil, nil)
			if kind == "entry_denied" {
				require.ErrorIs(t, err, access.ErrForbidden)
				require.Nil(t, out)
			} else {
				require.NoError(t, err)
				for frame := range out {
					require.Equal(t, types.ResponseTypeError, frame.ResponseType)
					require.NotContains(t, frame.Content, "one")
				}
			}
			fields := timing.Close(true, false)
			t.Logf("branch=%s timing=%v", kind, fields)
			require.Equal(t, true, fields["failed"])
			require.Equal(t, int64(1), fields["guard_stream_failed"])
			require.Equal(t, int64(0), fields["publication_started"])
			if kind == "uncited_version" {
				require.Equal(t, int64(1), fields["guard_validate_frame_failed"])
			}
		})
	}
}
