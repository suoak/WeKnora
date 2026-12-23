package chunker

import (
	"strings"
	"testing"
)

func TestProtectedSpans_RFCFencesAndASCIIDiagrams(t *testing.T) {
	diagram := "+---+---+---+---+\n| 0 | 1 | 2 | 3 |\n| Type | Code | Checksum |\n+---+---+---+---+"
	cases := []struct {
		name string
		open string
		shut string
	}{
		{"ascii-art backtick", "```ascii-art", "```"},
		{"yang-tree backtick", "```yang-tree", "```"},
		{"tilde fence", "~~~abnf-core", "~~~"},
		{"info string with spaces", "\x60\x60\x60xml title=\"rfc8341\"", "\x60\x60\x60"},
		{"four backticks", "\x60\x60\x60\x60c++", "\x60\x60\x60\x60"},
	}
	for _, tc := range cases {
		open := tc.open
		t.Run(tc.name, func(t *testing.T) {
			block := open + "\n" + diagram + "\n" + tc.shut
			doc := "Before\n\n" + block + "\n\n| ColA | ColB |\n| --- | --- |\n| v1 | v2 |\n"
			spans := protectedSpans(doc)
			found := false
			for _, s := range spans {
				if doc[s.start:s.end] == block {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("expected entire fenced block to be one protected span, got spans=%v", spans)
			}
			// Splitting with a tight chunkSize must keep the entire diagram intact
			// and must not leak fake table headers into the following real table.
			chunks := SplitText(doc, SplitterConfig{
				ChunkSize:    60,
				ChunkOverlap: 0,
				Separators:   []string{"\n\n", "\n"},
			})
			hasWholeBlock := false
			for _, c := range chunks {
				if strings.Contains(c.Content, block) {
					hasWholeBlock = true
				}
				if strings.Contains(c.Content, "| ColA | ColB |") && strings.Contains(c.Content, "| Type | Code |") {
					t.Errorf("diagram pipe line polluted following table chunk: %q", c.Content)
				}
			}
			if !hasWholeBlock {
				t.Fatalf("fenced RFC diagram was split across chunks")
			}
		})
	}
}

func TestSplit_HeadingPreservedWithLargeFencedCodeBlock(t *testing.T) {
	for _, target := range []int{512, 1024, 2048} {
		t.Run("chunkSize", func(t *testing.T) {
			// Build a fenced block strictly larger than 2*target (but <= 7500 runes).
			line := "  | field-a | field-b | field-c | description-text |\n"
			repeatCount := (2*target + 200) / len(line)
			if repeatCount*len(line) > 7000 {
				repeatCount = 6500 / len(line)
			}
			diagram := "```ascii-art\n" + strings.Repeat(line, repeatCount) + "```"
			doc := "# RFC 9999\n\n## 1. Overview\n" +
				strings.Repeat("This introductory section explains the protocol context and goals. ", 2) +
				"\n\n## 2. Format\n" +
				diagram + "\n\n## 3. Security\n" +
				strings.Repeat("Security considerations describe threats and mitigations in detail. ", 2) +
				"\n\n## 4. IANA\n" +
				strings.Repeat("IANA considerations specify registries and allocation policies. ", 2) + "\n"

			cfg := SplitterConfig{
				ChunkSize:    target,
				ChunkOverlap: 0,
				Strategy:     StrategyAuto,
				Separators:   []string{"\n\n", "\n"},
			}
			chunks, diag := SplitWithDiagnostics(doc, cfg)
			if diag.SelectedTier != TierHeading {
				t.Fatalf("chunkSize=%d: selected tier = %s, want %s (rejected=%+v)",
					target, diag.SelectedTier, TierHeading, diag.Rejected)
			}
			sawDiagram := false
			for _, c := range chunks {
				if strings.Contains(c.Content, "| field-a |") {
					sawDiagram = true
					if !strings.Contains(c.ContextHeader, "## 2. Format") {
						t.Errorf("chunkSize=%d: diagram chunk lost ContextHeader: %q", target, c.ContextHeader)
					}
					if !strings.Contains(c.Content, diagram) {
						t.Errorf("chunkSize=%d: atomic diagram was split", target)
					}
				}
			}
			if !sawDiagram {
				t.Fatalf("diagram chunk missing")
			}
		})
	}
}

func TestSplitText_OversizedFencedCodeRepairsFences(t *testing.T) {
	open := "~~~yang-tree"
	shut := "~~~"
	line := "  +--rw interface-entry [name] {if-feature}?\n"
	// Build > 8500 runes so it exceeds maxProtectedSize (7500).
	body := strings.Repeat(line, 210)
	doc := "Intro\n\n" + open + "\n" + body + shut + "\n\nOutro"

	chunks := SplitText(doc, SplitterConfig{
		ChunkSize:    512,
		ChunkOverlap: 0,
		Separators:   []string{"\n\n", "\n"},
	})
	fencePieces := 0
	for i, c := range chunks {
		if !strings.Contains(c.Content, "+--rw interface-entry") {
			continue
		}
		fencePieces++
		trimmed := strings.TrimSpace(c.Content)
		if !strings.HasPrefix(trimmed, open+"\n") {
			t.Errorf("chunk %d missing reopened fence %q: start=%q", i, open, trimmed[:min(30, len(trimmed))])
		}
		if !strings.HasSuffix(trimmed, "\n"+shut) && trimmed != open+"\n"+shut {
			t.Errorf("chunk %d missing closing fence %q: end=%q", i, shut, trimmed[max(0, len(trimmed)-30):])
		}
	}
	if fencePieces < 2 {
		t.Fatalf("expected oversized fenced code block to split into >=2 repaired pieces, got %d", fencePieces)
	}
}

func TestValidateChunksForTier_StillRejectsUnfencedOversized(t *testing.T) {
	chunks := []Chunk{
		{Content: strings.Repeat("plain text ", 10)},
		{Content: strings.Repeat("plain oversized ", 300)}, // > 2*1000
	}
	if v := validateChunksForTier(TierHeading, chunks, 5000, 1000); v.OK {
		t.Fatal("unfenced oversized chunk must still be rejected")
	}
}
