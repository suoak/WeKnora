package types

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestWikiProducerAuthorityUsesOriginalContextAndReexecutesTaskChecks(t *testing.T) {
	for _, mode := range []string{"exact", "ordinary"} {
		t.Run(mode, func(t *testing.T) {
			base := WithCaller(context.Background(), Caller{TenantID: 1, UserID: "worker", Role: TenantRoleViewer})
			key := TenantAPIKeyScope{KeyID: 1, KnowledgeBaseIDs: StringArray{"kb"}}
			base = context.WithValue(base, TenantAPIKeyScopeContextKey, key)
			calls, permitted := 0, true
			failure := errors.New("synthetic current task authority withdrawn")
			check := func() error {
				calls++
				if !permitted {
					return failure
				}
				return nil
			}
			var ctx context.Context
			var err error
			if mode == "exact" {
				ctx, err = WithExactDocumentScope(base, ExactDocumentScope{
					TenantID: 1, KnowledgeID: "b", KBID: "kb", Read: func(context.Context) error { return check() },
					Commit: func(*gorm.DB) error { return nil },
				})
			} else {
				ctx, err = WithOrdinaryTaskDocumentRead(base, 1, "b", "kb", func(*gorm.DB) error { return check() })
			}
			require.NoError(t, err)
			identity, err := CaptureWikiProducerAuthority(ctx, nil)
			require.NoError(t, err)
			require.True(t, identity.MatchesOriginal(ctx))
			require.False(t, identity.MatchesOriginal(context.WithValue(ctx, TenantRoleContextKey, TenantRoleAdmin)))
			require.False(t, identity.MatchesOriginal(context.WithValue(ctx, "unrelated", "same authority")),
				"only the fixed immutable original context is an identity match; no derived phase/request capability")
			db := &gorm.DB{Statement: &gorm.Statement{Context: ctx}}
			before := calls
			require.NoError(t, CheckWikiProducerTaskSource(db, 1, "b", "kb"))
			require.Equal(t, before+1, calls)
			phase := WithWikiProducerRestrictedPageReadGuard(ctx, "kb", "page", func(*gorm.DB, string, string, *WikiPage) error { return nil })
			phaseDB := &gorm.DB{Statement: &gorm.Statement{Context: phase}}
			_, err = CheckWikiVerifiedRead(phaseDB, "b", "kb", nil)
			require.Error(t, err, "original raw-source capability cannot beat mandatory phase raw-source denial")
			_, err = CheckWikiVerifiedRead(phaseDB, "", "kb", &WikiPage{ID: "other"})
			require.Error(t, err)
			_, err = CheckWikiVerifiedRead(phaseDB, "", "kb", &WikiPage{ID: "page"})
			require.NoError(t, err)
			require.False(t, WikiVerifiedReadActive(WithWikiProducerRestrictedPageReadGuard(ctx, "kb", "page", nil)))
			require.Error(t, CheckWikiProducerTaskSource(db, 1, "other", "kb"))
			require.Error(t, CheckWikiProducerTaskSource(db, 1, "b", "other"))
			require.Error(t, CheckWikiProducerTaskSource(db, 99, "b", "kb"))
			key.KnowledgeBaseIDs[0] = "mutated"
			require.False(t, identity.MatchesOriginal(ctx), "mutable raw API scope must be recaptured, never cached by pointer")
			key.KnowledgeBaseIDs[0] = "kb"
			require.True(t, identity.MatchesOriginal(ctx))
			permitted = false
			require.True(t, identity.MatchesOriginal(ctx), "identity itself grants no authority")
			require.ErrorIs(t, CheckWikiProducerTaskSource(db, 1, "b", "kb"), failure,
				"current original capability callback must run again, even with unchanged identity")
		})
	}
}

func TestWikiProducerAuthorityMalformedTaskAndCancellationRefuse(t *testing.T) {
	for _, key := range []any{exactDocumentScopeKey{}, ordinaryTaskReadKey{}} {
		ctx := context.WithValue(context.Background(), key, "malformed")
		db := &gorm.DB{Statement: &gorm.Statement{Context: ctx}}
		require.Error(t, CheckWikiProducerTaskSource(db, 1, "b", "kb"))
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := CaptureWikiProducerAuthority(ctx, nil)
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorIs(t, CheckWikiProducerTaskSource(&gorm.DB{Statement: &gorm.Statement{Context: ctx}}, 1, "b", "kb"), context.Canceled)
	require.Error(t, CheckWikiProducerTaskSource(nil, 1, "b", "kb"))
}
