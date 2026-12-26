package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestWikiSourceDiagnosticCLIRejectsBeforeDatabase(t *testing.T) {
	const secret = "SECRET-DSN-prompt-key"
	t.Setenv("WIKI_DIAG_POSTGRES_DSN", secret)
	for _, args := range [][]string{{}, {"--kb", secret}, {"--unknown", secret}, {"--tenant", "10009", "--kb", "913b0c7f-de48-4e8c-a198-5276c21d79e5", "--source", "a3b7dc2a-e970-5267-9602-ed8633005c69", "--observed-app-source", secret}, {"--tenant", "10009", "--kb", "913b0c7f-de48-4e8c-a198-5276c21d79e5", "--source", "a3b7dc2a-e970-5267-9602-ed8633005c69", "--deadline", "9s"}} {
		var out bytes.Buffer
		err := run(args, &out)
		if err == nil || out.Len() != 0 || strings.Contains(err.Error(), secret) {
			t.Fatal("invalid CLI arguments reached database or leaked data")
		}
	}
}
