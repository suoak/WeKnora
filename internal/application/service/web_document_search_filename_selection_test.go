package service

import (
	"fmt"
	"testing"

	fixture "github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/stretchr/testify/require"
)

func TestWebDocumentPublicFilenameSelectionPrecedesCatalogLimit(t *testing.T) {
	f, a, _ := newWebClockFixture(t)
	for n := 0; n < 300; n++ {
		require.NoError(t, f.DB.Exec(`INSERT INTO knowledges(id,tenant_id,knowledge_base_id,type,title,source,
file_name,parse_status,enable_status,channel) VALUES(?,99,'public-kb','url','selection-needle','synthetic',
'selection-needle.txt','completed','enabled','web')`, fmt.Sprintf("aaa-unpublished-%03d", n)).Error)
	}
	require.NoError(t, f.DB.Exec("UPDATE knowledges SET file_name='selection-needle.txt' WHERE id='public-doc'").Error)
	ctx := fixture.Web("A", 1)
	grant, err := a.public.ResolveKnowledgeBase(ctx, "public-kb")
	require.NoError(t, err)
	ids, more, err := a.matchingFileNames(ctx, grant.TextTarget(), "selection-needle")
	require.NoError(t, err)
	require.Equal(t, []string{"public-doc"}, ids, "300 earlier URL rows lack public text rights")
	require.False(t, more, "unauthorized leading filenames cannot consume the selected catalog page")
}
