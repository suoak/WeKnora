package config

import "fmt"

// ManifestSettings resolves the resource guard, not an authorization grant.
// Zero/off retains the old 2048 snapshot behavior. Consumer wiring must remain
// disabled until the entire manifest consumer slice has been verified.
func (c *PersonalMCPConfig) ManifestSettings() (enabled bool, maximum int64, err error) {
	if c == nil {
		return false, 2048, nil
	}
	if c.MaxPublicKBDocuments < 0 {
		return false, 0, fmt.Errorf("personal_mcp.max_public_kb_documents must be >= 0")
	}
	switch c.ManifestMode {
	case "", "off", "on":
	default:
		return false, 0, fmt.Errorf("personal_mcp.manifest_mode must be off or on")
	}
	if c.ManifestMode != "on" || c.MaxPublicKBDocuments == 0 {
		return false, 2048, nil
	}
	return true, c.MaxPublicKBDocuments, nil
}
