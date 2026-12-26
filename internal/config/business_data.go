package config

import (
	"encoding/hex"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/Tencent/WeKnora/internal/businessdata"
	"github.com/spf13/viper"
)

// BusinessDataConfig contains deployment wiring, never business authorization.
// The authoritative query limits and grants remain in PostgreSQL.
type BusinessDataConfig struct {
	Enabled                  bool     `yaml:"enabled"`
	PGDSN                    string   `yaml:"pg_dsn" json:"-"`
	InstanceID               string   `yaml:"instance_id"`
	SourceID                 string   `yaml:"source_id"`
	TrustedSourceScopeFile   string   `yaml:"trusted_source_scope_file" json:"-"`
	TrustedSourceScopeSHA256 string   `yaml:"trusted_source_scope_sha256" json:"-"`
	AllowedOrigins           []string `yaml:"allowed_origins"`
	AllowIsolated            bool     `yaml:"allow_isolated"`
	OutboxIntervalSeconds    int      `yaml:"outbox_interval_seconds"`
	OutboxBatchSize          int      `yaml:"outbox_batch_size"`
	CleanupIntervalSeconds   int      `yaml:"cleanup_interval_seconds"`
	CleanupBatchSize         int      `yaml:"cleanup_batch_size"`
	// RetainDays is retained for configuration compatibility only. Scheduled
	// cleanup always reads authoritative business_data_policy.retain_days.
	RetainDays int `yaml:"retain_days"`
}

// String and GoString keep accidental formatted config logs credential-free.
func (BusinessDataConfig) String() string { return "business data configuration (redacted)" }

// GoString keeps Go-syntax formatted configuration logs credential-free.
func (BusinessDataConfig) GoString() string { return "business data configuration (redacted)" }

func registerBusinessData(v *viper.Viper) {
	for name, value := range map[string]any{
		"enabled": false, "pg_dsn": "", "instance_id": "", "source_id": "",
		"trusted_source_scope_file": "", "trusted_source_scope_sha256": "",
		"allowed_origins": []string{}, "allow_isolated": false,
		"outbox_interval_seconds": 10, "outbox_batch_size": 100,
		"cleanup_interval_seconds": 3600, "cleanup_batch_size": 100, "retain_days": 90,
	} {
		v.SetDefault("personal_mcp.business_data."+name, value)
	}
}

// ValidateBusinessData never includes deployment values in errors.
func ValidateBusinessData(personal *PersonalMCPConfig) error {
	if personal == nil || !personal.Enabled || personal.BusinessData == nil || !personal.BusinessData.Enabled {
		return nil
	}
	c := personal.BusinessData
	invalid := func() error { return fmt.Errorf("invalid personal_mcp.business_data configuration") }
	if c.TrustedSourceScopeFile != "" || c.TrustedSourceScopeSHA256 != "" {
		digest, err := hex.DecodeString(c.TrustedSourceScopeSHA256)
		if !filepath.IsAbs(c.TrustedSourceScopeFile) || strings.ContainsAny(c.TrustedSourceScopeFile, "\r\n\x00") ||
			err != nil || len(digest) != 32 || c.TrustedSourceScopeSHA256 == strings.Repeat("0", 64) {
			return invalid()
		}
	}
	u, err := url.Parse(c.PGDSN)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") || u.Hostname() == "" {
		return invalid()
	}
	for _, id := range []string{c.InstanceID, c.SourceID} {
		if id == "" || len(id) > 128 || !utf8.ValidString(id) || strings.ContainsFunc(id, func(r rune) bool {
			return r < 0x20 || r == 0x7f
		}) {
			return invalid()
		}
	}
	if c.OutboxIntervalSeconds < 1 || c.OutboxIntervalSeconds > 3600 ||
		c.CleanupIntervalSeconds < 1 || c.CleanupIntervalSeconds > 86400 ||
		c.OutboxBatchSize < 1 || c.OutboxBatchSize > 500 ||
		c.CleanupBatchSize < 1 || c.CleanupBatchSize > 500 || c.RetainDays < 1 || c.RetainDays > 90 {
		return invalid()
	}
	if err := businessdata.ValidateAssemblyConfig(businessdata.AssemblyConfig{
		AllowedOrigins: c.AllowedOrigins,
	}); err != nil {
		return invalid()
	}
	return nil
}
