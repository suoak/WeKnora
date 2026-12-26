package config

import (
	"fmt"
	"net/url"
	"strings"

	"github.com/spf13/viper"
)

// BusinessDataConfig contains deployment wiring, never business authorization.
// The authoritative query limits and grants remain in PostgreSQL.
type BusinessDataConfig struct {
	Enabled                bool     `yaml:"enabled"`
	PGDSN                  string   `yaml:"pg_dsn" json:"-"`
	InstanceID             string   `yaml:"instance_id"`
	SourceID               string   `yaml:"source_id"`
	AllowedOrigins         []string `yaml:"allowed_origins"`
	AllowIsolated          bool     `yaml:"allow_isolated"`
	OutboxIntervalSeconds  int      `yaml:"outbox_interval_seconds"`
	OutboxBatchSize        int      `yaml:"outbox_batch_size"`
	CleanupIntervalSeconds int      `yaml:"cleanup_interval_seconds"`
	CleanupBatchSize       int      `yaml:"cleanup_batch_size"`
	RetainDays             int      `yaml:"retain_days"`
}

func registerBusinessData(v *viper.Viper) {
	for name, value := range map[string]any{
		"enabled": false, "pg_dsn": "", "instance_id": "", "source_id": "",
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
	u, err := url.Parse(c.PGDSN)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") || u.Hostname() == "" {
		return invalid()
	}
	for _, id := range []string{c.InstanceID, c.SourceID} {
		if id == "" || len(id) > 128 || strings.ContainsAny(id, "\r\n\x00") {
			return invalid()
		}
	}
	if c.OutboxIntervalSeconds < 1 || c.OutboxIntervalSeconds > 3600 ||
		c.CleanupIntervalSeconds < 1 || c.CleanupIntervalSeconds > 86400 ||
		c.OutboxBatchSize < 1 || c.OutboxBatchSize > 500 ||
		c.CleanupBatchSize < 1 || c.CleanupBatchSize > 500 || c.RetainDays < 1 || c.RetainDays > 90 {
		return invalid()
	}
	if len(c.AllowedOrigins) > 32 {
		return invalid()
	}
	// Runtime assembly additionally applies its canonical strict-origin parser.
	for _, origin := range c.AllowedOrigins {
		u, err := url.Parse(origin)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" ||
			u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" ||
			strings.ContainsAny(origin, "*\\\r\n\x00") {
			return invalid()
		}
	}
	return nil
}
