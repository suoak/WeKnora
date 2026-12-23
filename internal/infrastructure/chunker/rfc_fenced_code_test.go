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

// splitYAMLBody builds a YANG-like fenced block whose body exceeds 7500 runes,
// so buildUnitsWithProtectedRegions splits it through splitOversizedFencedCode.
func splitYAMLBody(lines int) (open, shut, line string, body string) {
	open = "~~~yang-tree"
	shut = "~~~"
	line = "  +--rw interface-entry [name] {if-feature}?\n"
	return open, shut, line, strings.Repeat(line, lines)
}

func TestSplitText_OversizedFencedCodePreservesSourceSpans(t *testing.T) {
	_, _, _, body := splitYAMLBody(210)
	doc := "Intro\n\n~~~yang-tree\n" + body + "~~~\n\nOutro"

	chunks := SplitText(doc, SplitterConfig{
		ChunkSize:    512,
		ChunkOverlap: 0,
		Separators:   []string{"\n\n", "\n"},
	})
	source := []rune(doc)
	fencePieces := 0
	for i, c := range chunks {
		content := []rune(c.Content)
		spanLen := c.End - c.Start
		if spanLen != len(content) {
			t.Fatalf("chunk %d breaks length invariant: span=%d content=%d", i, spanLen, len(content))
		}
		if string(source[c.Start:c.End]) != c.Content {
			t.Fatalf("chunk %d content diverges from its source slice", i)
		}
		if !strings.Contains(c.Content, "+--rw interface-entry") {
			continue
		}
		fencePieces++
	}
	if fencePieces < 2 {
		t.Fatalf("expected oversized fenced code block to split into >=2 pieces, got %d", fencePieces)
	}
	if restored := restoreTextFromChunks(chunks); restored != doc {
		t.Fatalf("restoration mismatch: got %d runes, want %d", runeLen(restored), runeLen(doc))
	}
}

func TestSplitParentChild_OversizedFencedCodeKeepsChildSpans(t *testing.T) {
	_, _, _, body := splitYAMLBody(210)
	doc := "Intro\n\n~~~yang-tree\n" + body + "~~~\n\nOutro"
	parentCfg := SplitterConfig{
		ChunkSize: 512, ChunkOverlap: 0, Separators: []string{"\n\n", "\n"},
		Strategy: StrategyLegacy,
	}
	childCfg := SplitterConfig{
		ChunkSize: 512, ChunkOverlap: 0, Separators: []string{"\n\n", "\n"},
		Strategy: StrategyLegacy,
	}
	for _, splitter := range []struct {
		name string
		run  func() ParentChildResult
	}{
		{"legacy", func() ParentChildResult { return SplitTextParentChild(doc, parentCfg, childCfg) }},
		{"adaptive", func() ParentChildResult { return SplitParentChild(doc, parentCfg, childCfg) }},
	} {
		result := splitter.run()
		if len(result.Children) == 0 {
			t.Fatalf("%s: expected child chunks", splitter.name)
		}
		source := []rune(doc)
		for i, child := range result.Children {
			if child.Start < 0 || child.End > len(source) || child.Start >= child.End {
				t.Fatalf("%s child %d invalid span [%d,%d)", splitter.name, i, child.Start, child.End)
			}
			content := []rune(child.Content)
			span := child.End - child.Start
			if span > len(content) {
				t.Fatalf("%s child %d span exceeds content", splitter.name, i)
			}
			if got, want := string(content[len(content)-span:]), string(source[child.Start:child.End]); got != want {
				t.Fatalf("%s child %d source mismatch", splitter.name, i)
			}
		}
	}
}

func TestFencedSpansMidlineFenceOverlap(t *testing.T) {
	closedText := "see ```go\ncode\n``` and\n```py\nmore\n```"
	spans := overlapProtectedSpans(closedText)
	morePos := strings.Index(closedText, "more")
	if morePos < 0 {
		t.Fatal("fixture missing marker")
	}
	covered := false
	for _, s := range spans {
		if s.start <= morePos && morePos < s.end {
			covered = true
			break
		}
	}
	if !covered {
		t.Fatalf("closed top-level fence lost protection to mid-line inline match: spans=%v", spans)
	}

	unclosedText := "see ```go\ncode\n```"
	unclosedSpans := overlapProtectedSpans(unclosedText)
	codePos := strings.Index(unclosedText, "code")
	codeCovered := false
	for _, s := range unclosedSpans {
		if s.start <= codePos && codePos < s.end {
			codeCovered = true
			break
		}
	}
	if !codeCovered {
		t.Fatalf("mid-line fenced block must stay protected: spans=%v", unclosedSpans)
	}
}

func TestMergeUnitsFenceDoesNotHideFollowingTableHeader(t *testing.T) {
	units := []splitUnit{
		{text: "intro\n", start: 0, end: 6},
		{
			text:    "```\n| Fake | Header |\n| --- | --- |\n| fake | row |\n```\n",
			start:   6,
			end:     6 + runeLen("```\n| Fake | Header |\n| --- | --- |\n| fake | row |\n```\n"),
			isFence: true,
		},
	}
	next := units[1].end
	header := "| A | B |\n| --- | --- |\n"
	units = append(units, splitUnit{text: header, start: next, end: next + runeLen(header)})
	next += runeLen(header)
	for i := 0; i < 4; i++ {
		row := "| value" + string(rune('0'+i)) + " | data |\n"
		units = append(units, splitUnit{text: row, start: next, end: next + runeLen(row)})
		next += runeLen(row)
	}
	chunks := mergeUnits(units, 60, 0)
	found := false
	for _, c := range chunks {
		if strings.Contains(c.Content, "| value3 |") && strings.HasPrefix(c.Content, header) {
			found = true
		}
	}
	if !found {
		t.Fatalf("table header after fence must be tracked for later chunks: %+v", chunks)
	}
}

func TestOversizedFencedCodePreservesCRLFAndSplitLines(t *testing.T) {
	runes := []rune("x")
	long := strings.Repeat(string(runes), 7600)
	doc := "```\r\nintro\r\n" + long + "\r\n```"
	units := splitOversizedFencedCode(doc, 0, 7500)
	if len(units) < 2 {
		t.Fatalf("expected an oversized single line to split, got %d units", len(units))
	}
	got := ""
	for i, u := range units {
		if u.end-u.start != runeLen(u.text) {
			t.Fatalf("unit %d broke length invariant", i)
		}
		got += u.text
	}
	if got != doc {
		t.Fatal("split units must preserve CRLF bytes and reconstruct source exactly")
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
