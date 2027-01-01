package access

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

type manifestTimeoutStore struct {
	*manifestMetadataStoreFake
	at string
}

func (s *manifestTimeoutStore) ProbePortalManifestSize(
	ctx context.Context,
	r types.PortalManifestRequest,
) (int64, error) {
	if r.KBID == "big-kb" && s.at == "probe" {
		return 0, context.DeadlineExceeded
	}
	return s.manifestMetadataStoreFake.ProbePortalManifestSize(ctx, r)
}

func (s *manifestTimeoutStore) LoadPortalPublishedManifest(
	ctx context.Context,
	r types.PortalManifestRequest,
) (*types.PortalKBManifest, error) {
	if r.KBID == "big-kb" && s.at == "manifest" {
		return nil, context.DeadlineExceeded
	}
	return s.manifestMetadataStoreFake.LoadPortalPublishedManifest(ctx, r)
}

func TestPortalManifestCandidateTimeoutIsolation(t *testing.T) {
	for _, at := range []string{"probe", "manifest"} {
		t.Run(at, func(t *testing.T) {
			ctx, f, store := manifestResolverFixture(t)
			f.resolver.Manifest.Store = &manifestTimeoutStore{manifestMetadataStoreFake: store, at: at}
			targets, err := f.resolver.Resolve(ctx, nil)
			require.NoError(t, err)
			require.Len(t, targets, 1)
			require.Equal(t, "own-kb", targets[0].Descriptor().ID)
			_, err = f.resolver.Resolve(ctx, []string{"big-kb"})
			require.ErrorIs(
				t,
				err,
				ErrForbidden,
				"an explicit timed-out target cannot disappear into unrestricted scope",
			)
			cancelled, cancel := context.WithCancel(ctx)
			cancel()
			_, err = f.resolver.Resolve(cancelled, nil)
			require.Error(t, err)
			expired, stop := context.WithTimeout(ctx, 0)
			defer stop()
			_, err = f.resolver.Resolve(expired, nil)
			require.ErrorIs(t, err, context.DeadlineExceeded)
		})
	}
}
