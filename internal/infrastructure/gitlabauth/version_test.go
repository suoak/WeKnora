package gitlabauth

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWebGitLabReadableContentVersion(t *testing.T) {
	digest := strings.Repeat("a1", 32)
	header := http.Header{}
	header.Set("X-Gitlab-Content-Sha256", digest)
	require.NoError(t, verifyContentVersion(header, digest))
	require.NoError(t, verifyContentVersion(header, strings.ToUpper(digest)))
	require.Error(t, verifyContentVersion(http.Header{}, digest), "missing version is unknown")
	require.Error(t, verifyContentVersion(header, strings.Repeat("b2", 32)),
		"a readable newer body is not the stored version")
	require.Error(t, verifyContentVersion(header, "unknown"))
	require.NoError(t, verifyContentVersion(http.Header{}, ""), "existing non-Web verifier contract is preserved")
}
