package main

import (
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"testing"

	"github.com/Tencent/WeKnora/internal/config"
	"github.com/spf13/viper"
)

var fixtureEnv = flag.String("fixture-env", "", "private synthetic Python ENV JSON fixture")

func loadSyntheticConfig(t *testing.T, emptyDiscovery bool) *config.OIDCAuthConfig {
	t.Helper()
	if *fixtureEnv == "" {
		t.Fatal("explicit synthetic fixture file required")
	}
	raw, err := os.ReadFile(*fixtureEnv)
	if err != nil {
		t.Fatal("synthetic fixture read failed")
	}
	var env map[string]string
	if json.Unmarshal(raw, &env) != nil || env["SOURCEID_OAUTH2_USERINFO_POLICY_REF"] != "synthetic-disposable-ci-only" {
		t.Fatal("synthetic fixture contract missing")
	}
	for key, value := range env {
		t.Setenv(key, value)
	}
	if emptyDiscovery {
		t.Setenv("OIDC_AUTH_DISCOVERY_URL", "")
	}
	directory := t.TempDir()
	base := "server:\n  port: 8080\nknowledge_base:\n  chunk_size: 512\n  chunk_overlap: 50\n"
	if os.WriteFile(filepath.Join(directory, "config.yaml"), []byte(base), 0o600) != nil {
		t.Fatal("synthetic config write failed")
	}
	t.Chdir(directory)
	viper.Reset()
	t.Cleanup(viper.Reset)
	loaded, err := config.LoadConfig()
	if err != nil || loaded.OIDCAuth == nil {
		t.Fatal("real config loader failed")
	}
	return loaded.OIDCAuth
}

func TestSyntheticPythonFixturePassesActualPolicies(t *testing.T) {
	c := loadSyntheticConfig(t, false)
	for _, err := range []error{config.ValidateOIDCProviderConfig(c), c.ValidateSIDOAuth2UserInfoPolicy(),
		c.SourceIDAccountPolicy()} {
		if err != nil {
			t.Fatal("actual synthetic provider/account policy rejected")
		}
	}
	if _, err := c.SourceIDLocalPolicy(); err != nil {
		t.Fatal("actual synthetic local session policy rejected")
	}
	if c.AuthorizationEndpoint != config.SourceIDPinnedIssuer+"/oidc/authorize" ||
		c.TokenEndpoint != config.SourceIDPinnedIssuer+"/oidc/accessToken" ||
		c.UserInfoEndpoint != config.SourceIDPinnedIssuer+"/oidc/profile" ||
		c.DiscoveryURL != config.SourceIDPinnedIssuer+"/oidc/.well-known/openid-configuration" {
		t.Fatal("fixed endpoints must be complete; startup must not require discovery")
	}
	if c.SourceIDTLSUserInfoExpiresAt != "2026-11-29T06:00:00+08:00" {
		t.Fatal("old expiry was changed")
	}
}

func TestSyntheticEmptyDiscoveryReproducesFailedRun(t *testing.T) {
	c := loadSyntheticConfig(t, true)
	if c.DiscoveryURL != config.SourceIDPinnedIssuer+"/.well-known/openid-configuration" {
		t.Fatal("real loader default changed; reevaluate fixture regression")
	}
	err := config.ValidateOIDCProviderConfig(c)
	if err == nil || err.Error() != "SID OAuth2 discovery contract invalid" {
		t.Fatal("original empty Discovery fixture must fail the real provider gate")
	}
}
