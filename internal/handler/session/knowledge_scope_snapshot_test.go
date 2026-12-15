package session

import (
	"encoding/json"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestAttachKnowledgeScopeSnapshotPersistsIndependentClone(t *testing.T) {
	scope := &types.KnowledgeScope{
		Mode:             types.KnowledgeScopeModeSelected,
		TenantIDs:        []uint64{2, 3},
		KnowledgeBaseIDs: []string{"kb-b"},
	}
	var executionContext types.MessageExecutionContext
	attachKnowledgeScopeSnapshot(&executionContext, scope)
	require.NotNil(t, executionContext.KnowledgeScope)
	require.Equal(t, scope, executionContext.KnowledgeScope)

	// Mutating the request scope after persistence must not alter the snapshot.
	scope.TenantIDs[0] = 99
	scope.KnowledgeBaseIDs[0] = "kb-forged"
	require.Equal(t, []uint64{2, 3}, executionContext.KnowledgeScope.TenantIDs)
	require.Equal(t, []string{"kb-b"}, executionContext.KnowledgeScope.KnowledgeBaseIDs)

	// The snapshot must round-trip through the persisted execution_context
	// JSON without adding any admission proof flag.
	encoded, err := executionContext.Value()
	require.NoError(t, err)
	var raw map[string]interface{}
	require.NoError(t, json.Unmarshal(encoded.([]byte), &raw))
	require.Contains(t, raw, "knowledge_scope")
	require.NotContains(t, raw, "knowledge_scope_admitted")
	var decoded types.MessageExecutionContext
	require.NoError(t, decoded.Scan(encoded))
	require.NotNil(t, decoded.KnowledgeScope)
	require.Equal(t, types.KnowledgeScopeModeSelected, decoded.KnowledgeScope.Mode)
	require.Equal(t, []uint64{2, 3}, decoded.KnowledgeScope.TenantIDs)
	require.Equal(t, []string{"kb-b"}, decoded.KnowledgeScope.KnowledgeBaseIDs)
}

func TestAttachKnowledgeScopeSnapshotPreservesLegacyMessages(t *testing.T) {
	var executionContext types.MessageExecutionContext
	attachKnowledgeScopeSnapshot(&executionContext, nil)
	require.Nil(t, executionContext.KnowledgeScope)
	encoded, err := executionContext.Value()
	require.NoError(t, err)
	var raw map[string]interface{}
	require.NoError(t, json.Unmarshal(encoded.([]byte), &raw))
	require.NotContains(t, raw, "knowledge_scope")
	attachKnowledgeScopeSnapshot(nil, &types.KnowledgeScope{Mode: types.KnowledgeScopeModeCurrentWorkspace})
}
