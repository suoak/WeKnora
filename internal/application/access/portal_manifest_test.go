package access

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

// State-machine tests only. These fakes do not attest PostgreSQL SQL semantics.
type manifestStoreFake struct {
	m             types.PortalKBManifest
	loads, checks int
	err           error
	matched       []string
	t             *testing.T
	barrier       func()
}

func (s *manifestStoreFake) fresh(ctx context.Context) {
	s.t.Helper()
	phase, _ := ctx.Value(portalSnapshotPhaseKey{}).(*portalSnapshotPhase)
	require.Nil(s.t, phase, "a candidate/admission phase must not reach a fresh store call")
	if s.barrier != nil {
		s.barrier()
	}
}

func (s *manifestStoreFake) LoadPortalPublishedManifest(
	ctx context.Context,
	_ types.PortalManifestRequest,
) (*types.PortalKBManifest, error) {
	s.loads++
	s.fresh(ctx)
	if s.err != nil {
		return nil, s.err
	}
	m := s.m
	return &m, nil
}

func (s *manifestStoreFake) CheckPortalManifestDocuments(
	ctx context.Context,
	_ types.PortalManifestRequest,
	ids []string,
) (*types.PortalManifestDocumentCheck, error) {
	s.checks++
	s.fresh(ctx)
	if s.err != nil {
		return nil, s.err
	}
	m := s.m
	matched := append([]string{}, ids...)
	if s.matched != nil {
		matched = append([]string{}, s.matched...)
	}
	return &types.PortalManifestDocumentCheck{Manifest: &m, MatchedIDs: matched}, nil
}

type manifestEmployeeFake struct {
	allowed bool
	err     error
}

func (e *manifestEmployeeFake) IsEnterpriseEmployee(context.Context, string) (bool, error) {
	return e.allowed, e.err
}

type manifestBaseFake struct {
	err   error
	calls int
}

func (b *manifestBaseFake) CheckDocumentReadBase(context.Context, uint64, string, types.DocumentOperation, bool) error {
	b.calls++
	return b.err
}

func manifestFixture(t *testing.T) (context.Context, *PortalManifestReader, *manifestStoreFake) {
	s := &manifestStoreFake{
		t: t,
		m: types.PortalKBManifest{
			Version:          types.PortalPublishedManifestVersion,
			Kind:             types.PortalEvidencePublishedManifest,
			UserID:           "alice",
			KeyID:            1,
			TenantID:         99,
			CallerTenantID:   99,
			KBID:             "kb",
			LiveDocCount:     9886,
			ReadableDocCount: 2049,
			Digest:           strings.Repeat("a", 64),
		},
	}
	r := &PortalManifestReader{
		Enabled:           true,
		PublishedDefaults: true,
		MaxDocuments:      9886,
		Store:             s,
		Employees:         &manifestEmployeeFake{allowed: true},
		Base:              &manifestBaseFake{},
	}
	return WithPortalSnapshotReads(portalMCPContext()), r, s
}

func TestPortalManifestAdmissionGates(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*PortalManifestReader, *manifestStoreFake)
	}{
		{"off", func(r *PortalManifestReader, _ *manifestStoreFake) { r.Enabled = false }},
		{"legacy", func(r *PortalManifestReader, _ *manifestStoreFake) { r.PublishedDefaults = false }},
		{"zero_limit", func(r *PortalManifestReader, _ *manifestStoreFake) { r.MaxDocuments = 0 }},
		{"no_capability", func(r *PortalManifestReader, _ *manifestStoreFake) { r.Store = nil }},
		{"typed_nil_capability", func(r *PortalManifestReader, _ *manifestStoreFake) {
			r.Store = (*manifestStoreFake)(nil)
		}},
		{"no_employee", func(r *PortalManifestReader, _ *manifestStoreFake) { r.Employees = nil }},
		{"typed_nil_employee", func(r *PortalManifestReader, _ *manifestStoreFake) {
			r.Employees = (*manifestEmployeeFake)(nil)
		}},
		{"inactive_employee", func(r *PortalManifestReader, _ *manifestStoreFake) {
			r.Employees = &manifestEmployeeFake{}
		}},
		{"no_base", func(r *PortalManifestReader, _ *manifestStoreFake) { r.Base = nil }},
		{"typed_nil_base", func(r *PortalManifestReader, _ *manifestStoreFake) { r.Base = (*manifestBaseFake)(nil) }},
		{"base_denied", func(r *PortalManifestReader, _ *manifestStoreFake) {
			r.Base = &manifestBaseFake{err: ErrForbidden}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, r, s := manifestFixture(t)
			tc.change(r, s)
			g, err := r.Authorize(ctx, 99, "kb")
			require.Error(t, err)
			require.Nil(t, g)
			require.Zero(t, s.loads)
		})
	}
	ctx, r, s := manifestFixture(t)
	ctx = types.WithTenantAPIKeyScope(
		ctx,
		types.TenantAPIKeyScope{
			KeyID:        1,
			ScopeType:    types.APIKeyScopeUserMCP,
			Capabilities: types.StringArray{"retrieve"},
		},
	)
	_, err := r.Authorize(ctx, 99, "kb")
	require.Error(t, err)
	require.Zero(t, s.loads)
}

func TestPortalManifestAssetReads(t *testing.T) {
	ctx, r, s := manifestFixture(t)
	g, err := r.Authorize(ctx, 99, "kb")
	require.NoError(t, err)
	ref := ResourceRef{TenantID: 99, KBID: "kb", KnowledgeID: "doc"}
	for _, op := range []types.ResourceOperation{types.ResourceRead, types.ResourceRetrieve} {
		fence, err := g.CheckAssetReads(ctx, op, []ResourceRef{ref})
		require.NoError(t, err)
		require.Equal(t, s.m.Digest, fence)
	}
	require.Equal(t, 2, s.checks)
	for _, op := range []types.ResourceOperation{
		types.ResourceDownload,
		types.ResourceEdit,
		types.ResourceTrash,
		types.ResourceRestore,
		types.ResourceMove,
	} {
		_, err := g.CheckAssetReads(ctx, op, []ResourceRef{ref})
		require.ErrorIs(t, err, ErrForbidden)
	}
	for _, refs := range [][]ResourceRef{
		nil,
		{ref, ref},
		{{TenantID: 98, KBID: "kb", KnowledgeID: "doc"}},
		{{TenantID: 99, KBID: "foreign", KnowledgeID: "doc"}},
		{{TenantID: 99, KBID: "kb"}},
	} {
		_, err := g.CheckAssetReads(ctx, types.ResourceRead, refs)
		require.ErrorIs(t, err, ErrForbidden)
	}
	require.Equal(t, 2, s.checks)
	s.matched = []string{"doc"}
	_, err = g.CheckAssetReads(
		ctx,
		types.ResourceRead,
		[]ResourceRef{ref, {TenantID: 99, KBID: "kb", KnowledgeID: "hidden"}},
	)
	require.ErrorIs(t, err, ErrForbidden)
	s.m.Digest = strings.Repeat("b", 64)
	fence, err := g.CheckAssetReads(ctx, types.ResourceRead, []ResourceRef{ref})
	require.ErrorIs(t, err, ErrForbidden)
	require.Empty(t, fence)
}

func TestPortalManifestFiniteIDsAndLiveMatches(t *testing.T) {
	ctx, r, s := manifestFixture(t)
	g, err := r.Authorize(ctx, 99, "kb")
	require.NoError(t, err)
	require.Equal(t, types.PortalEvidencePublishedManifest, g.EvidenceKind())
	require.Empty(t, g.DocumentIDs())
	require.EqualValues(t, 2049, g.ReadableCount())
	require.True(t, g.HasReadableDocuments())
	require.ErrorIs(t, g.MatchesDocuments(ctx, nil), ErrForbidden)
	require.Zero(t, s.checks)
	require.NoError(t, g.MatchesDocuments(ctx, []string{"a", "a", "b"}))
	require.Equal(t, 1, s.checks)
	for _, ids := range [][]string{{""}, {" a"}, make([]string, MaxDocumentAllowSet+1)} {
		require.ErrorIs(t, g.MatchesDocuments(ctx, ids), ErrForbidden)
	}
	for _, matched := range [][]string{{"a"}, {"a", "unknown"}, {"a", "a"}, {}} {
		s.matched = matched
		require.ErrorIs(
			t,
			g.MatchesDocuments(ctx, []string{"a", "b"}),
			ErrForbidden,
			"mixed IDs or duplicate adapter matches cannot authorize a partial request",
		)
	}
	s.matched = []string{}
	scoped, receiptErr := types.CheckExactPublishedDocumentRead(ctx)
	require.False(t, scoped)
	require.NoError(t, receiptErr, "false,nil is absence of exact evidence, not authorization")
	ok, err := g.MatchesDocument(ctx, "personal-with-no-receipt")
	require.False(t, ok)
	require.ErrorIs(t, err, ErrForbidden)
	s.err = errors.New("database interrupted")
	ok, err = g.MatchesDocument(ctx, "a")
	require.False(t, ok)
	require.ErrorIs(t, err, s.err, "DB failure must not become false,nil")
}

func TestPortalManifestFreshFenceAndIdentity(t *testing.T) {
	for _, change := range []string{
		"digest",
		"policy_hold",
		"epoch_hold",
		"ownership_hold",
		"count",
		"off",
		"caller",
		"key",
		"store",
		"base",
		"employee",
	} {
		t.Run(change, func(t *testing.T) {
			ctx, r, s := manifestFixture(t)
			g, err := r.Authorize(ctx, 99, "kb")
			require.NoError(t, err)
			switch change {
			case "digest":
				s.m.Digest = strings.Repeat("b", 64)
			case "policy_hold":
				s.m.BlockedDocumentCount = 1
			case "epoch_hold":
				s.m.MissingOrInvalidEpochCount = 1
			case "ownership_hold":
				s.m.InvalidIdentityCount = 1
			case "count":
				s.m.ReadableDocCount--
			case "off":
				r.Enabled = false
			case "caller":
				ctx = types.WithCaller(ctx, types.Caller{UserID: "alice", TenantID: 100, Role: types.TenantRoleViewer})
			case "key":
				ctx = types.WithTenantAPIKeyScope(
					ctx,
					types.TenantAPIKeyScope{
						KeyID:        2,
						ScopeType:    types.APIKeyScopeUserMCP,
						Capabilities: types.StringArray{"retrieve", "enterprise_retrieve"},
					},
				)
			case "store":
				otherStore := *s
				r.Store = &otherStore
			case "base":
				r.Base = &manifestBaseFake{err: ErrForbidden}
			case "employee":
				r.Employees = &manifestEmployeeFake{}
			}
			require.Error(t, g.Revalidate(ctx))
			require.Error(t, g.MatchesDocuments(ctx, []string{"a"}))
		})
	}
}

func TestPortalManifestFinalBoundaryCommittedRevocation(t *testing.T) {
	ctx, r, s := manifestFixture(t)
	g, err := r.Authorize(ctx, 99, "kb")
	require.NoError(t, err)
	// Explicit barrier: a revocation is committed to the fake live facts before
	// final Load is released. This verifies fresh phase orchestration, not MVCC.
	entered := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	s.barrier = func() { close(entered); <-release }
	go func() { done <- g.Revalidate(ctx) }()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("final check returned before entering fresh store: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("final check did not enter fresh store")
	}
	s.m.BlockedDocumentCount = 1
	close(release)
	select {
	case err := <-done:
		require.ErrorIs(t, err, ErrForbidden)
	case <-time.After(5 * time.Second):
		t.Fatal("final check did not release")
	}
	require.Equal(t, 2, s.loads)
}

func TestPortalManifestEmptyReadableAndNilGrant(t *testing.T) {
	ctx, r, s := manifestFixture(t)
	s.m.ReadableDocCount = 0
	g, err := r.Authorize(ctx, 99, "kb")
	require.NoError(t, err)
	require.False(t, g.HasReadableDocuments())
	var absent *PortalManifestGrant
	require.ErrorIs(t, absent.Revalidate(ctx), ErrForbidden)
	require.ErrorIs(t, absent.MatchesDocuments(ctx, []string{"a"}), ErrForbidden)
	require.Empty(t, absent.DocumentIDs())
}
