package config

import (
	"encoding/json"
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
