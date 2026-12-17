package service

import (
	"context"
	"errors"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

// Fake narrow lookup units: error/order parity, not DB/source authority proof.
type n1CoreRows struct {
	interfaces.KnowledgeRepository
	row        *types.Knowledge
	err        error
	panicValue any
	ctx        context.Context
	calls      int
}

func (r *n1CoreRows) GetKnowledgeByIDOnly(ctx context.Context, id string) (*types.Knowledge, error) {
	r.ctx = ctx
	r.calls++
	if r.panicValue != nil {
		panic(r.panicValue)
	}
	return r.row, r.err
}

func (r *n1CoreRows) GetKnowledgeByID(ctx context.Context, tenant uint64, id string) (*types.Knowledge, error) {
	panic("unexpected exact-public branch in ordinary unit")
}

func TestNativeWikiN1SameOrdinaryDocumentCoreKeepsIdentityAndPolicyOrder(t *testing.T) {
	ctx := context.WithValue(context.Background(), struct{}{}, "kept actual context")
	cause := errors.New("original document dependency cause")
	read := &n1CoreRows{err: cause}
	original := &knowledgeService{repo: read}
	row, err := original.GetKnowledgeByIDOnly(ctx, "doc")
	require.Nil(t, row)
	require.Same(t, cause, err)
	require.Same(t, ctx, read.ctx)
	require.Equal(t, 1, read.calls)
	read.err = nil
	read.row = &types.Knowledge{ID: "doc"}
	row, err = original.GetKnowledgeByIDOnly(ctx, "doc")
	require.NoError(t, err)
	require.Same(t, read.row, row)
	original.documentACL = NewDocumentReadPolicy(true, nil)
	before := read.calls
	row, err = original.GetKnowledgeByIDOnly(ctx, "doc")
	require.Nil(t, row)
	require.ErrorIs(t, err, access.ErrForbidden)
	require.Equal(t, before, read.calls, "enabled policy decision precedes native read")
	original.documentACL = NewDocumentReadPolicy(false, nil)
	row, err = original.GetKnowledgeByIDOnly(ctx, "doc")
	require.NoError(t, err)
	require.Same(t, read.row, row)
	value := &struct{ label string }{"original panic"}
	read.panicValue = value
	require.PanicsWithValue(t, value, func() { _, _ = original.GetKnowledgeByIDOnly(ctx, "doc") })
}

func TestNativeWikiN1PureDocumentProfileRefusesRecoveryAndNilOrEnabledPolicy(t *testing.T) {
	for _, mode := range []string{"nil_policy", "enabled", "recovery", "typed_nil_recovery"} {
		t.Run(mode, func(t *testing.T) {
			read := &n1CoreRows{}
			s := &knowledgeService{repo: read, documentACL: NewDocumentReadPolicy(false, nil)}
			switch mode {
			case "nil_policy":
				s.documentACL = nil
			case "enabled":
				s.documentACL.enabled = true
			case "recovery":
				s.personalRecovery = &PersonalRecovery{}
			case "typed_nil_recovery":
				s.personalRecovery = (*PersonalRecovery)(nil)
			}
			require.Error(t, s.CheckNativeWikiNamespaceNRoot(nil))
			require.Zero(t, read.calls)
		})
	}
}
