package access_test

import (
	"fmt"
	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"strings"
	"testing"
)

func TestD1AffectedUnionIncludesActualKBUserTenantAndCandidates(t *testing.T) {
	f := n1Real(t, true)
	ids := make([]string, 4096)
	for i := range ids {
		ids[i] = fmt.Sprintf("d1-input-doc-%04d", i)
	}
	pool, err := f.db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	h, err := access.NewNativeWikiD1ForTest(f.db, f.ctx, "public-kb", ids)
	var budget *types.WikiMetadataReadBudgetError
	require.ErrorAs(t, err, &budget)
	require.Nil(t, h, "4096 documents plus actual KB/user/tenant exceed the distinct union before acquisition")
	require.Zero(t, pool.Stats().InUse)
}

func TestD1AffectedUnionRetainsGenuineOriginalObservations(t *testing.T) {
	f := n1Real(t, true)
	require.NoError(t, f.scope.CheckSourceDocuments(f.ctx, "public-kb", []string{"public-doc"}))
	ids := make([]string, 4093)
	for i := range ids {
		ids[i] = fmt.Sprintf("d1-new-doc-%04d", i)
	}
	pool, err := f.db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	h, err := access.NewNativeWikiD1ForTest(f.db, f.ctx, "public-kb", ids)
	var budget *types.WikiMetadataReadBudgetError
	require.ErrorAs(t, err, &budget)
	require.Nil(t, h, "actual prior public-doc plus KB/user/tenant and4093new candidates exceed4096")
	require.Zero(t, pool.Stats().InUse)
	require.NoError(t, f.scope.ValidateOutput(f.ctx), "pure refusal preserved the original actual observation ledger")
}

func TestD1RealCopiesExhaustEncodedBudgetWithoutMerge(t *testing.T) {
	f := n1Real(t, true)
	large := strings.Repeat("x", 200*1024)
	require.NoError(t, f.db.Exec("UPDATE users SET email=? WHERE id='B'", large).Error)
	require.NoError(t, f.db.Exec("UPDATE knowledge_bases SET name=? WHERE id='public-kb'", large).Error)
	require.NoError(t, f.db.Exec("UPDATE knowledges SET metadata=? WHERE id='public-doc'", `{"d1_actual_padding":"`+large+`"}`).Error)
	pool, err := f.db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	h, err := access.NewNativeWikiD1ForTest(f.db, f.ctx, "public-kb", []string{"public-doc"})
	require.NotNil(t, h)
	if err == nil {
		err = h.Check()
	}
	if err == nil {
		err = h.Complete()
	}
	var budget *types.WikiMetadataReadBudgetError
	require.ErrorAs(t, err, &budget, "real bounded rows and actual copies must charge the shared parent")
	require.Zero(t, h.OriginalObservedCount())
	_ = h.Abort(err)
	require.True(t, h.Released())
	require.Zero(t, pool.Stats().InUse)
	r := h.D1Result()
	require.LessOrEqual(t, r.Encoded, uint64(32<<20))
	require.Greater(t, r.Encoded, uint64(30<<20))
	require.Less(t, r.Raw, uint64(16<<20), "this control reaches encoded accounting before raw transport cap")
	t.Logf("ACTUAL COPY REFUSAL encoded=%d affected=%d raw=%d queries=%d lifetimes=%d", r.Encoded, r.Affected, r.Raw, r.Queries, r.Lifetimes)
}
