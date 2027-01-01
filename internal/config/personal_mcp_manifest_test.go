package config

import (
	"strings"
	"testing"

	"github.com/go-viper/mapstructure/v2"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
)

func TestPersonalMCPManifestSettings(t *testing.T) {
	for _, tc := range []struct {
		name    string
		cfg     *PersonalMCPConfig
		on      bool
		maximum int64
		invalid bool
	}{
		{"missing", nil, false, 2048, false},
		{"zero", &PersonalMCPConfig{}, false, 2048, false},
		{"off", &PersonalMCPConfig{ManifestMode: "off", MaxPublicKBDocuments: 9886}, false, 2048, false},
		{"on_zero", &PersonalMCPConfig{ManifestMode: "on"}, false, 2048, false},
		{"on_2048", &PersonalMCPConfig{ManifestMode: "on", MaxPublicKBDocuments: 2048}, true, 2048, false},
		{"on_9886", &PersonalMCPConfig{ManifestMode: "on", MaxPublicKBDocuments: 9886}, true, 9886, false},
		{"negative_even_off", &PersonalMCPConfig{ManifestMode: "off", MaxPublicKBDocuments: -1}, false, 0, true},
		{"invalid_mode", &PersonalMCPConfig{ManifestMode: "ON", MaxPublicKBDocuments: 9886}, false, 0, true},
		{"boolean_is_not_mode", &PersonalMCPConfig{ManifestMode: "true"}, false, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			on, maximum, err := tc.cfg.ManifestSettings()
			if tc.invalid {
				require.Error(t, err)
				require.ErrorContains(t, ValidateApplicationConfig(&Config{PersonalMCP: tc.cfg}), "personal_mcp.")
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.on, on)
			require.Equal(t, tc.maximum, maximum)
		})
	}
}

func TestPersonalMCPManifestDecodeAndEnvironment(t *testing.T) {
	for _, tc := range []struct {
		name, mode, maximum string
		on                  bool
		invalid             bool
	}{
		{"mounted_legacy", "", "", false, false},
		{"opt_in", "on", "9886", true, false},
		{"rollback", "off", "9886", false, false},
		{"zero_is_legacy", "on", "0", false, false},
		{"bad_limit", "on", "not-an-integer", false, true},
		{"bad_mode", "whole_kb", "9886", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PERSONAL_MCP_MANIFEST_MODE", tc.mode)
			t.Setenv("PERSONAL_MCP_MAX_PUBLIC_KB_DOCUMENTS", tc.maximum)
			v := viper.New()
			registerPersonalMCPRanking(v)
			v.AutomaticEnv()
			v.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
			v.SetConfigType("yaml")
			require.NoError(t, v.ReadConfig(strings.NewReader("personal_mcp:\n  enabled: true\n")))
			var cfg Config
			err := v.Unmarshal(&cfg, func(d *mapstructure.DecoderConfig) { d.TagName = "yaml" })
			if err != nil {
				require.True(t, tc.invalid)
				return
			}
			on, _, err := cfg.PersonalMCP.ManifestSettings()
			if tc.invalid {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.on, on)
		})
	}
}
