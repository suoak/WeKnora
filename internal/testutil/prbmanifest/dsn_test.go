package prbmanifest

import (
	"strings"
	"testing"
)

func TestPRBManifestDSNGuard(t *testing.T) {
	valid := "postgres://fixture:synthetic-only@127.0.0.1:5432/prb_123_test?sslmode=disable&connect_timeout=5"
	for _, raw := range []string{valid, strings.Replace(valid, "127.0.0.1", "[::1]", 1)} {
		if err := ValidateDSN(raw); err != nil {
			t.Fatal(err)
		}
	}
	for _, raw := range []string{
		"",
		"%bad",
		"postgres://u:p@127.0.0.1:5432",
		strings.Replace(valid, "prb_123_test", "production", 1),
		strings.Replace(valid, "127.0.0.1", "172.30.232.42", 1),
		strings.Replace(valid, "127.0.0.1", "localhost", 1),
		strings.Replace(valid, "synthetic-only@", "@", 1),
		valid + "&host=example.com",
		valid + "&sslmode=disable",
		strings.Replace(valid, "connect_timeout=5", "connect_timeout=100", 1),
	} {
		if err := ValidateDSN(raw); err == nil {
			t.Fatal("unsafe or missing isolated DSN was accepted")
		} else if strings.Contains(err.Error(), "synthetic-only") {
			t.Fatal("credential appeared in validation error")
		}
	}
}
