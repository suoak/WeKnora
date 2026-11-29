//go:build !portal_lexical_scalar_operator

package router

import "testing"

func TestControlledPortalLexicalScalarOperator(t *testing.T) {
	t.Skip("operator harness is excluded from the default build")
}
