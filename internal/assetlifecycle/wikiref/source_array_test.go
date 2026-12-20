package wikiref

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWikiSourceArrayRejectsUnsafeQualifiers(t *testing.T) {
	for _, qualifier := range []string{"", "a.source_refs", "a;DROP TABLE wiki_pages", `"a`, "a JOIN b"} {
		_, err := SourceArraySQL("postgres", qualifier)
		require.Error(t, err)
	}
	_, err := SourceArraySQL("unsupported", "p")
	require.Error(t, err)
}
