package api

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestU1SnapshotVersionOwnsFinalityAndCutIsIdempotent(t *testing.T) {
	b := NewUsageBook(UsageIdentity{SessionID: "s", MessageID: "m", RequestID: "r"}, types.TokenUsage{})
	c, err := b.Begin()
	require.NoError(t, err)
	ctx := WithUsageCall(context.Background(), c)
	ArmParsedUsage(ctx)
	PublishParsedUsage(ctx,
		types.TokenUsage{
			PromptTokens:     90,
			CompletionTokens: 10,
			TotalTokens:      100,
			CacheReadTokens:  80,
		},
		true)
	// Correct the same call downward, then change only cache fields at the
	// same total. Latest version wins, never largest number or cache field.
	PublishParsedUsage(ctx,
		types.TokenUsage{
			PromptTokens:     70,
			CompletionTokens: 10,
			TotalTokens:      80,
			CacheReadTokens:  20,
		},
		false)
	require.False(t, c.Snapshot().Final, "known-only new version must not inherit earlier final")
	require.True(t, b.View().Partial)
	PublishParsedUsage(ctx,
		types.TokenUsage{
			PromptTokens:     70,
			CompletionTokens: 10,
			TotalTokens:      80,
			CacheReadTokens:  10,
		},
		true)
	c.ObserveLegacy(ctx, types.TokenUsage{TotalTokens: 999}, true)
	cut := b.Cut()
	require.Equal(t, 80, cut.Usage.TotalTokens)
	require.Equal(t, 10, cut.Usage.CacheReadTokens)
	require.False(t, cut.Partial)
	require.Equal(t, uint64(3), c.Snapshot().Version)
	require.Equal(t, cut, b.Cut(), "repeat cut does not add the same call again")
	PublishParsedUsage(ctx, types.TokenUsage{TotalTokens: 120}, true)
	require.Equal(t, cut, b.Cut(), "U1 cut is immutable; late accounting is excluded")
	require.Equal(t, uint64(1), b.LateSnapshots(), "late input is diagnosed, not silently called accounted")
	_, err = b.Begin()
	require.Error(t, err, "no model dispatch after cut")
}

func TestU1AttemptsAndTurnsDoNotDeduplicateByTokenValues(t *testing.T) {
	b := NewUsageBook(UsageIdentity{SessionID: "s", MessageID: "m", RequestID: "r"}, types.TokenUsage{})
	for i := 0; i < 2; i++ {
		c, err := b.Begin()
		require.NoError(t, err)
		id, attempt := c.Identity()
		require.Equal(t, "r", id.RequestID)
		require.Equal(t, uint64(i+1), attempt)
		ctx := WithUsageCall(context.Background(), c)
		PublishParsedUsage(ctx, types.TokenUsage{PromptTokens: 8, CompletionTokens: 2, TotalTokens: 10}, true)
		PublishParsedUsage(ctx, types.TokenUsage{PromptTokens: 8, CompletionTokens: 2, TotalTokens: 10}, true)
	}
	require.Equal(t, 20, b.Cut().Usage.TotalTokens, "two actual attempts count; repeated snapshots within one do not")
	other := NewUsageBook(UsageIdentity{SessionID: "s", MessageID: "m", RequestID: "r"}, types.TokenUsage{})
	require.NotEqual(t, b.Cut().Identity.TurnID, other.Cut().Identity.TurnID)
	require.Zero(t, other.Cut().Usage.TotalTokens)
}

func TestU1PortActualChildTempIsolation(t *testing.T) {
	created := t.TempDir()
	t.Logf("actual_child_created_temp=%s", created)
	rel, err := filepath.Rel(os.TempDir(), created)
	require.NoError(t, err)
	require.True(t, filepath.IsLocal(rel))
	if runtime.GOOS != "windows" {
		return
	}
	require.Equal(t, "E:", strings.ToUpper(filepath.VolumeName(created)))
	for _, key := range []string{"TEMP", "TMP", "GOTMPDIR"} {
		value := os.Getenv(key)
		t.Logf("actual_child %s=%s", key, value)
		if !strings.HasPrefix(strings.ToLower(strings.ReplaceAll(value, "\\", "/")), "e:") {
			t.Fatalf("%s must use E isolation, got %q", key, value)
		}
	}
	t.Logf("actual_child GOCACHE=%s GOMODCACHE=%s", os.Getenv("GOCACHE"), os.Getenv("GOMODCACHE"))
}
