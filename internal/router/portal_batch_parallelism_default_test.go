//go:build !portal_parallelism_operator

package router

import "testing"

func TestControlledPortalBatchParallelismOperator(t *testing.T) {
	t.Skip("operator batch parallelism harness is excluded from the default build")
}
