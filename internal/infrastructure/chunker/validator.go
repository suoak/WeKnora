// Package chunker - validator.go inspects a tier's output and decides whether
// it is good enough to ship or whether the strategy chain should fall through
// to the next tier. The validator is intentionally permissive: a single
// "obviously broken" output is rejected, but plausible-looking variation is
// accepted so we don't oscillate between tiers.
package chunker

import "math"

// ValidationResult captures the verdict and reason for a chunk-set.
type ValidationResult struct {
	OK     bool
	Reason string
}

// ValidateChunks checks whether the given chunks form a usable result for a
// document of totalChars characters with a target chunkSize. Returns OK=true
// when no broken-output indicator triggers.
func ValidateChunks(chunks []Chunk, totalChars, chunkSize int) ValidationResult {
	return validateChunks(chunks, totalChars, chunkSize, false)
}

// validateChunksForTier validates adaptive-tier output. For heading/heuristic
// tiers, chunks that exceed 2*chunkSize solely because they hold an atomic
// protected fenced code block (within the 7500-rune safety ceiling) are
// exempted so RFC packet diagrams, ABNF, YANG, and XML blocks do not force a
// fallback to legacy that strips section ContextHeader breadcrumbs.
func validateChunksForTier(tier StrategyTier, chunks []Chunk, totalChars, chunkSize int) ValidationResult {
	exemptFenced := tier == TierHeading || tier == TierHeuristic
	return validateChunks(chunks, totalChars, chunkSize, exemptFenced)
}

const validatorAbsoluteMaxRunes = 7500

func chunkExceedsOnlyDueToFencedCode(content string, chunkSize int) bool {
	totalRunes := len([]rune(content))
	if totalRunes > validatorAbsoluteMaxRunes {
		return false
	}
	fences := findFencedCodeSpans(content)
	if len(fences) == 0 {
		return false
	}
	fenceRunes := 0
	hasLargeFence := false
	for _, f := range fences {
		fl := len([]rune(content[f.start:f.end]))
		fenceRunes += fl
		if fl > chunkSize {
			hasLargeFence = true
		}
	}
	return hasLargeFence && totalRunes-fenceRunes <= 2*chunkSize
}

func validateChunks(chunks []Chunk, totalChars, chunkSize int, exemptFenced bool) ValidationResult {
	if len(chunks) == 0 {
		return ValidationResult{Reason: "no chunks produced"}
	}

	// A single chunk for a document much larger than chunkSize means the
	// strategy did not actually split — fail so the next tier runs, unless
	// that single chunk is justified by a protected fenced code block.
	if len(chunks) == 1 && totalChars > 2*chunkSize {
		if !exemptFenced || !chunkExceedsOnlyDueToFencedCode(chunks[0].Content, chunkSize) {
			return ValidationResult{Reason: "single chunk for large document"}
		}
	}

	// Compute size statistics.
	var sum, sumSq float64
	maxLen, minLen := 0, math.MaxInt32
	for _, c := range chunks {
		l := len([]rune(c.Content))
		sum += float64(l)
		sumSq += float64(l * l)
		if l > maxLen {
			maxLen = l
		}
		if l < minLen {
			minLen = l
		}
	}
	avg := sum / float64(len(chunks))

	// All but the last chunk should carry meaningful content. We allow the
	// last chunk to be tiny because tail residue is normal.
	tinyCount := 0
	for i, c := range chunks {
		if i == len(chunks)-1 {
			continue
		}
		if len([]rune(c.Content)) < 50 {
			tinyCount++
		}
	}
	if tinyCount > len(chunks)/4 && tinyCount > 2 {
		return ValidationResult{Reason: "too many tiny chunks"}
	}

	// Reject when no chunk reached at least 25% of the target — the splitter
	// is fragmenting too aggressively to be useful.
	if maxLen < chunkSize/4 && totalChars > chunkSize {
		return ValidationResult{Reason: "all chunks far below target size"}
	}

	// Sanity check on absolute upper bound. Anything past 2x chunkSize is a
	// red flag — the splitter ignored its size budget, unless every oversized
	// chunk is bounded by validatorAbsoluteMaxRunes and justified by an atomic
	// fenced code block.
	if maxLen > 2*chunkSize && chunkSize > 0 {
		for _, c := range chunks {
			if len([]rune(c.Content)) > 2*chunkSize {
				if !exemptFenced || !chunkExceedsOnlyDueToFencedCode(c.Content, chunkSize) {
					return ValidationResult{Reason: "chunk exceeds 2x target size"}
				}
			}
		}
	}

	_ = avg
	return ValidationResult{OK: true}
}
