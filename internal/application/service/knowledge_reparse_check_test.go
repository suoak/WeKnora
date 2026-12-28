package service

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

type reparseCheckRepo struct {
	interfaces.KnowledgeRepository
	k       *types.Knowledge
	managed bool
}

type reparseCheckWorkRepo struct {
	reparseCheckRepo
	work    *types.ReparseWorkCheck
	failure error
	calls   int
}

func (r *reparseCheckWorkRepo) CheckReparseWork(context.Context, *types.Knowledge) (*types.ReparseWorkCheck, error) {
	r.calls++
	return r.work, r.failure
}

func TestKnowledgeReparseCheckWorkWhitelistAndAuthorization(t *testing.T) {
	kb := &types.KnowledgeBase{ID: "private-kb-id", TenantID: 7}
	ctx := types.WithCaller(context.Background(), types.Caller{
		TenantID: 7, UserID: "actor", Role: types.TenantRoleContributor,
	})
	ctx = types.WithPrincipal(ctx, types.Principal{Type: types.PrincipalWebUser, ID: "actor"})
	request := access.KBRequest{Caller: types.CallerFromContext(ctx)}
	editor, err := access.ResolveKB(ctx, request, kb, types.OrgRoleEditor, nil, nil)
	require.NoError(t, err)
	viewer, err := access.ResolveKB(ctx, request, kb, types.OrgRoleViewer, nil, nil)
	require.NoError(t, err)
	authorized := editor.Context(ctx)
	for _, mode := range []string{
		"observed", "clear", "unknown_values", "read_error",
		"unauthorized", "wrong_tenant", "managed", "viewer", "acl_denied", "binding_changed",
	} {
		t.Run(mode, func(t *testing.T) {
			k := &types.Knowledge{ID: "private-doc", TenantID: 7, KnowledgeBaseID: "private-kb-id", Type: "file"}
			r := &reparseCheckWorkRepo{
				reparseCheckRepo: reparseCheckRepo{k: k, managed: mode == "managed"},
				work: &types.ReparseWorkCheck{
					Normal: "fail_nonzero", Source: "blocked",
					Generation: "active", Settlement: "uncertain",
				},
			}
			if mode == "clear" {
				r.work = &types.ReparseWorkCheck{
					Normal: "fail_zero", Source: "not_observed",
					Generation: "quiescent", Settlement: "retained",
				}
			}
			if mode == "unknown_values" {
				r.work = &types.ReparseWorkCheck{
					Normal: "private-task", Source: "private-source",
					Generation: "private-root", Settlement: "private-error",
				}
			}
			if mode == "read_error" {
				r.failure = errors.New("private database error and task identity")
			}
			callCtx := authorized
			if mode == "viewer" {
				callCtx = viewer.Context(ctx)
			}
			if mode == "binding_changed" {
				r.failure = types.ErrReparseCleanupReview
			}
			if mode == "unauthorized" {
				callCtx = types.WithExecutionTenant(ctx, 7)
			}
			if mode == "wrong_tenant" {
				k.TenantID = 8
			}
			s := &knowledgeService{
				repo:      r,
				kbService: &documentKBLookup{values: map[string]*types.KnowledgeBase{"private-kb-id": kb}},
			}
			if mode == "acl_denied" {
				s.documentACL = NewDocumentReadPolicy(true, nil)
			}
			out, err := s.CheckKnowledgeReparse(callCtx, k.ID)
			if mode == "binding_changed" {
				require.Error(t, err)
				require.Nil(t, out)
				require.Equal(t, 1, r.calls)
				return
			}
			if mode == "unauthorized" || mode == "wrong_tenant" || mode == "managed" ||
				mode == "viewer" || mode == "acl_denied" {
				require.Error(t, err)
				require.Nil(t, out)
				require.Zero(t, r.calls, "work metadata is after both authorization and protocol admission")
				return
			}
			require.NoError(t, err)
			require.Equal(t, 1, r.calls)
			require.Equal(t, "check_only", out.Action)
			require.Equal(t, "unknown", out.Readability)
			if mode == "unknown_values" || mode == "read_error" {
				require.Equal(t, types.ReparseWorkCheck{
					Normal: "unknown", Source: "unknown",
					Generation: "unknown", Settlement: "unknown",
				}, out.Work)
			} else {
				require.Equal(t, *r.work, out.Work)
			}
			raw, err := json.Marshal(out)
			require.NoError(t, err)
			require.NotContains(t, string(raw), "private")
			require.NotContains(t, string(raw), "ready")
		})
	}
}

func (r reparseCheckRepo) GetKnowledgeByID(context.Context, uint64, string) (*types.Knowledge, error) {
	panic("body lookup must not be used by reparse check")
}

func (r reparseCheckRepo) GetKnowledgeReparseIdentity(context.Context, string) (*types.Knowledge, error) {
	return &types.Knowledge{ID: r.k.ID, TenantID: r.k.TenantID, KnowledgeBaseID: r.k.KnowledgeBaseID}, nil
}

func (r reparseCheckRepo) GetKnowledgeReparseMetadata(context.Context, uint64, string) (*types.Knowledge, error) {
	return r.k, nil
}

func (r reparseCheckRepo) LoadPersonalReparseMetadata(
	context.Context,
	string,
) (*repository.PersonalReparseMetadata, error) {
	if r.managed {
		return &repository.PersonalReparseMetadata{
			ID: r.k.ID, TenantID: 7, KnowledgeBaseID: "private-kb-id",
			LegacySourceManaged: true,
		}, nil
	}
	return &repository.PersonalReparseMetadata{}, nil
}

func TestKnowledgeReparseCheckReadOnlyAndUnknown(t *testing.T) {
	kb := &types.KnowledgeBase{ID: "private-kb-id", TenantID: 7}
	ctx := types.WithCaller(context.Background(), types.Caller{
		TenantID: 7, UserID: "actor",
		Role: types.TenantRoleAdmin,
	})
	ctx = context.WithValue(ctx, types.PrincipalContextKey, types.Principal{Type: types.PrincipalWebUser, ID: "actor"})
	authorized, err := access.WithKBTaskWrite(ctx, kb, 7)
	require.NoError(t, err) // test-only admitted KB grant, same service write fence
	for _, point := range []string{"normal", "missing_reference", "unauthorized", "managed"} {
		t.Run(point, func(t *testing.T) {
			k := &types.Knowledge{
				ID: "doc", TenantID: 7, KnowledgeBaseID: "private-kb-id", Type: "file",
				FilePath: "local://private/original", ParseStatus: types.ParseStatusFinalizing,
				PendingSubtasksCount: 1, EnableStatus: "enabled",
			}
			if point == "missing_reference" {
				k.FilePath = ""
			}
			original := *k
			s := &knowledgeService{
				repo:      reparseCheckRepo{k: k, managed: point == "managed"},
				kbService: &documentKBLookup{values: map[string]*types.KnowledgeBase{"private-kb-id": kb}},
			}
			callCtx := authorized
			if point == "unauthorized" {
				callCtx = types.WithExecutionTenant(ctx, 7)
			}
			result, err := s.CheckKnowledgeReparse(callCtx, "doc")
			if point == "unauthorized" || point == "managed" {
				require.Error(t, err)
				require.Nil(t, result)
			} else {
				require.NoError(t, err)
				require.Equal(t, "unknown", result.Readability)
				require.Equal(t, "unknown", result.Existence)
				require.Equal(t, "finalizing", result.Processing)
				require.Equal(t, "possible", result.OldWork)
				if point == "missing_reference" {
					require.Equal(t, "missing", result.Reference)
				}
				raw, err := json.Marshal(result)
				require.NoError(t, err)
				require.NotContains(t, string(raw), "private")
				require.NotContains(t, string(raw), "doc")
				require.NotContains(t, string(raw), "private-kb-id")
			}
			require.Equal(t, original, *k) // write/model/queue dependencies deliberately absent and would panic.
		})
	}
}
