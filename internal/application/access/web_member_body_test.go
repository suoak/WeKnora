package access

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWebMemberTextReadRejectsOtherProvenance(t *testing.T) {
	for _, target := range []*WebTextTarget{
		nil,
		{},
		{public: &WebPortalReadGrant{}},
		{shared: &WebSharedReadGrant{}},
		{member: &WebKnowledgeReadScope{}, shared: &WebSharedReadGrant{}},
	} {
		require.False(t, WebMemberTextRead(context.WithValue(context.Background(), webTextTargetKey{}, target)))
	}
	require.False(t, WebMemberTextRead(context.Background()))
	require.True(t, WebMemberTextRead(context.WithValue(context.Background(), webTextTargetKey{},
		&WebTextTarget{member: &WebKnowledgeReadScope{}})))
}
