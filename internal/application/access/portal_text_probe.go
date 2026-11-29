//go:build portal_gate_replay

package access

import (
	"html"
	"net/url"
	"regexp"
	"strings"
	"unicode/utf8"
)

// Closed diagnostic bits; disjoint from D's low eleven condition bits and
// exactly representable by JSON number consumers (the entire set is < 2^53).
const (
	portalProbeInputUTF8 uint64 = 1 << (32 + iota)
	portalProbeInputSize
	portalProbeBudgetUnknown
	portalProbePercentDepth
	portalProbeHTMLDepth
	portalProbeDecodedUTF8
	portalProbeFinalImage
	portalProbeFinalURL
	portalProbeNUL
	portalProbeSpanOverlap
	portalProbeUnknown
)

// PortalTextProbeMask observes only the existing text projection, never access
// authority. It is an offline diagnostic for exact main 7ec46ca, not a policy
// replacement. Invoke only after the existing projection has already failed.
// Re-running pure projection/detection adds observer CPU and allocation cost;
// D/D2 observations must not be used as latency A/B measurements.
func PortalTextProbeMask(text string) uint64 {
	if len(text) > 2*1024*1024 {
		return portalProbeInputSize
	}
	if !utf8.ValidString(text) {
		return portalProbeInputUTF8
	}
	if len(text) > 64*1024 {
		return portalProbeBudgetUnknown | portalProbeUnknown
	}
	if _, err := SanitizePortalText(text); err == nil {
		return 0
	}
	for _, rule := range []struct {
		pattern *regexp.Regexp
		marker  string
	}{
		{portalImage, "[image omitted]"},
		{portalImageLabel, "[image omitted]"},
		{portalLink, ""},
		{portalDefinition, "[link omitted]"},
		{portalLocation, "[link omitted]"},
	} {
		if len(text) > 64*1024 {
			return portalProbeBudgetUnknown | portalProbeUnknown
		}
		view, mask := portalProbeDetection(text)
		if mask != 0 {
			return portalProbeClosedFailure(mask)
		}
		// This is the sole additional failure branch in exact 7ec redaction.
		// Inspect the same spans before delegating rewriting to the real helper.
		last := 0
		for _, match := range rule.pattern.FindAllStringSubmatchIndex(view.text, -1) {
			start, end := view.sourceRange(match[0], match[1])
			if start < last {
				return portalProbeSpanOverlap
			}
			last = end
		}
		next, err := redactPortalSpans(text, rule.pattern, rule.marker)
		if err != nil {
			return portalProbeUnknown
		}
		text = next
	}
	if len(text) > 64*1024 {
		return portalProbeBudgetUnknown | portalProbeUnknown
	}
	view, mask := portalProbeDetection(text)
	if mask != 0 {
		return portalProbeClosedFailure(mask)
	}
	return portalProbeClosedFailure(portalProbeFinalMask(view.text))
}

// Replay only the existing detection transforms with the same private helpers.
// Several failed predicates can coexist; they are observations, not a claim
// about which would have executed first under a differently ordered policy.
func portalProbeDetection(text string) (portalTextView, uint64) {
	v := portalTextView{text: text}
	v = v.replace(portalFormat, func(string) string { return "" })
	for i := 0; i < 3; i++ {
		before := v.text
		v = v.replace(portalEntity, html.UnescapeString)
		v = v.replace(portalPercent, func(s string) string {
			decoded, _ := url.PathUnescape(s)
			return decoded
		})
		v = v.replace(portalFormat, func(string) string { return "" })
		if v.text == before {
			break
		}
	}
	var mask uint64
	if decoded, err := url.PathUnescape(v.text); err == nil && decoded != v.text {
		mask |= portalProbePercentDepth
	}
	if html.UnescapeString(v.text) != v.text {
		mask |= portalProbeHTMLDepth
	}
	if !utf8.ValidString(v.text) {
		mask |= portalProbeDecodedUTF8
	}
	if mask != 0 {
		return portalTextView{}, mask
	}
	v = v.replace(portalSchemeSlashes, func(s string) string {
		return s[:strings.IndexByte(s, ':')+1] + "//"
	})
	return v, 0
}

func portalProbeFinalMask(text string) uint64 {
	var mask uint64
	lower := strings.ToLower(text)
	if strings.Contains(lower, "![") {
		mask |= portalProbeFinalImage
	}
	for _, marker := range []string{
		"http://", "https://", "resource://", "storage://", "backend://",
		"local://", "cos://", "s3://", "/files/", "/files?", "/r/",
	} {
		if strings.Contains(lower, marker) {
			mask |= portalProbeFinalURL
			break
		}
	}
	if strings.ContainsRune(text, '\x00') {
		mask |= portalProbeNUL
	}
	if !SafeDocumentText(text) && mask&(portalProbeFinalImage|portalProbeFinalURL) == 0 {
		mask |= portalProbeUnknown
	}
	return mask
}

func portalProbeClosedFailure(mask uint64) uint64 {
	if mask == 0 {
		return portalProbeUnknown
	}
	if mask&(mask-1) != 0 {
		return mask | portalProbeUnknown
	}
	return mask
}
