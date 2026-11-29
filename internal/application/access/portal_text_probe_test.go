//go:build portal_gate_replay

package access

import (
	"errors"
	"strings"
	"testing"
)

func TestPortalTextProbeExactMainProjectionFixtures(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		want       uint64
	}{
		{name: "ordinary", text: "ordinary office text"},
		{name: "technical", text: "show <interface-name>; a < b && b > c"},
		{name: "encoded_technical", text: "&lt;get-config&gt; %3Cedit-config%3E value=%2F literal=%25"},
		{name: "invalid_percent_is_not_itself_rejected", text: "literal %zz"},
		{name: "closed_image_is_projected", text: "PDF ![2] extracted figure caption"},
		{name: "encoded_closed_image_is_projected", text: "PDF !%5B2%5D extracted figure caption"},
		{name: "url_is_redacted_not_a_final_failure", text: "read https://example.invalid/object"},
		{name: "image_url_is_redacted", text: "read ![image](https://example.invalid/object)"},
		{name: "original_utf8", text: string([]byte{0xff}), want: portalProbeInputUTF8},
		{name: "original_size", text: strings.Repeat("x", 2*1024*1024+1), want: portalProbeInputSize},
		{name: "percent_depth", text: "%252525253A", want: portalProbePercentDepth},
		{name: "html_depth", text: "&amp;amp;amp;amp;lt;", want: portalProbeHTMLDepth},
		{name: "decoded_utf8", text: "%FF", want: portalProbeDecodedUTF8},
		{name: "unclosed_image", text: "unsafe ![unfinished", want: portalProbeFinalImage},
		{name: "split_image", text: "![split\nlabel]", want: portalProbeFinalImage},
		{name: "nul", text: "nul\x00", want: portalProbeNUL},
		{name: "encoded_nul", text: "%00", want: portalProbeNUL},
		{
			name: "image_and_nul", text: "![unfinished %00",
			want: portalProbeFinalImage | portalProbeNUL | portalProbeUnknown,
		},
		{
			name: "mixed_decoding_depth", text: "%252525253A &amp;amp;amp;amp;lt;",
			want: portalProbePercentDepth | portalProbeHTMLDepth | portalProbeUnknown,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := SanitizePortalText(tc.text)
			mask := PortalTextProbeMask(tc.text)
			if mask != tc.want || (mask == 0) != (err == nil) {
				t.Fatalf("projection mismatch: mask=%x want=%x rejected=%t", mask, tc.want, err != nil)
			}
			if err != nil && !errors.Is(err, ErrForbidden) {
				t.Fatal("reference returned an unexpected error category")
			}
		})
	}
}

func TestPortalTextProbeBudgetHasNoProjectionAllocation(t *testing.T) {
	text := strings.Repeat("x", 64*1024+1)
	if _, err := SanitizePortalText(text); err != nil {
		t.Fatal("budget fixture is accepted by production, not a production refusal")
	}
	want := portalProbeBudgetUnknown | portalProbeUnknown
	var mask uint64
	allocations := testing.AllocsPerRun(10, func() { mask = PortalTextProbeMask(text) })
	if mask != want || allocations != 0 {
		t.Fatalf("budget probe must avoid projection: mask=%x allocations=%v", mask, allocations)
	}
	// Already-provable input failures dominate the diagnostic budget. No body
	// projection/decoding is needed to identify these original input predicates.
	if PortalTextProbeMask(text+string([]byte{0xff})) != portalProbeInputUTF8 {
		t.Fatal("original invalid UTF8 was obscured by the diagnostic budget")
	}
}

func TestPortalTextProbeFinalPredicateAndUnknownClosure(t *testing.T) {
	// These are final-predicate unit fixtures, not claims that a raw URL survives
	// real projection. The public projection fixture above verifies its removal.
	for _, marker := range []string{
		"http://", "https://", "resource://", "storage://", "backend://",
		"local://", "cos://", "s3://", "/files/", "/files?", "/r/",
	} {
		if SafeDocumentText(marker) || portalProbeFinalMask(marker) != portalProbeFinalURL {
			t.Fatal("final URL marker category differs from the exact main predicate")
		}
	}
	if portalProbeClosedFailure(0) != portalProbeUnknown {
		t.Fatal("unclassified known failure must remain unknown")
	}
	if portalProbeClosedFailure(portalProbeFinalImage|portalProbeNUL)&portalProbeUnknown == 0 {
		t.Fatal("mixed observations must preserve unknown attribution")
	}
	all := portalProbeInputUTF8 | portalProbeInputSize | portalProbeBudgetUnknown |
		portalProbePercentDepth | portalProbeHTMLDepth | portalProbeDecodedUTF8 |
		portalProbeFinalImage | portalProbeFinalURL | portalProbeNUL |
		portalProbeSpanOverlap | portalProbeUnknown
	if all >= 1<<53 || all&((1<<11)-1) != 0 {
		t.Fatal("reason mask must fit exact JSON integers without colliding with D condition bits")
	}
}
