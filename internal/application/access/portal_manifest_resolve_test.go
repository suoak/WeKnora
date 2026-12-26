package access

import (
	"context"
	"errors"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func manifestResolverFixture(t *testing.T) (context.Context, *portalMCPFixture, *manifestMetadataStoreFake) {
	ctx, reader, base := manifestFixture(t)
	big := PortalKBDescriptor{TenantID: 99, ID: "big-kb", Name: "Big KB", SpaceName: "Enterprise", Type: "document"}
	f := newPortalMCPFixture(true, portalMCPOwnCandidate, big)
	f.store.snapshots["own-kb"] = portalMCPOwnSnapshot()
	f.store.errs["big-kb"] = errors.New("forbidden old big snapshot hydration")
	base.m.KBID = "big-kb"
	s := &manifestMetadataStoreFake{manifestStoreFake: base, probeSize: 2049}
	reader.Store = s
	f.resolver.Manifest = reader
	return ctx, f, s
}

func TestPortalManifestResolveUsesBoundedProbeBeforeLargeSnapshot(t *testing.T) {
	ctx, f, s := manifestResolverFixture(t)
	// The fake probe must identify only the large KB; small keeps the old path.
	f.directory.candidates = f.directory.candidates[1:]
	targets, err := f.resolver.Resolve(ctx, []string{"big-kb"})
	require.NoError(t, err)
	require.Len(t, targets, 1)
	require.Greater(t, s.probes, 0)
	require.True(t, targets[0].Public())
	require.EqualValues(t, 2049, targets[0].ReadableCount())
	require.Empty(t, targets[0].DocumentIDs())
	_, reuse := PortalCandidateIdentity(ctx, targets)
	require.False(t, reuse)
	execution, err := targets[0].SearchContext(ctx)
	require.NoError(t, err)
	require.True(t, PortalRetrievalHasDocuments(execution))
	require.True(t, PortalRetrievalKBHasDocuments(execution, "big-kb"))
	_, err = GuardPortalRetrieval(
		execution,
		types.PostgresRetrieverEngineType,
		types.RetrieveParams{Query: "query", TopK: 10},
	)
	require.ErrorIs(
		t,
		err,
		ErrDocumentFilterDenied,
		"metadata capability does not permit an old unscoped chunk adapter",
	)
}

func TestPortalManifestResolveOffZeroAndLegacyKeepOldBudgetSemantics(t *testing.T) {
	for _, mode := range []string{"off", "zero", "legacy", "no_probe"} {
		t.Run(mode, func(t *testing.T) {
			ctx, f, s := manifestResolverFixture(t)
			f.directory.candidates = f.directory.candidates[1:]
			f.store.errs["big-kb"] = types.ErrDocumentSnapshotBudgetExceeded
			switch mode {
			case "off":
				f.resolver.Manifest.Enabled = false
			case "zero":
				f.resolver.Manifest.MaxDocuments = 0
			case "legacy":
				f.resolver.PublishedDefaults = false
			case "no_probe":
				f.resolver.Manifest.Store = s.manifestStoreFake
			}
			targets, err := f.resolver.Resolve(ctx, nil)
			require.NoError(t, err)
			require.Empty(t, targets)
			require.Zero(t, s.probes)
			_, err = f.resolver.Resolve(ctx, []string{"big-kb"})
			require.ErrorIs(t, err, ErrForbidden)
		})
	}
}

func TestPortalManifestResolveMixedSmallAndManifest(t *testing.T) {
	ctx, f, _ := manifestResolverFixture(t)
	targets, err := f.resolver.Resolve(ctx, nil)
	require.NoError(t, err)
	require.Len(t, targets, 2)
	require.Equal(t, types.PortalEvidenceFullSnapshot, targets[0].EvidenceKind())
	require.Equal(t, types.PortalEvidencePublishedManifest, targets[1].EvidenceKind())
	require.NotEmpty(t, targets[0].DocumentIDs())
	require.Empty(t, targets[1].DocumentIDs())
	_, err = PortalGroupSearchContext(ctx, targets)
	require.ErrorIs(t, err, ErrForbidden, "old group adapters must not treat manifest's empty IDs as unrestricted")
}

func TestPortalManifestResolveInvalidProofRetainsExplicitWanted(t *testing.T) {
	for _, change := range []string{"epoch", "tenant", "deny", "owner", "size"} {
		t.Run(change, func(t *testing.T) {
			ctx, f, s := manifestResolverFixture(t)
			f.directory.candidates = f.directory.candidates[1:]
			switch change {
			case "epoch":
				s.m.MissingOrInvalidEpochCount = 1
			case "tenant":
				s.m.TenantID = 100
			case "deny":
				s.m.BlockedDocumentCount = 1
			case "owner":
				s.m.UserID = "other"
			case "size":
				s.m.LiveDocCount = 9887
			}
			targets, err := f.resolver.Resolve(ctx, nil)
			require.NoError(t, err)
			require.Empty(t, targets)
			_, err = f.resolver.Resolve(ctx, []string{"big-kb"})
			require.ErrorIs(t, err, ErrForbidden)
		})
	}
}
