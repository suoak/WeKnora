package access

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

type webRankBindingErrorLookup struct {
	boundWebSharedLookup
	err error
}

func (l *webRankBindingErrorLookup) GetKnowledgeBaseByIDOnly(ctx context.Context,
	id string,
) (*types.KnowledgeBase, error) {
	if l.err != nil {
		return nil, l.err
	}
	return l.boundWebSharedLookup.GetKnowledgeBaseByIDOnly(ctx, id)
}

func TestWebRankBindingsPreservePureContextFailureAndDenialPriority(t *testing.T) {
	for _, scenario := range []string{
		"cancelled", "deadline", "denial_after_timeout", "timeout_after_denial", "foreign_namespace",
		"backend_failure", "timeout_with_valid_binding", "denial_with_valid_binding",
		"cancelled_request_with_denial", "foreign_identity_on_cancel",
	} {
		t.Run(scenario, func(t *testing.T) {
			ctx, union, lookups, namespace := newWebRankBindingErrorFixture(t)
			switch scenario {
			case "cancelled":
				lookups[0].err, lookups[1].err = context.Canceled, context.Canceled
			case "deadline":
				lookups[0].err, lookups[1].err = context.DeadlineExceeded, context.DeadlineExceeded
			case "denial_after_timeout":
				lookups[0].err, lookups[1].err = context.DeadlineExceeded, ErrForbidden
			case "timeout_after_denial":
				lookups[0].err, lookups[1].err = ErrForbidden, context.DeadlineExceeded
			case "foreign_namespace":
				namespace = struct{}{}
				lookups[1].err = context.DeadlineExceeded
			case "backend_failure":
				lookups[0].err, lookups[1].err = errors.New("synthetic backend failure"), context.DeadlineExceeded
			case "timeout_with_valid_binding":
				lookups[0].err = context.DeadlineExceeded
			case "denial_with_valid_binding":
				lookups[0].err = ErrForbidden
			case "cancelled_request_with_denial":
				lookups[0].err = ErrForbidden
				cancelled, cancel := context.WithCancel(ctx)
				cancel()
				ctx = cancelled
			case "foreign_identity_on_cancel":
				cancelled, cancel := context.WithCancel(webUserContext("other", 1, types.TenantRoleAdmin))
				cancel()
				ctx = cancelled
			}
			bindings, err := union.Bindings(ctx, namespace)
			switch scenario {
			case "cancelled":
				require.Empty(t, bindings)
				require.ErrorIs(t, err, context.Canceled)
			case "deadline":
				require.Empty(t, bindings)
				require.ErrorIs(t, err, context.DeadlineExceeded)
			case "timeout_with_valid_binding", "denial_with_valid_binding":
				require.NoError(t, err)
				require.Len(t, bindings, 1, "a failed alternative cannot erase the independent valid proof")
				require.Same(t, union.Alternatives()[1], bindings[0].Target)
			default:
				require.Empty(t, bindings)
				require.ErrorIs(t, err, ErrForbidden)
				require.False(t, errors.Is(err, context.DeadlineExceeded), "explicit denial stays authoritative")
				require.False(t, errors.Is(err, context.Canceled), "a cancelled request cannot mask a real denial")
			}
		})
	}
}

func newWebRankBindingErrorFixture(t *testing.T) (context.Context, *WebTextTargetUnion,
	[]*webRankBindingErrorLookup, any,
) {
	t.Helper()
	r, _, _, _ := newWebWorkspaceFixture()
	ctx := webUserContext("user-a", 1, types.TenantRoleAdmin)
	ws, err := r.Resolve(ctx, &types.KnowledgeScope{Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces})
	require.NoError(t, err)
	kb := &types.KnowledgeBase{ID: "member", TenantID: 2, Name: "Canonical", Type: "document"}
	store := &fakeWebPortalStore{snapshots: map[string]*types.EnterpriseReadSnapshot{
		kb.ID: makePublishedSnapshot("user-a", 2, kb.ID, "doc"),
	}}
	var targets []*WebTextTarget
	var lookups []*webRankBindingErrorLookup
	for range 2 {
		lookup := &webRankBindingErrorLookup{boundWebSharedLookup: boundWebSharedLookup{
			webKBLookup{kb.ID: kb}, store,
		}}
		scope, err := NewWebKnowledgeReadScope(ctx, ws, []*types.KnowledgeBase{kb}, lookup, nil)
		require.NoError(t, err)
		target, err := NewWebMemberTextTarget(ctx, scope, kb, store)
		require.NoError(t, err)
		targets, lookups = append(targets, target), append(lookups, lookup)
	}
	union, err := NewWebTextTargetUnion(targets...)
	require.NoError(t, err)
	return ctx, union, lookups, store.WebTextReadNamespace()
}

func TestWebRankBindingsMixedErrorChainDenialPriority(t *testing.T) {
	for _, denial := range []struct {
		name string
		err  error
	}{
		{"forbidden", ErrForbidden}, {"unauthorized", ErrUnauthorized}, {"filter", ErrDocumentFilterDenied},
	} {
		for _, cause := range []struct {
			name string
			err  error
		}{
			{"deadline", context.DeadlineExceeded}, {"canceled", context.Canceled},
		} {
			for _, form := range []string{
				"join_denial_first", "join_context_first", "wrap_denial_first", "wrap_context_first",
			} {
				for _, canceled := range []bool{false, true} {
					name := fmt.Sprintf("%s/%s/%s/parent_canceled_%t", denial.name, cause.name, form, canceled)
					t.Run(name, func(t *testing.T) {
						ctx, union, lookups, namespace := newWebRankBindingErrorFixture(t)
						if canceled {
							current, cancel := context.WithCancel(ctx)
							cancel()
							ctx = current
						}
						var mixed error
						switch form {
						case "join_denial_first":
							mixed = errors.Join(denial.err, cause.err)
						case "join_context_first":
							mixed = errors.Join(cause.err, denial.err)
						case "wrap_denial_first":
							mixed = fmt.Errorf("synthetic: %w; %w", denial.err, cause.err)
						case "wrap_context_first":
							mixed = fmt.Errorf("synthetic: %w; %w", cause.err, denial.err)
						}
						// Each alternative returns a single chain containing both causes.
						lookups[0].err, lookups[1].err = mixed, mixed
						bindings, err := union.Bindings(ctx, namespace)
						require.Empty(t, bindings)
						require.ErrorIs(t, err, ErrForbidden)
						require.NotErrorIs(t, err, context.Canceled)
						require.NotErrorIs(t, err, context.DeadlineExceeded)
					})
				}
			}
		}
	}
}
