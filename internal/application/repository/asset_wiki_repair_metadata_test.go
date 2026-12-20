package repository

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAssetWikiNavigationEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, source, pageType, route string
		allowed                       bool
	}{
		{"shared_phrase", "Current Quartz Launch", "concept", "concept/quartz-launch", true},
		{"absent_a", "Current B", "concept", "concept/private-a-marker", false},
		{"substring", "Current OnlyQuartzLaunch", "concept", "concept/quartz", false},
		{"no_hash_stripping", "Quartz Launch", "concept", "concept/quartz-launch-123abc", false},
		{"source_has_tail", "Quartz Launch 123abc", "concept", "concept/quartz-launch-123abc", true},
		{"translation_not_proof", "石英发布", "concept", "concept/quartz-launch", false},
		{"cjk", "石英发布", "concept", "concept/石英发布", true},
		{"cjk_sentence", "关于石英发布的说明", "concept", "concept/石英发布", true},
		{"cjk_absent", "关于石英研究的说明", "concept", "concept/石英发布", false},
		{"han_latin", "关于Quartz发布", "concept", "concept/quartz", true},
		{"latin_word", "quartzite", "concept", "concept/quartz", false},
		{"unicode_word", "βquartz", "concept", "concept/quartz", false},
		{"unknown_prefix", "Quartz Launch", "arbitrary", "arbitrary/quartz-launch", false},
		{"cross_prefix", "Quartz Launch", "concept", "entity/quartz-launch", false},
		{"current_document_identity", "B", "summary", "summary/current-b-id", true},
		{"withdrawn_document_identity", "B", "summary", "summary/old-a-id", false},
		{"fixed_server_index", "B", "index", "index", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.allowed, assetWikiRouteSupported(
				[]string{tc.source}, []string{"current-b-id"}, tc.pageType, tc.route,
			))
		})
	}
}
