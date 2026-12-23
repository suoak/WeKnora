package types

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPersonalMCPBuiltinsArePersistenceDefaultsNotReadGrants(t *testing.T) {
	input := StringArray{"enterprise_retrieve", "retrieve"}
	before := append(StringArray(nil), input...)
	got := WithPersonalMCPBuiltinCapabilities(input)
	require.Equal(t, before, input)
	require.Equal(t, StringArray{"enterprise_retrieve", "retrieve", "add_content"}, got)
	require.Equal(t, got, WithPersonalMCPBuiltinCapabilities(got))
	require.Equal(t, StringArray{"retrieve"}, NormalizeAPIKeyCapabilities(StringArray{"retrieve"}))
	require.False(t, (TenantAPIKeyScope{Capabilities: input}).HasCapability(APIKeyCapabilityAddContent),
		"stored legacy rows must be repaired explicitly, not elevated at authentication time")
}

func TestDeleteContentIsExplicitAndNeverImpliedByLegacyCapabilities(t *testing.T) {
	require.Equal(t, APIKeyCapabilityDeleteContent, NormalizeAPIKeyCapability(" Delete_Content "))
	require.Equal(t, StringArray{"delete_content"}, NormalizeAPIKeyCapabilities(StringArray{"delete_content"}))
	for _, legacy := range []StringArray{
		nil, {}, {"retrieve"}, {"retrieve", "add_content"}, {"retrieve", "ingest"}, {"retrieve", "chat"},
	} {
		got := WithPersonalMCPBuiltinCapabilities(legacy)
		require.NotContains(t, got, string(APIKeyCapabilityDeleteContent),
			"persistence defaults must never add delete_content to legacy or add_content selections")
		require.False(t, (TenantAPIKeyScope{Capabilities: legacy}).HasCapability(APIKeyCapabilityDeleteContent))
		fullAccess := TenantAPIKeyScope{Capabilities: legacy, FullAccess: true}
		require.False(t, fullAccess.HasCapability(APIKeyCapabilityDeleteContent))
	}
	// An explicit delete_only selection stays delete_only: deletion never
	// implies creation, and retrieve remains the builtin read capability.
	require.Equal(t, StringArray{"delete_content", "retrieve"},
		WithPersonalMCPBuiltinCapabilities(StringArray{"delete_content"}))
	require.Equal(t, StringArray{"retrieve", "delete_content"},
		WithPersonalMCPBuiltinCapabilities(StringArray{"retrieve", "delete_content"}))
	require.Equal(t, StringArray{"add_content", "delete_content", "retrieve"},
		WithPersonalMCPBuiltinCapabilities(StringArray{"add_content", "delete_content"}))
	require.True(t, (TenantAPIKeyScope{Capabilities: StringArray{"retrieve", "delete_content"}}).
		HasCapability(APIKeyCapabilityDeleteContent))
}
