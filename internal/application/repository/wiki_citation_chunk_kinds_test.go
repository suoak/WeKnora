package repository

import (
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestWikiCitationChunkTypesAreExplicitAndImmutable(t *testing.T) {
	require.Equal(t, []types.ChunkType{types.ChunkTypeText, types.ChunkTypeImageOCR}, WikiCitationChunkTypes())
	typesCopy := WikiCitationChunkTypes()
	typesCopy[0] = "untrusted"
	require.Equal(t, types.ChunkTypeText, WikiCitationChunkTypes()[0])
}
