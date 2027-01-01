package types

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPortalManifestEvidenceAndIntegrity(t *testing.T) {
	r := PortalManifestRequest{UserID: "u", KeyID: 1, TenantID: 2, CallerTenantID: 2, KBID: "kb", MaxDocuments: 9886}
	valid := PortalKBManifest{
		Version:          PortalPublishedManifestVersion,
		Kind:             PortalEvidencePublishedManifest,
		UserID:           "u",
		KeyID:            1,
		TenantID:         2,
		CallerTenantID:   2,
		KBID:             "kb",
		LiveDocCount:     2049,
		ReadableDocCount: 2048,
		Digest:           strings.Repeat("a", 64),
	}
	require.True(t, valid.ValidFor(r))
	for _, tc := range []struct {
		name   string
		mutate func(*PortalKBManifest)
	}{
		{"zero", func(m *PortalKBManifest) { *m = PortalKBManifest{} }},
		{"wrong_kind", func(m *PortalKBManifest) { m.Kind = PortalEvidenceFullSnapshot }},
		{"wrong_version", func(m *PortalKBManifest) { m.Version = "v0" }},
		{"wrong_tenant", func(m *PortalKBManifest) { m.TenantID = 3 }},
		{"wrong_caller_tenant", func(m *PortalKBManifest) { m.CallerTenantID = 3 }},
		{"wrong_key", func(m *PortalKBManifest) { m.KeyID = 2 }},
		{"wrong_user", func(m *PortalKBManifest) { m.UserID = "other" }},
		{"wrong_kb", func(m *PortalKBManifest) { m.KBID = "other" }},
		{"invalid_identity", func(m *PortalKBManifest) { m.InvalidIdentityCount = 1 }},
		{"missing_epoch", func(m *PortalKBManifest) { m.MissingOrInvalidEpochCount = 1 }},
		{"blocked_disabled_document", func(m *PortalKBManifest) { m.BlockedDocumentCount = 1 }},
		{"oversized", func(m *PortalKBManifest) { m.LiveDocCount = 9887 }},
		{"readable_is_not_inventory", func(m *PortalKBManifest) { m.ReadableDocCount = 2050 }},
		{"negative", func(m *PortalKBManifest) { m.LiveDocCount = -1 }},
		{"no_digest", func(m *PortalKBManifest) { m.Digest = "" }},
		{"non_hex_digest", func(m *PortalKBManifest) { m.Digest = strings.Repeat("z", 64) }},
	} {
		t.Run(tc.name, func(t *testing.T) { m := valid; tc.mutate(&m); require.False(t, m.ValidFor(r)) })
	}
	r.MaxDocuments = 0
	require.False(t, valid.ValidFor(r))
	var absent *PortalKBManifest
	require.False(t, absent.ValidFor(r))
}
