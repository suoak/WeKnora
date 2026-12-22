package repository

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWikiInputReceiptObservationMarkers(t *testing.T) {
	p := &wikiGenerationProof{
		Tenant:      1,
		KB:          "synthetic",
		Sources:     map[string]string{"primary": "v1", "other": "v2"},
		Replacement: &wikiPreservingGeneration{selected: true},
	}
	base := context.WithValue(context.Background(), wikiGenerationProofKey{}, p)
	ctx, trace := StartWikiInputTrace(base, "primary")
	receipt, err := captureWikiInputReceipt(ctx)
	require.NoError(t, err)
	require.Equal(t, &WikiInputReceiptTrace{Version: 1, Mode: "exact", Reason: "observed"}, receipt.Trace)
	require.Equal(t, map[string]string{"primary": "v1"}, receipt.Sources)
	raw, err := json.Marshal(receipt)
	require.NoError(t, err)
	var restored WikiInputReceipt
	require.NoError(t, json.Unmarshal(raw, &restored))
	checksum, valid := wikiInputReceiptChecksum(restored)
	require.True(t, valid)
	require.Equal(t, receipt.Checksum, checksum)
	restored.Trace.Mode = "broad"
	restored.Trace.Reason = "untraced_input"
	checksum, valid = wikiInputReceiptChecksum(restored)
	require.True(t, valid)
	require.NotEqual(t, receipt.Checksum, checksum, "marker tampering invalidates the checksum")
	restored.Trace.Version = 2
	_, valid = wikiInputReceiptChecksum(restored)
	require.False(t, valid, "unknown marker versions cannot authorize cache reuse")
	require.False(t, restoreWikiInputReceipt(ctx, nil, restored), "reject before any storage or authority lookup")
	missingTrace := context.WithValue(base, wikiInputTraceKey{}, (*WikiInputTrace)(nil))
	_, err = captureWikiInputReceipt(missingTrace)
	require.ErrorIs(t, err, ErrWikiMCPUnverified)
	legacy := *receipt
	legacy.Trace = nil
	legacy.Checksum = wikiDigest([]any{legacy.Tenant, legacy.KB, legacy.Sources})
	checksum, valid = wikiInputReceiptChecksum(legacy)
	require.True(t, valid)
	require.Equal(t, legacy.Checksum, checksum, "legacy checksum remains readable, without asserting exactness")
	trace.receiptMode = "fallback"
	inherited := SnapshotWikiInputTrace(ctx)
	merged := MergeWikiInputTraces(base, inherited)
	receipt, err = captureWikiInputReceipt(merged)
	require.NoError(t, err)
	require.Equal(t, "fallback", receipt.Trace.Mode)
	require.Equal(t, "legacy_receipt", receipt.Trace.Reason)
	require.Len(t, receipt.Sources, 1, "observation metadata does not fabricate additional input reads")
	for _, input := range []*WikiInputTrace{nil, {proof: &wikiGenerationProof{}, ids: map[string]bool{"other": true}}} {
		next, _ := StartWikiInputTrace(base, "primary")
		IncludeWikiInputTrace(next, input)
		receipt, err = captureWikiInputReceipt(next)
		require.NoError(t, err)
		require.Equal(t, "broad", receipt.Trace.Mode)
		require.Equal(t, p.Sources, receipt.Sources, "missing or mismatched trace never narrows the full fence")
	}
	next, _ := StartWikiInputTrace(base, "primary")
	IncludeWikiInputTrace(next, inherited)
	receipt, err = captureWikiInputReceipt(next)
	require.NoError(t, err)
	require.Equal(t, "fallback", receipt.Trace.Mode)
	require.NotContains(t, strings.ToLower(string(raw)), "content")
}

func TestWikiReadInternalDiagnosticsNeverEnterPublicReasons(t *testing.T) {
	ctx, d := WithWikiReadDiagnostics(context.Background())
	RecordWikiReadFailure(ctx, "seal", "unauthorized_source")
	RecordWikiReadFailure(ctx, "seal", "unauthorized_source")
	RecordWikiReadFailure(ctx, "private body", "unauthorized_source")
	RecordWikiReadFailure(ctx, "source", "private-id")
	require.Equal(t, []WikiReadFailureMetadata{{Stage: "seal", Reason: "unauthorized_source"}}, d.InternalFailures())
	require.Empty(t, d.Reasons())
	copied := d.InternalFailures()
	copied[0].Reason = "modified"
	require.Equal(t, "unauthorized_source", d.InternalFailures()[0].Reason)
}
