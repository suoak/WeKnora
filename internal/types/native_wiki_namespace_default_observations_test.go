package types

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// Data-owner unit tests only: these maps are not genuine DB/source/producer proof.
func n1UnitScope() (context.Context, *legacyReadScope) {
	ctx := WithLegacyReadScope(context.Background())
	return ctx, ctx.Value(legacyReadScopeContextKey).(*legacyReadScope)
}

func TestNativeWikiN1LegacyMutationVersionAndConflict(t *testing.T) {
	for _, kind := range []string{"kb", "metadata", "document", "handoff"} {
		t.Run(kind, func(t *testing.T) {
			ctx, s := n1UnitScope()
			record := func(kb string) {
				switch kind {
				case "kb":
					recordLegacyRead(ctx, kb)
				case "metadata":
					recordPrivateMetadataRead(ctx, kb)
				case "document":
					recordLegacyDocumentRead(ctx, "doc", kb)
				case "handoff":
					recordSourceHandoffRead(ctx, "doc", kb)
				}
			}
			record("kb")
			require.Equal(t, uint64(1), s.nativeVersion)
			record("kb")
			require.Equal(t, uint64(1), s.nativeVersion)
			binding, err := ReserveNativeDefaultLegacyObservations(ctx)
			require.NoError(t, err)
			record("other")
			require.Error(t, binding.Check())
			if kind == "document" || kind == "handoff" {
				require.True(t, s.assetConflict)
				require.Positive(t, s.nativeEpoch)
				require.NotEmpty(t, s.nativeConflicts)
				if kind == "document" {
					require.Equal(t, "kb", s.documents["doc"])
				} else {
					require.Equal(t, "kb", s.handoffs["doc"])
				}
			}
			binding.Abort()
		})
	}
}

func TestNativeWikiN1LegacyForkUnionPreservesUnrelatedObligations(t *testing.T) {
	ctx, s := n1UnitScope()
	recordLegacyRead(ctx, "unrelated")
	recordPrivateMetadataRead(ctx, "private-old")
	recordLegacyDocumentRead(ctx, "old-doc", "old-kb")
	recordSourceHandoffRead(ctx, "old-handoff", "old-kb")
	s.assetVersions = map[string]assetReadVersion{"old-asset": {TenantID: 9, KBID: "old-kb", Version: 3}}
	s.wikiMetadata = map[string]wikiMetadataObservation{"old-page": {Tenant: 9, KB: "old-kb", Page: "page", Version: 1, GoSHA256: "consistency-only"}}
	oldVersion := s.nativeVersion
	b, err := ReserveNativeDefaultLegacyObservations(ctx)
	require.NoError(t, err)
	fork, err := b.Fork(ctx)
	require.NoError(t, err)
	recordLegacyDocumentRead(fork, "new-doc", "new-kb")
	recordLegacyRead(fork, "new-kb")
	require.NotContains(t, s.documents, "new-doc")
	require.Equal(t, oldVersion, s.nativeVersion)
	prepared, err := PrepareNativeNamespaceLegacyUnion(b)
	require.NoError(t, err)
	require.NoError(t, PrepareNativeNamespaceLegacyMerge(prepared))
	require.NotContains(t, s.documents, "new-doc", "all validation still precedes first write")
	prepared.ApplyPrepared()
	prepared.FinishPrepared()
	require.Equal(t, "old-kb", s.documents["old-doc"])
	require.Equal(t, "new-kb", s.documents["new-doc"])
	require.True(t, s.kb["unrelated"])
	require.True(t, s.metadata["private-old"])
	require.Equal(t, "old-kb", s.handoffs["old-handoff"])
	require.Equal(t, int64(3), s.assetVersions["old-asset"].Version)
	require.Contains(t, s.wikiMetadata, "old-page")
	require.Greater(t, s.nativeVersion, oldVersion)
	require.Nil(t, s.nativeReservation)
	require.Error(t, b.Check())
}

func TestNativeWikiN1PreparedUnionDriftIsNoWriteAndNoRelease(t *testing.T) {
	for _, site := range []string{"original_addition", "fork_addition", "exclusion", "reset"} {
		t.Run(site, func(t *testing.T) {
			ctx, s := n1UnitScope()
			recordLegacyRead(ctx, "old")
			b, err := ReserveNativeDefaultLegacyObservations(ctx)
			require.NoError(t, err)
			fork, err := b.Fork(ctx)
			require.NoError(t, err)
			recordLegacyDocumentRead(fork, "candidate", "kb")
			p, err := PrepareNativeNamespaceLegacyUnion(b)
			require.NoError(t, err)
			switch site {
			case "original_addition":
				recordLegacyDocumentRead(ctx, "concurrent", "another")
			case "fork_addition":
				recordLegacyDocumentRead(fork, "late", "kb")
			case "exclusion":
				RecordLegacyReadExclusion(ctx)
			case "reset":
				DiscardLegacyReadAttempt(ctx)
			}
			require.Error(t, PrepareNativeNamespaceLegacyMerge(p))
			require.NotContains(t, s.documents, "candidate")
			require.Same(t, b, s.nativeReservation, "failed preparation did not release reservation")
			if site == "original_addition" {
				require.Equal(t, "another", s.documents["concurrent"])
			}
			if site == "reset" {
				require.True(t, s.kb["old"])
				require.True(t, s.excluded)
				require.True(t, s.assetConflict)
			}
			b.Abort()
		})
	}
}

func TestNativeWikiN1LegacyOrdinaryResetAndMergeSemantics(t *testing.T) {
	dst, s := n1UnitScope()
	src, _ := n1UnitScope()
	recordLegacyDocumentRead(dst, "doc", "first")
	recordLegacyDocumentRead(src, "doc", "second")
	MergeLegacyReadScope(dst, src)
	require.Equal(t, "second", s.documents["doc"], "untracked ordinary overwrite contract unchanged")
	before := s.nativeVersion
	DiscardLegacyReadAttempt(dst)
	require.Empty(t, s.documents)
	require.True(t, s.excluded)
	require.Greater(t, s.nativeVersion, before)
}

func TestNativeWikiN1TrackedMergeConflictKeepsOriginalEvidence(t *testing.T) {
	dst, s := n1UnitScope()
	src, _ := n1UnitScope()
	recordLegacyDocumentRead(dst, "doc", "old")
	b, err := ReserveNativeDefaultLegacyObservations(dst)
	require.NoError(t, err)
	recordLegacyDocumentRead(src, "doc", "new")
	MergeLegacyReadScope(dst, src)
	require.Equal(t, "old", s.documents["doc"])
	require.True(t, s.assetConflict)
	require.NotEmpty(t, s.nativeConflicts)
	require.Error(t, b.Check())
	b.Abort()
}

func TestNativeWikiN1QuarantineAndOverflowNeverReactivate(t *testing.T) {
	ctx, s := n1UnitScope()
	b, err := ReserveNativeDefaultLegacyObservations(ctx)
	require.NoError(t, err)
	b.Quarantine()
	require.Error(t, b.Check())
	_, err = ReserveNativeDefaultLegacyObservations(ctx)
	require.Error(t, err)
	require.Same(t, b, s.nativeReservation)
	plain, p := n1UnitScope()
	p.nativeVersion = ^uint64(0)
	recordLegacyRead(plain, "new")
	require.Equal(t, ^uint64(0), p.nativeVersion)
	require.True(t, p.assetConflict)
	require.True(t, p.excluded)
}
