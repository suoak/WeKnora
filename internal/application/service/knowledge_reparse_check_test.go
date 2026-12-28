package service

import (
	"context"
	"encoding/json"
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

func (r reparseCheckRepo) GetKnowledgeByID(context.Context, uint64, string) (*types.Knowledge, error) {
	return r.k, nil
}

func (r reparseCheckRepo) LoadPersonalReparseMetadata(
	context.Context,
	string,
) (*repository.PersonalReparseMetadata, error) {
	if r.managed {
		return &repository.PersonalReparseMetadata{
			ID: r.k.ID, TenantID: 7, KnowledgeBaseID: "kb",
			LegacySourceManaged: true,
		}, nil
	}
	return &repository.PersonalReparseMetadata{}, nil
}

func TestKnowledgeReparseCheckReadOnlyAndUnknown(t *testing.T) {
	kb := &types.KnowledgeBase{ID: "kb", TenantID: 7}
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
				ID: "doc", TenantID: 7, KnowledgeBaseID: "kb", Type: "file",
				FilePath: "local://private/original", ParseStatus: types.ParseStatusFinalizing,
				PendingSubtasksCount: 1, EnableStatus: "enabled",
			}
			if point == "missing_reference" {
				k.FilePath = ""
			}
			original := *k
			s := &knowledgeService{
				repo:      reparseCheckRepo{k: k, managed: point == "managed"},
				kbService: &documentKBLookup{values: map[string]*types.KnowledgeBase{"kb": kb}},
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
				require.NotContains(t, string(raw), "kb")
			}
			require.Equal(t, original, *k) // write/model/queue dependencies deliberately absent and would panic.
		})
	}
}
