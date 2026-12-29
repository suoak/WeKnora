package types

import (
	"context"
	"path/filepath"
	"testing"
)

func TestBuiltinSmartReasoningPreservesUnsetThinking(t *testing.T) {
	restore := OverrideBuiltinAgentEntriesForTest(nil)
	t.Cleanup(restore)
	if err := LoadBuiltinAgentsConfig(filepath.Join("..", "..", "config")); err != nil {
		t.Fatal(err)
	}
	agent := GetBuiltinAgentWithContext(context.Background(), BuiltinSmartReasoningID, 1)
	if agent == nil {
		t.Fatal("smart reasoning template must resolve")
	}
	if agent.Config.Thinking != nil || agent.Config.ReasoningEffort != "" {
		t.Fatal("the actual built-in template must leave thinking to the model")
	}
}
