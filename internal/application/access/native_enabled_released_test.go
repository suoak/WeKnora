package access

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

// Minimal sealed-looking token isn't constructible outside types; unit-test
// the pure ID-set helpers directly and the scalar classifier with nil token
// (which must refuse everything: no token, no authority).
func TestNativeEnabledReleasedScalarAuthExactBodies(t *testing.T) {
	alive := `SELECT EXISTS(SELECT 1 FROM knowledge_bases WHERE id=? AND deleted_at IS NULL)`
	// Without a real sealed token nothing is admitted, even for exact SQL.
	require.False(t, types.CheckNativeEnabledReleasedScalar(nil, types.NativeWikiNamespaceD1ReleasedAlive, "", "kb", alive, []any{"kb"}))
	require.False(t, types.CheckNativeEnabledReleasedScalar(nil, types.NativeWikiNamespaceD1ReleasedInvalid, "", "", alive, []any{"kb"}))
	require.False(t, types.CheckNativeEnabledReleasedScalar(nil, types.NativeWikiNamespaceD1ReleasedDenied, "", "", alive, []any{"kb", "kb"}))
	require.False(t, types.CheckNativeEnabledReleasedReadSQL(context.Background(), nil, nil, types.NativeWikiNamespaceNLocalSQL, "", "kb", alive, []any{"kb"}))
}
