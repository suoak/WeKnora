package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-viper/mapstructure/v2"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
)

func businessConfigFixture(t *testing.T) *PersonalMCPConfig {
	t.Helper()
	v := viper.New()
	registerBusinessData(v)
	var cfg Config
	require.NoError(t, v.Unmarshal(&cfg, func(dc *mapstructure.DecoderConfig) { dc.TagName = "yaml" }))
	return cfg.PersonalMCP
}

func TestBusinessDataDefaultsAndEnvironment(t *testing.T) {
	p := businessConfigFixture(t)
	require.NotNil(t, p.BusinessData)
	require.False(t, p.BusinessData.Enabled)
	require.False(t, p.BusinessData.AllowIsolated)
	require.Empty(t, p.BusinessData.AllowedOrigins)
	require.Equal(t, 90, p.BusinessData.RetainDays)
	require.NoError(t, ValidateBusinessData(p))
	t.Setenv("PERSONAL_MCP_BUSINESS_DATA_ENABLED", "true")
	v := viper.New()
	registerBusinessData(v)
	v.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
	v.AutomaticEnv()
	var cfg Config
	require.NoError(t, v.Unmarshal(&cfg, func(dc *mapstructure.DecoderConfig) { dc.TagName = "yaml" }))
	require.True(t, cfg.PersonalMCP.BusinessData.Enabled)
}

func TestBusinessDataTrustedSourceScopeConfiguration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "approval-path-canary.json")
	t.Setenv("PERSONAL_MCP_BUSINESS_DATA_TRUSTED_SOURCE_SCOPE_FILE", path)
	t.Setenv("PERSONAL_MCP_BUSINESS_DATA_TRUSTED_SOURCE_SCOPE_SHA256", strings.Repeat("1", 64))
	v := viper.New()
	registerBusinessData(v)
	v.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
	v.AutomaticEnv()
	var cfg Config
	require.NoError(t, v.Unmarshal(&cfg, func(dc *mapstructure.DecoderConfig) { dc.TagName = "yaml" }))
	c := cfg.PersonalMCP.BusinessData
	require.Equal(t, path, c.TrustedSourceScopeFile)
	require.Equal(t, strings.Repeat("1", 64), c.TrustedSourceScopeSHA256)
	p := businessConfigFixture(t)
	p.Enabled, p.BusinessData.Enabled = true, true
	p.BusinessData.PGDSN = "postgres://synthetic@localhost/test"
	p.BusinessData.InstanceID, p.BusinessData.SourceID = "instance", "source"
	p.BusinessData.TrustedSourceScopeFile, p.BusinessData.TrustedSourceScopeSHA256 = path, c.TrustedSourceScopeSHA256
	require.NoError(t, ValidateBusinessData(p))
	p.BusinessData.TrustedSourceScopeSHA256 = "invalid"
	err := ValidateBusinessData(p)
	require.Error(t, err)
	require.NotContains(t, err.Error(), "approval-path-canary")
	encoded, err := json.Marshal(c)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "approval-path-canary")
}

func TestBusinessDataValidationAndSecretRedaction(t *testing.T) {
	p := businessConfigFixture(t)
	p.Enabled, p.BusinessData.Enabled = true, true
	c := p.BusinessData
	c.PGDSN, c.InstanceID, c.SourceID = "postgres://user:secret-canary@localhost/test", "instance", "source"
	require.NoError(t, ValidateBusinessData(p))
	encoded, err := json.Marshal(c)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "secret-canary")
	for _, change := range []func(){
		func() { c.OutboxBatchSize = 501 },
		func() { c.InstanceID = "" },
		func() { c.AllowedOrigins = []string{"*"} },
		func() { c.PGDSN = "mysql://secret-canary" },
	} {
		p = businessConfigFixture(t)
		p.Enabled, p.BusinessData.Enabled = true, true
		c = p.BusinessData
		c.PGDSN, c.InstanceID, c.SourceID = "postgres://user:secret-canary@localhost/test", "instance", "source"
		change()
		err := ValidateBusinessData(p)
		require.Error(t, err)
		require.NotContains(t, err.Error(), "secret-canary")
		p.Enabled = false
		require.NoError(t, ValidateBusinessData(p))
	}
}

func TestBusinessDataStrictIdentifiersAndOrigins(t *testing.T) {
	for _, value := range []string{"bad\tidentifier", "bad\x7fidentifier", "bad\xffidentifier"} {
		p := businessConfigFixture(t)
		p.Enabled, p.BusinessData.Enabled = true, true
		p.BusinessData.PGDSN = "postgres://user:secret-canary@localhost/test"
		p.BusinessData.InstanceID, p.BusinessData.SourceID = value, "source"
		require.EqualError(t, ValidateBusinessData(p), "invalid personal_mcp.business_data configuration")
	}
	for _, origin := range []string{
		"HTTPS://example.com", "https://example.com:0", "https://example.com:01",
		"https://example.com:65536", "https://example.com/", "https://example.com?", "null", "*",
	} {
		p := businessConfigFixture(t)
		p.Enabled, p.BusinessData.Enabled = true, true
		p.BusinessData.PGDSN = "postgres://user:secret-canary@localhost/test"
		p.BusinessData.InstanceID, p.BusinessData.SourceID = "instance", "source"
		p.BusinessData.AllowedOrigins = []string{origin}
		require.Error(t, ValidateBusinessData(p), origin)
	}
}

func TestBusinessDataLoadConfigDeploymentEnvironment(t *testing.T) {
	raw, err := os.ReadFile("../../config/config.yaml")
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, raw, 0o600))
	viper.Reset()
	t.Cleanup(viper.Reset)
	previous := resolvedConfigDir
	t.Cleanup(func() { resolvedConfigDir = previous })
	t.Chdir(filepath.Dir(path))
	t.Setenv("PERSONAL_MCP_ENABLED", "true")
	t.Setenv("PERSONAL_MCP_BUSINESS_DATA_ENABLED", "true")
	t.Setenv("PERSONAL_MCP_BUSINESS_DATA_PG_DSN", "postgres://user:secret-canary@localhost/test")
	t.Setenv("PERSONAL_MCP_BUSINESS_DATA_INSTANCE_ID", "instance")
	t.Setenv("PERSONAL_MCP_BUSINESS_DATA_SOURCE_ID", "source")
	cfg, err := LoadConfig()
	require.NoError(t, err)
	require.True(t, cfg.PersonalMCP.BusinessData.Enabled)
	require.Contains(t, cfg.PersonalMCP.BusinessData.PGDSN, "secret-canary")
	require.NotContains(t, fmt.Sprintf("%+v %#v", cfg.PersonalMCP.BusinessData, cfg.PersonalMCP.BusinessData),
		"secret-canary")
}
