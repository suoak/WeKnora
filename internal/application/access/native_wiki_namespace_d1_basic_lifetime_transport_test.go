package access_test

import (
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/stretchr/testify/require"
)

func TestD1BasicThreeOwnedLifetimesTransport(t *testing.T) {
	f := n1Real(t, true)
	pool, err := f.db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	result, err := access.RunNativeD1BasicLifetimesForTest(f.db, f.ctx, "public-kb")
	require.NoError(t, err)
	require.Equal(t, uint8(3), result.Lifetimes)
	require.Equal(t, uint64(24), result.Queries, "six profiles plus three headers/material pairs per phase")
	require.Positive(t, result.Rows)
	require.Positive(t, result.Raw)
	t.Logf("BASIC-LIFETIME ONLY queries=%d reserved_rows=%d raw_reservation=%d", result.Queries, result.Rows, result.Raw)
}
